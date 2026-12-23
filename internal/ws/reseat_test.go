package ws

import (
	"encoding/json"
	"testing"

	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

func (f *lateJoinFixture) reseatUser(name string) *state.User {
	u := f.user(name, true)
	u.Reseat = true
	return u
}

func (f *lateJoinFixture) reseatBegin(name string) (protocol.MatchReseatBeginPayload, bool) {
	f.t.Helper()
	env, ok := findEnvelope(f.drain(name), protocol.TypeMatchReseatBegin)
	if !ok {
		return protocol.MatchReseatBeginPayload{}, false
	}
	var begin protocol.MatchReseatBeginPayload
	if err := json.Unmarshal(env.Data, &begin); err != nil {
		f.t.Fatalf("bad MATCH_RESEAT_BEGIN: %v", err)
	}
	return begin, true
}

func (f *lateJoinFixture) reseatFail(name string) string {
	f.t.Helper()
	env, ok := findEnvelope(f.drain(name), protocol.TypeMatchReseatFail)
	if !ok {
		return ""
	}
	var fail protocol.MatchReseatFailPayload
	if err := json.Unmarshal(env.Data, &fail); err != nil {
		f.t.Fatalf("bad MATCH_RESEAT_FAIL: %v", err)
	}
	return fail.Reason
}

func TestReseatSwapsPortsOnGo(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	host := f.reseatUser("host")
	guest := f.reseatUser("guest")
	match := f.startMatch(4, "host", "guest")
	if match.Ports != 4 {
		t.Fatalf("ports = %d, want 4", match.Ports)
	}
	if !roomStatePayload(f.room).Reseat {
		t.Fatal("room state should offer port swaps")
	}
	epoch := match.Epoch

	// Only the host may swap.
	f.send("guest", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 1, SlotB: 2})
	if match.CurrentAdmission() != nil || f.reseatFail("guest") != protocol.ReasonNotAuthorized {
		t.Fatal("a non-host started a port swap")
	}

	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 1, SlotB: 2})
	admit := match.CurrentAdmission()
	if admit == nil || !admit.Reseat {
		t.Fatal("host could not start the port swap")
	}
	for _, name := range []string{"host", "guest"} {
		begin, ok := f.reseatBegin(name)
		if !ok {
			t.Fatalf("%s got no MATCH_RESEAT_BEGIN", name)
		}
		if begin.Epoch != epoch+1 || begin.Seats != 4 || begin.SlotA != 1 || begin.SlotB != 2 {
			t.Fatalf("%s begin = %+v", name, begin)
		}
		slots := map[uint64]int{}
		for _, p := range begin.Peers {
			slots[p.UserID] = p.Slot
		}
		if slots[host.ID] != 2 || slots[guest.ID] != 1 || len(slots) != 2 {
			t.Fatalf("%s begin peers have the wrong ports: %v", name, slots)
		}
	}

	// A late join can't start beside it.
	f.user("joiner", true)
	f.send("joiner", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: f.room.ID})
	f.drain("host")
	f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: f.users["joiner"].ID})
	if match.CurrentAdmission() != admit {
		t.Fatal("a late join replaced the running port swap")
	}
	f.drain("host")
	f.drain("guest")
	f.drain("joiner")

	// The hand-off has nothing to boot: blob and ready steps go nowhere.
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepState, Index: 0, Count: 1, Data: "AA==",
	})
	f.send("guest", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepReady,
	})
	if sigs := f.signals("host"); len(sigs) != 0 {
		t.Fatalf("host got relayed steps a swap doesn't have: %+v", sigs)
	}
	if sigs := f.signals("joiner"); len(sigs) != 0 {
		t.Fatalf("a bystander got swap steps: %+v", sigs)
	}

	// cut and cut_ready are relayed as for a late join.
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepCut, Frame: 600,
	})
	if sigs := f.signals("guest"); len(sigs) != 1 || sigs[0].Step != protocol.AdmitStepCut || sigs[0].Frame != 600 {
		t.Fatalf("guest cut = %+v", sigs)
	}
	f.send("guest", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepCutReady, Frame: 600, OK: true,
	})
	if sigs := f.signals("host"); len(sigs) != 1 || sigs[0].Step != protocol.AdmitStepCutReady {
		t.Fatalf("host cut_ready = %+v", sigs)
	}

	// The seats don't move until go.
	if seatSlotOf(f.room, host) != 1 || seatSlotOf(f.room, guest) != 2 {
		t.Fatal("seats moved before go")
	}
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo,
	})
	if match.CurrentAdmission() != nil {
		t.Fatal("go should end the hand-off")
	}
	if seatSlotOf(f.room, host) != 2 || seatSlotOf(f.room, guest) != 1 {
		t.Fatalf("after go host=P%d guest=P%d, want P2 and P1", seatSlotOf(f.room, host), seatSlotOf(f.room, guest))
	}
	envs := f.drain("guest")
	gotGo := false
	for _, env := range envs {
		if env.Type == protocol.TypeMatchAdmitSignal {
			var sig protocol.MatchAdmitSignalPayload
			_ = json.Unmarshal(env.Data, &sig)
			gotGo = gotGo || sig.Step == protocol.AdmitStepGo
		}
	}
	if !gotGo {
		t.Fatal("guest never got go")
	}
	if _, ok := findEnvelope(envs, protocol.TypeRoomState); !ok {
		t.Fatal("guest got no ROOM_STATE with the new seats")
	}
	if host.CurrentMatch != match || guest.CurrentMatch != match {
		t.Fatal("a swap must not take anyone out of the match")
	}
}

func TestReseatAbortKeepsSeats(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	host := f.reseatUser("host")
	guest := f.reseatUser("guest")
	match := f.startMatch(2, "host", "guest")

	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 2, SlotB: 1})
	admit := match.CurrentAdmission()
	if admit == nil {
		t.Fatal("host could not start the port swap")
	}
	f.drain("host")
	f.drain("guest")
	f.send("guest", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepAbort, Reason: "cut_passed",
	})
	if match.CurrentAdmission() != nil {
		t.Fatal("abort should end the hand-off")
	}
	if sigs := f.signals("host"); len(sigs) != 1 || sigs[0].Step != protocol.AdmitStepAbort {
		t.Fatalf("host abort = %+v", sigs)
	}
	if seatSlotOf(f.room, host) != 1 || seatSlotOf(f.room, guest) != 2 {
		t.Fatal("an aborted swap moved the seats")
	}
	// A go for the ended swap changes nothing.
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo,
	})
	if seatSlotOf(f.room, host) != 1 || seatSlotOf(f.room, guest) != 2 {
		t.Fatal("a stale go moved the seats")
	}
}

func TestReseatMovesIntoEmptyPortWithinTheMatch(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.reseatUser("host")
	guest := f.reseatUser("guest")
	match := f.startMatch(4, "host", "guest")

	// Past the ports every client emulates.
	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 2, SlotB: 5})
	if match.CurrentAdmission() != nil || f.reseatFail("host") != protocol.ReasonInvalidSlots {
		t.Fatal("swapped past the match's ports")
	}
	// Two empty ports: nobody in the match moves.
	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 3, SlotB: 4})
	if match.CurrentAdmission() != nil || f.reseatFail("host") != protocol.ReasonInvalidSlots {
		t.Fatal("swapped two empty ports")
	}

	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 2, SlotB: 4})
	admit := match.CurrentAdmission()
	if admit == nil {
		t.Fatal("couldn't move into an empty port")
	}
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo,
	})
	if seatSlotOf(f.room, guest) != 4 {
		t.Fatalf("guest at P%d, want P4", seatSlotOf(f.room, guest))
	}
}

func TestReseatPortsWithoutLateJoin(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	host := f.reseatUser("host")
	f.reseatUser("guest")
	// Late join off: clients emulate up to the highest occupied seat.
	f.room = &state.Room{
		ID: f.h.state.NextRoomID(), Name: "room", Host: host, MaxPlayers: 4, State: state.RoomStateWaiting,
	}
	f.h.state.AddRoom(f.room)
	for _, name := range []string{"host", "guest"} {
		if err := f.h.seatUser(f.users[name], f.room, state.UserStateInRoom); err != nil {
			t.Fatal(err)
		}
	}
	f.room.SwapSlots(2, 3) // guest in P3, P2 empty
	f.h.startMatchInRoom(f.room, "host")
	match := host.CurrentMatch
	if match.Seats != 0 || match.Ports != 3 {
		t.Fatalf("seats=%d ports=%d, want 0 and 3", match.Seats, match.Ports)
	}
	f.drain("host")
	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 3, SlotB: 4})
	if match.CurrentAdmission() != nil || f.reseatFail("host") != protocol.ReasonInvalidSlots {
		t.Fatal("swapped past the ports the clients emulate")
	}
	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 3, SlotB: 2})
	if match.CurrentAdmission() == nil {
		t.Fatal("couldn't move into the empty port below the highest seat")
	}
}

func TestReseatNeedsEveryPlayersClient(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	f.reseatUser("host")
	f.user("old", true) // late join, but no port swap
	match := f.startMatch(2, "host", "old")
	if roomStatePayload(f.room).Reseat {
		t.Fatal("room state offers port swaps with an older client playing")
	}
	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 1, SlotB: 2})
	if match.CurrentAdmission() != nil || f.reseatFail("host") != protocol.ReasonReseatUnsupported {
		t.Fatal("started a port swap an older client can't follow")
	}
}
