package ws

import (
	"testing"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// Changing the room while its match runs: its size, the seats of whoever
// waits, and inviting people.

// inGameUser can do all of it.
func (f *lateJoinFixture) inGameUser(name string) *state.User {
	u := f.socialUser(name)
	u.LateJoin = true
	u.ICESupported = true
	u.Reseat = true
	u.UnplugsPorts = true
	u.ClientVersion = "v1"
	return u
}

func (f *lateJoinFixture) swapSeats(name string, a, b int) {
	f.t.Helper()
	f.send(name, protocol.TypeRoomSwapSlots, protocol.RoomSwapSlotsRequest{SlotA: a, SlotB: b})
}

func (f *lateJoinFixture) wantSeats(want map[string]int) {
	f.t.Helper()
	got := seatSlots(f.room)
	for name, slot := range want {
		if got[name] != slot {
			f.t.Fatalf("seats %v, want %v", got, want)
		}
	}
}

func (f *lateJoinFixture) join(name string) {
	f.t.Helper()
	f.send(name, protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: f.room.ID})
	if f.users[name].CurrentRoom != f.room {
		f.t.Fatalf("%s couldn't join: %+v", name, f.drain(name))
	}
}

// endMatch has the host drop, which ends the match for everyone.
func (f *lateJoinFixture) endMatch() {
	f.t.Helper()
	f.send("host", protocol.TypeMatchFinished, struct{}{})
	if f.room.State != state.RoomStateWaiting {
		f.t.Fatalf("the room is %s", f.room.State)
	}
}

func TestMatchHasSparePortsOnlyWhenEveryoneUnplugsThem(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	guest := f.inGameUser("guest")
	match := f.startMatch(2, "host", "guest")
	if match.Seats != 4 || match.Ports != 4 {
		t.Fatalf("seats %d, ports %d, want 4", match.Seats, match.Ports)
	}
	st := roomStatePayload(f.room)
	if st.MaxPlayers != 2 || st.MatchPorts != 4 || !st.SeatsInGame || !st.Resizable {
		t.Fatalf("room state %+v", st)
	}
	f.endMatch()
	if st := roomStatePayload(f.room); st.SeatsInGame || st.MatchPorts != 0 {
		t.Fatalf("room state after the match %+v", st)
	}

	guest.UnplugsPorts = false
	if got := matchSeatsFor(f.room); got != 2 {
		t.Fatalf("%d ports with an older client, want the room's 2", got)
	}
}

func TestMatchBeginSaysPortsAreUnplugged(t *testing.T) {
	for _, capable := range []bool{true, false} {
		f := newLateJoinFixture(t, 4)
		f.inGameUser("host")
		f.inGameUser("guest").UnplugsPorts = capable
		room := f.createRoom("host", 2)
		room.LateJoinEnabled = true
		f.send("guest", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
		f.drain("guest")
		f.send("host", protocol.TypeRoomStart, struct{}{})
		begin := payloadOf[protocol.MatchBeginPayload](t, f.drain("guest"), protocol.TypeMatchBegin)
		want := 2
		if capable {
			want = 4
		}
		if begin.UnplugsPorts != capable || begin.Seats != want {
			t.Fatalf("capable %v: begin %+v", capable, begin)
		}
	}
}

func TestPrivateRoomKeepsItsOwnPorts(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	f.startMatch(2, "host", "guest")
	f.endMatch()
	f.room.Private = true
	if got := matchSeatsFor(f.room); got != 2 {
		t.Fatalf("a room that can't grow got %d ports", got)
	}
}

func TestGrowARunningRoomAndAddSomeone(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	joiner := f.inGameUser("joiner")
	match := f.startMatch(2, "host", "guest")

	f.send("joiner", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: f.room.ID})
	if joiner.CurrentRoom != nil {
		t.Fatal("joined a full room")
	}
	f.resize("guest", 4)
	if f.room.MaxPlayers != 2 {
		t.Fatal("a guest resized the room")
	}
	f.resize("host", 3)
	if f.room.MaxPlayers != 3 {
		t.Fatalf("size %d, want 3", f.room.MaxPlayers)
	}
	f.join("joiner")
	f.wantSeats(map[string]int{"joiner": 3})

	f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: joiner.ID})
	admit := match.CurrentAdmission()
	if admit == nil || admit.Slot != 3 {
		t.Fatalf("admission %+v", admit)
	}

	// The joiner is being added on P3: their seat and the size hold still, and
	// the host is shown that nothing changed.
	f.drain("host")
	f.swapSeats("host", 3, 2)
	f.swapSeats("host", 3, 1)
	f.resize("host", 4)
	f.wantSeats(map[string]int{"host": 1, "guest": 2, "joiner": 3})
	if f.room.MaxPlayers != 3 {
		t.Fatal("resized during a hand-off")
	}
	if got := roomStateOf(t, f.drain("host")); got.MaxPlayers != 3 {
		t.Fatalf("host was shown %d seats", got.MaxPlayers)
	}

	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo,
	})
	if joiner.CurrentMatch != match {
		t.Fatal("the joiner isn't in the match")
	}
}

func TestShrinkARunningRoom(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	f.inGameUser("waiter")
	match := f.startMatch(4, "host", "guest")
	f.join("waiter")
	f.swapSeats("host", 3, 4)
	f.wantSeats(map[string]int{"waiter": 4})

	// Whoever waits moves to a free seat; the players stay.
	f.resize("host", 3)
	if f.room.MaxPlayers != 3 {
		t.Fatalf("size %d, want 3", f.room.MaxPlayers)
	}
	f.wantSeats(map[string]int{"host": 1, "guest": 2, "waiter": 3})
	f.resize("host", 2)
	if f.room.MaxPlayers != 3 {
		t.Fatal("shrank below the players seated")
	}

	// A port the game has but the room doesn't isn't somewhere to go.
	f.drain("host")
	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 2, SlotB: 4})
	if match.CurrentAdmission() != nil || f.reseatFail("host") != protocol.ReasonInvalidSlots {
		t.Fatal("swapped past the room's seats")
	}
}

func TestShrinkKeepsAPlayersSeat(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	f.startMatch(4, "host", "guest")
	f.room.SwapSlots(2, 4) // as after a port swap
	f.drain("host")
	f.resize("host", 3)
	if f.room.MaxPlayers != 4 {
		t.Fatal("took away the seat of someone playing")
	}
	f.wantSeats(map[string]int{"guest": 4})
	if got := roomStateOf(t, f.drain("host")); got.MaxPlayers != 4 {
		t.Fatalf("host was shown %d seats", got.MaxPlayers)
	}
}

func TestMoveWaitingSeatsDuringAMatch(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	a, b := f.inGameUser("a"), f.inGameUser("b")
	match := f.startMatch(4, "host", "guest")
	f.join("a")
	f.join("b")

	f.swapSeats("guest", 3, 4)
	f.wantSeats(map[string]int{"a": 3, "b": 4})
	f.swapSeats("host", 3, 4)
	f.wantSeats(map[string]int{"a": 4, "b": 3})
	if match.Epoch != 0 {
		t.Fatal("moving someone who waits started a new session")
	}

	// A player's port is the game's: only MATCH_RESEAT moves it.
	f.swapSeats("host", 2, 3)
	f.wantSeats(map[string]int{"guest": 2, "b": 3})

	// Which takes whoever waits on the other seat along.
	f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: 3, SlotB: 2})
	admit := match.CurrentAdmission()
	if admit == nil {
		t.Fatal("no port swap")
	}
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo,
	})
	f.wantSeats(map[string]int{"host": 1, "guest": 3, "b": 2, "a": 4})
	if a.CurrentMatch != nil || b.CurrentMatch != nil {
		t.Fatal("a port swap put someone in the match")
	}
}

func TestInviteFromARunningMatch(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	for _, name := range []string{"host", "guest", "kart"} {
		f.inGameUser(name).PingCheck = true
	}
	kart := f.users["kart"]
	match := f.startMatch(2, "host", "guest")

	f.refusedWith("host", "kart", protocol.ChallengeUnavailable) // full
	f.resize("host", 3)
	f.drain("host")

	// The host and the other players alike.
	for _, from := range []string{"guest", "host"} {
		f.drain("kart")
		f.send(from, protocol.TypeChallengeSend, protocol.ChallengeSendRequest{ToUserID: kart.ID})
		sent := payloadOf[protocol.ChallengeSentPayload](t, f.drain(from), protocol.TypeChallengeSent)
		in := payloadOf[protocol.ChallengeIncomingPayload](t, f.drain("kart"), protocol.TypeChallengeIncoming)
		if !in.Invite || !in.InGame || in.RoomPlayers != 2 || in.RoomMax != 3 {
			t.Fatalf("invite from %s: %+v", from, in)
		}
		if sent.PingPeerUserID != 0 || in.PingPeerUserID != 0 {
			t.Fatal("a ping check runs over a player's connection")
		}
		f.respond("kart", in.ChallengeID, true)
		if kart.CurrentRoom != f.room || kart.CurrentMatch != nil {
			t.Fatalf("after %s's invite: room %v, match %v", from, kart.CurrentRoom, kart.CurrentMatch)
		}
		f.h.removeUserFromRoom(kart, f.room, "left")
	}

	// A build that couldn't be added is told apart, before and after sending.
	kart.ClientVersion = "v2"
	f.refusedWith("host", "kart", protocol.ChallengeVersion)
	kart.ClientVersion = "v1"

	// Without late join there's nothing to invite anyone to.
	match.Seats = 0
	f.refusedWith("host", "kart", protocol.ChallengeUnavailable)
}

func TestInviteAnsweredOnceTheMatchChanged(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	kart := f.inGameUser("kart")
	f.startMatch(3, "host", "guest")

	// The match ends first: an ordinary invite.
	f.send("host", protocol.TypeChallengeSend, protocol.ChallengeSendRequest{ToUserID: kart.ID})
	in := payloadOf[protocol.ChallengeIncomingPayload](t, f.drain("kart"), protocol.TypeChallengeIncoming)
	f.endMatch()
	f.respond("kart", in.ChallengeID, true)
	if kart.CurrentRoom != f.room {
		t.Fatal("the invite died with the match")
	}
}

func TestSeatsPastTheMatchsPortsTakeNobodyNew(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest").UnplugsPorts = false // so the match has the room's 2 ports
	late := f.inGameUser("late")
	f.startMatch(2, "host", "guest")
	f.resize("host", 3)
	if f.room.MaxPlayers != 3 {
		t.Fatalf("size %d, want 3", f.room.MaxPlayers)
	}
	offered := func() bool {
		for _, r := range f.h.buildRoomListPayload().Rooms {
			if r.ID == f.room.ID {
				return r.LateJoin
			}
		}
		t.Fatal("room not listed")
		return false
	}

	if offered() {
		t.Error("the list offers a seat the match has no port for")
	}
	if !inviteRefusal(f.users["host"], late, f.room) {
		t.Error("an invite to it isn't refused")
	}
	f.send("late", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: f.room.ID})
	if late.CurrentRoom != nil {
		t.Error("someone took it")
	}

	// A player who leaves frees a port.
	f.send("guest", protocol.TypeRoomLeave, struct{}{})
	if !offered() || inviteRefusal(f.users["host"], late, f.room) {
		t.Error("the free port isn't offered")
	}
	f.join("late")
	f.wantSeats(map[string]int{"late": 2})
}

func TestDropperCanBeMovedWithLateJoinOff(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("p2")
	f.inGameUser("p3")
	match := f.startMatch(4, "host", "p2", "p3")
	match.Seats = 0 // a match nobody can join
	f.drain("host")

	f.send("p3", protocol.TypeMatchFinished, struct{}{})
	st := payloadOf[protocol.RoomStatePayload](t, f.drain("host"), protocol.TypeRoomState)
	for _, p := range st.Players {
		if p.InMatch != (p.Username != "p3") {
			t.Errorf("%s: in the match %v", p.Username, p.InMatch)
		}
	}
	f.swapSeats("host", 3, 4)
	f.wantSeats(map[string]int{"p3": 4})
}

func TestJoiningEndsPingChecks(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	waiting := f.inGameUser("waiting")
	friend := f.inGameUser("friend")
	waiting.PingCheck, friend.PingCheck = true, true
	match := f.startMatch(4, "host", "guest")
	f.join("waiting")
	f.send("waiting", protocol.TypeChallengeSend, protocol.ChallengeSendRequest{ToUserID: friend.ID})
	sent := payloadOf[protocol.ChallengeSentPayload](t, f.drain("waiting"), protocol.TypeChallengeSent)
	if sent.PingPeerUserID != friend.ID {
		t.Fatalf("no ping check to end: %+v", sent)
	}
	f.drain("friend")

	f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: waiting.ID})
	admit := match.CurrentAdmission()
	if admit == nil {
		t.Fatal("no admission")
	}
	f.h.commitAdmission(f.room, match, admit, protocol.MatchAdmitSignalPayload{})
	for _, name := range []string{"waiting", "friend"} {
		payloadOf[protocol.PingCheckEndPayload](t, f.drain(name), protocol.TypePingCheckEnd)
	}
	if left := f.h.pingChecks.endWith(waiting); len(left) != 0 {
		t.Errorf("%d ping checks still ran over a player's connection", len(left))
	}
}

// With late join off nobody new gets in, but the host can still move the
// players anywhere in the room.
func TestMovePlayersToFreeSeatsWithLateJoinOff(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	guest := f.inGameUser("guest")
	f.inGameUser("late")
	room := f.createRoom("host", 3)
	f.room = room
	f.send("guest", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	f.drain("guest")
	f.send("host", protocol.TypeRoomStart, struct{}{})
	got := f.drain("guest")
	begin := payloadOf[protocol.MatchBeginPayload](t, got, protocol.TypeMatchBegin)
	if begin.Seats != 4 || !begin.UnplugsPorts {
		t.Fatalf("begin %+v, want 4 ports", begin)
	}
	st := roomStatePayload(room)
	if st.LateJoin || !st.Reseat || st.MatchPorts != 4 || matchHasPortsFor(room, 1) {
		t.Fatalf("room state %+v", st)
	}
	f.send("late", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	if f.users["late"].CurrentRoom != nil {
		t.Fatal("someone joined with late join off")
	}

	match := guest.CurrentMatch
	move := func(a, b int) {
		t.Helper()
		f.send("host", protocol.TypeMatchReseat, protocol.MatchReseatRequest{MatchID: match.ID, SlotA: a, SlotB: b})
		admit := match.CurrentAdmission()
		if admit == nil {
			t.Fatalf("P%d to P%d: %s", a, b, f.reseatFail("host"))
		}
		f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
			MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo,
		})
	}
	move(2, 3)
	f.wantSeats(map[string]int{"host": 1, "guest": 3})
	f.resize("host", 4)
	move(1, 4)
	f.wantSeats(map[string]int{"host": 4, "guest": 3})
	move(3, 4)
	f.wantSeats(map[string]int{"host": 3, "guest": 4})
}

func TestStaleHandOffDoesntHoldUpTheHost(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	waiting := f.inGameUser("waiting")
	match := f.startMatch(3, "host", "guest")
	f.join("waiting")
	stall := func() {
		t.Helper()
		f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: waiting.ID})
		if match.CurrentAdmission() == nil {
			t.Fatal("no admission")
		}
	}
	stall()
	f.resize("host", 4)
	if f.room.MaxPlayers != 3 {
		t.Fatal("resized during a hand-off")
	}
	match.CurrentAdmission().StartedAt = time.Now().Add(-admitStaleAfter - time.Second)
	f.resize("host", 4)
	if f.room.MaxPlayers != 4 || match.AdmissionRunning() {
		t.Fatal("a stale hand-off blocks resizing")
	}
	stall()
	match.CurrentAdmission().StartedAt = time.Now().Add(-admitStaleAfter - time.Second)
	f.swapSeats("host", 3, 4)
	f.wantSeats(map[string]int{"waiting": 4})
}

func TestSwapSendsTheRoomListOnlyWhenItChanges(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest").UnplugsPorts = false // so the match has the room's 3 ports
	f.inGameUser("waiting")
	f.startMatch(3, "host", "guest")
	f.join("waiting")
	f.resize("host", 4)
	listed := func(a, b int) bool { // sent, or due once its interval is over
		f.drain("host")
		f.h.roomListPending = false
		f.swapSeats("host", a, b)
		return f.h.roomListPending || hasType(f.drain("host"), protocol.TypeRoomList)
	}
	if !listed(3, 4) {
		t.Error("freeing the match's last port isn't shown in the list")
	}
	if !listed(4, 3) {
		t.Error("taking the match's last port isn't shown in the list")
	}

	g := newLateJoinFixture(t, 4)
	g.inGameUser("host")
	g.inGameUser("guest")
	g.inGameUser("waiting")
	g.startMatch(4, "host", "guest")
	g.join("waiting")
	f = g
	if listed(3, 4) {
		t.Error("a swap that changes nothing in the list sends it")
	}
}

// The room list is built on other goroutines than the room's own, while its
// players come, go and move (for go test -race).
func TestRoomListWhileSeatsChange(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	late := f.inGameUser("late")
	f.startMatch(3, "host", "guest")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20000 {
			matchHasPortsFor(f.room, 1)
		}
	}()
	for i := 0; ; i++ {
		select {
		case <-done:
			return
		default:
		}
		if i%2 == 0 {
			_ = f.room.AddPlayer(late)
		} else {
			f.room.SwapSlots(3, 2)
			f.room.RemovePlayer(late.ID)
		}
	}
}

func (f *lateJoinFixture) setLateJoin(name string, on bool) {
	f.t.Helper()
	f.send(name, protocol.TypeRoomUpdateLateJoin, protocol.RoomUpdateLateJoinRequest{Enabled: on})
}

func TestTurnLateJoinOnDuringAMatch(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	late := f.inGameUser("late")
	room := f.createRoom("host", 2)
	f.room = room
	f.send("guest", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	f.send("host", protocol.TypeRoomStart, struct{}{})
	match := f.users["host"].CurrentMatch
	if match == nil {
		t.Fatal("no match")
	}
	f.resize("host", 3)
	f.send("late", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	if late.CurrentRoom != nil {
		t.Fatal("joined with late join off")
	}

	f.setLateJoin("guest", true)
	if room.LateJoinEnabled {
		t.Fatal("a guest turned late join on")
	}
	f.drain("guest")
	f.h.roomListPending = false
	f.setLateJoin("host", true)
	envs := f.drain("guest")
	st := payloadOf[protocol.RoomStatePayload](t, envs, protocol.TypeRoomState)
	if !st.LateJoin || st.LateJoinEnabled == nil || !*st.LateJoinEnabled ||
		st.LateJoinSwitchable == nil || !*st.LateJoinSwitchable {
		t.Fatalf("room state %+v", st)
	}
	if _, sent := findEnvelope(envs, protocol.TypeRoomList); !sent && !f.h.roomListPending {
		t.Fatal("the room list doesn't hear that the match opened")
	}

	f.join("late")
	f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: late.ID})
	admit := match.CurrentAdmission()
	if admit == nil {
		t.Fatalf("not added: %+v", f.drain("host"))
	}
	f.drain("host")
	f.setLateJoin("host", false)
	if !room.LateJoinEnabled {
		t.Fatal("turned off while someone is being added")
	}
	if st := payloadOf[protocol.RoomStatePayload](t, f.drain("host"), protocol.TypeRoomState); !*st.LateJoinEnabled {
		t.Fatal("the host isn't told late join is still on")
	}
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo,
	})
	if late.CurrentMatch != match {
		t.Fatal("not in the match")
	}
}

func TestTurnLateJoinOffDuringAMatch(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.inGameUser("host")
	f.inGameUser("guest")
	waiting := f.inGameUser("waiting")
	other := f.inGameUser("other")
	match := f.startMatch(4, "host", "guest")
	f.join("waiting")
	f.setLateJoin("host", false)

	if waiting.CurrentRoom != f.room {
		t.Fatal("whoever waits lost their seat")
	}
	f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: waiting.ID})
	if match.AdmissionRunning() {
		t.Fatal("added someone with late join off")
	}
	f.send("other", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: f.room.ID})
	if other.CurrentRoom != nil {
		t.Fatal("joined with late join off")
	}
	f.setLateJoin("host", true)
	f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: waiting.ID})
	admit := match.CurrentAdmission()
	if admit == nil {
		t.Fatal("can't add anyone after turning it back on")
	}
	admit.StartedAt = time.Now().Add(-admitStaleAfter - time.Second)
	f.setLateJoin("host", false)
	if f.room.LateJoinEnabled {
		t.Fatal("a stale hand-off holds up the switch")
	}
	f.endMatch()
	if st := roomStatePayload(f.room); st.LateJoinSwitchable != nil || st.CanStartAlone {
		t.Fatalf("room state after the match %+v", st)
	}
}
