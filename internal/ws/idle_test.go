package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// idleOn turns on the two rules most tests are about. They're off by default.
const idleOn = `{"matchIdleMinutes": 20, "roomIdleMinutes": 120}`

// idleRig gives f a hub reading lobby.json cfg, on a clock the test moves
// with the function it returns. Call it before anyone joins.
func (f *lateJoinFixture) idleRig(cfg string) (advance func(time.Duration), reload func(string)) {
	f.t.Helper()
	reload = f.configured(cfg)
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	f.h.now = func() time.Time { return clock }
	return func(d time.Duration) { clock = clock.Add(d) }, reload
}

// reporter is a current client: it reports input and shows IDLE_WARNING.
func (f *lateJoinFixture) reporter(name string) *state.User {
	u := f.user(name, true)
	u.InputActivity = true
	f.h.clients[u.ID] = f.client(name)
	return u
}

// nonReporter is a client from before idle closes.
func (f *lateJoinFixture) nonReporter(name string) *state.User {
	u := f.user(name, true)
	f.h.clients[u.ID] = f.client(name)
	return u
}

// idleHeard is what one client was sent about idle rooms.
type idleHeard struct {
	types    []string
	warnings []protocol.IdleWarningPayload
	cleared  []protocol.IdleWarningClearedPayload
	left     []string // ROOM_LEFT reasons
	chat     []protocol.ChatMsgPayload
	notices  []string
	raw      map[string]string // the last of each type, as sent
}

func (f *lateJoinFixture) idleHeard(name string) idleHeard {
	f.t.Helper()
	out := idleHeard{raw: map[string]string{}}
	for _, env := range f.drain(name) {
		out.types = append(out.types, env.Type)
		out.raw[env.Type] = string(env.Data)
		var err error
		switch env.Type {
		case protocol.TypeIdleWarning:
			var w protocol.IdleWarningPayload
			err = json.Unmarshal(env.Data, &w)
			out.warnings = append(out.warnings, w)
		case protocol.TypeIdleWarningCleared:
			var c protocol.IdleWarningClearedPayload
			err = json.Unmarshal(env.Data, &c)
			out.cleared = append(out.cleared, c)
		case protocol.TypeRoomLeft:
			var l protocol.RoomLeftPayload
			err = json.Unmarshal(env.Data, &l)
			out.left = append(out.left, l.Reason)
		case protocol.TypeChatMsg:
			var m protocol.ChatMsgPayload
			err = json.Unmarshal(env.Data, &m)
			out.chat = append(out.chat, m)
		case protocol.TypeModNotice:
			var n protocol.ModNoticePayload
			err = json.Unmarshal(env.Data, &n)
			out.notices = append(out.notices, n.Text)
		}
		if err != nil {
			f.t.Fatalf("bad %s: %v", env.Type, err)
		}
	}
	return out
}

// quiet fails unless nobody named was told anything about idling.
func (f *lateJoinFixture) quiet(names ...string) {
	f.t.Helper()
	for _, name := range names {
		if got := f.idleHeard(name); len(got.warnings)+len(got.cleared)+len(got.left)+len(got.notices) != 0 {
			f.t.Fatalf("%s heard %v", name, got.types)
		}
	}
}

// warnedOnce fails unless each name got exactly one IDLE_WARNING, the same,
// and returns it.
func (f *lateJoinFixture) warnedOnce(names ...string) protocol.IdleWarningPayload {
	f.t.Helper()
	var first protocol.IdleWarningPayload
	for i, name := range names {
		got := f.idleHeard(name)
		if len(got.warnings) != 1 || len(got.cleared) != 0 || len(got.left) != 0 {
			f.t.Fatalf("%s heard %v", name, got.types)
		}
		if i == 0 {
			first = got.warnings[0]
		} else if got.warnings[0] != first {
			f.t.Fatalf("%s was warned %+v, %s %+v", name, got.warnings[0], names[0], first)
		}
	}
	return first
}

// clearedOnce fails unless each name got exactly one IDLE_WARNING_CLEARED.
func (f *lateJoinFixture) clearedOnce(want protocol.IdleWarningClearedPayload, names ...string) {
	f.t.Helper()
	for _, name := range names {
		got := f.idleHeard(name)
		if len(got.cleared) != 1 || got.cleared[0] != want || len(got.warnings) != 0 {
			f.t.Fatalf("%s heard %v (cleared %+v), want one clear %+v", name, got.types, got.cleared, want)
		}
	}
}

// closedForIdle fails unless room is gone and each name was told so.
func (f *lateJoinFixture) closedForIdle(room *state.Room, names ...string) {
	f.t.Helper()
	if f.h.state.GetRoom(room.ID) != nil {
		f.t.Fatal("the room is still open")
	}
	for _, name := range names {
		got := f.idleHeard(name)
		if len(got.left) != 1 || got.left[0] != protocol.ReasonIdle {
			f.t.Fatalf("%s heard %v (left %v)", name, got.types, got.left)
		}
		if u := f.users[name]; u.CurrentRoom != nil || u.CurrentMatch != nil || u.GetState() != state.UserStateIdle {
			f.t.Fatalf("%s is still in it: room %v, match %v, state %s", name, u.CurrentRoom, u.CurrentMatch, u.GetState())
		}
	}
}

func (f *lateJoinFixture) matchActivity(name string, matchID uint64) {
	f.send(name, protocol.TypeMatchActivity, protocol.MatchActivityRequest{MatchID: matchID})
}

func TestIdleMatchClosesWithoutInput(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	advance, _ := f.idleRig(idleOn) // matchIdleMinutes 20, idleWarningSeconds 120
	f.reporter("host")
	f.reporter("guest")
	match := f.startMatch(2, "host", "guest")
	room := f.room

	if next := f.h.sweepIdle(); !next.Equal(f.h.now().Add(18 * time.Minute)) {
		t.Fatalf("next check at %v, want the warning 18 minutes in", next.Sub(f.h.now()))
	}
	advance(18*time.Minute - time.Second)
	f.h.sweepIdle()
	f.quiet("host", "guest")

	advance(time.Second)
	f.h.sweepIdle()
	want := protocol.IdleWarningPayload{Scope: protocol.IdleScopeMatch, RoomID: room.ID, MatchID: match.ID,
		SecondsLeft: 120, Rule: protocol.IdleRuleMatchIdle, LimitMinutes: 20}
	if got := f.warnedOnce("host", "guest"); got != want {
		t.Fatalf("warning = %+v, want %+v", got, want)
	}
	// Warned once: a look in between says nothing more.
	advance(time.Minute)
	f.h.sweepIdle()
	f.quiet("host", "guest")

	// Input on either PC takes it back, for everyone.
	f.matchActivity("guest", match.ID)
	f.clearedOnce(protocol.IdleWarningClearedPayload{Scope: protocol.IdleScopeMatch, RoomID: room.ID, MatchID: match.ID},
		"host", "guest")

	// Twenty minutes after that input, the room closes.
	advance(18 * time.Minute)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest")
	advance(2*time.Minute - time.Second)
	f.h.sweepIdle()
	if f.h.state.GetRoom(room.ID) == nil {
		t.Fatal("closed before the warning ran out")
	}
	f.quiet("host", "guest")
	advance(time.Second)
	f.h.sweepIdle()
	f.closedForIdle(room, "host", "guest")
}

func TestIdleRoomClosesWithNothingDone(t *testing.T) {
	f := newLateJoinFixture(t, 3)
	advance, _ := f.idleRig(idleOn) // roomIdleMinutes 120
	f.reporter("host")
	f.reporter("guest")
	f.nonReporter("old")
	f.openRoom(3, "host", "guest", "old")
	room := f.room
	f.h.sweepIdle() // the room's clocks start now

	advance(118 * time.Minute)
	f.h.sweepIdle()
	want := protocol.IdleWarningPayload{Scope: protocol.IdleScopeRoom, RoomID: room.ID,
		SecondsLeft: 120, Rule: protocol.IdleRuleRoomIdle, LimitMinutes: 120}
	if got := f.warnedOnce("host", "guest"); got != want {
		t.Fatalf("warning = %+v, want %+v", got, want)
	}
	// A client that can't show the warning gets it as a room chat line from
	// nobody in particular.
	old := f.idleHeard("old")
	if len(old.warnings) != 0 || len(old.chat) != 1 || old.chat[0].FromUserID != 0 || old.chat[0].FromUsername != "Lobby" ||
		old.chat[0].Channel != channelRoom ||
		old.chat[0].Message != "Nothing has happened in this room for 2 hours. It closes in 2 minutes unless someone chats or changes a setting." {
		t.Fatalf("old client heard %v: %+v", old.types, old.chat)
	}

	// A chat line counts.
	f.send("guest", protocol.TypeChatSend, protocol.ChatSendRequest{Channel: channelRoom, Message: "still here"})
	f.clearedOnce(protocol.IdleWarningClearedPayload{Scope: protocol.IdleScopeRoom, RoomID: room.ID}, "host", "guest")
	f.quiet("old")

	// So does the warning's own button.
	advance(118 * time.Minute)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest")
	f.send("host", protocol.TypeRoomStillHere, protocol.RoomStillHereRequest{RoomID: room.ID + 1})
	f.quiet("host", "guest")
	f.send("host", protocol.TypeRoomStillHere, protocol.RoomStillHereRequest{RoomID: room.ID})
	f.clearedOnce(protocol.IdleWarningClearedPayload{Scope: protocol.IdleScopeRoom, RoomID: room.ID}, "host", "guest")

	// Nothing more: closed two hours after the last thing done.
	advance(118 * time.Minute)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest")
	f.idleHeard("old")
	advance(2 * time.Minute)
	f.h.sweepIdle()
	// The old client hears why before it's dropped from the room: it shows
	// nothing for ROOM_LEFT's reason.
	got := f.idleHeard("old")
	notice, left := -1, -1
	for i, typ := range got.types {
		switch typ {
		case protocol.TypeModNotice:
			notice = i
		case protocol.TypeRoomLeft:
			left = i
		}
	}
	if notice < 0 || left < notice || got.notices[0] != "Your room was closed: nothing happened in it for 2 hours." {
		t.Fatalf("old client heard %v, notices %v", got.types, got.notices)
	}
	if len(got.left) != 1 || got.left[0] != protocol.ReasonIdle {
		t.Fatalf("old client left with %v", got.left)
	}
	f.closedForIdle(room, "host", "guest")
	for _, r := range f.h.buildRoomListPayload().Rooms {
		if r.ID == room.ID {
			t.Fatal("the room list still has it")
		}
	}
}

func TestIdleRoomCountsWhatPeopleDo(t *testing.T) {
	f := newLateJoinFixture(t, 3)
	advance, _ := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	f.reporter("late")
	f.openRoom(3, "host", "guest")
	room := f.room
	f.h.sweepIdle()

	warned := func() {
		t.Helper()
		advance(118 * time.Minute)
		f.h.sweepIdle()
		f.warnedOnce("host", "guest")
	}
	cleared := func(names ...string) {
		t.Helper()
		f.clearedOnce(protocol.IdleWarningClearedPayload{Scope: protocol.IdleScopeRoom, RoomID: room.ID}, names...)
	}

	// Auto delay's own updates follow the ping, so they don't count...
	room.Players[1].DelayAuto = true
	warned()
	f.send("guest", protocol.TypeRoomUpdateDelay, protocol.RoomUpdateDelayRequest{Delay: 3, DelayAuto: true})
	f.quiet("host", "guest")
	// ...a delay picked by hand does.
	f.send("guest", protocol.TypeRoomUpdateDelay, protocol.RoomUpdateDelayRequest{Delay: 4})
	cleared("host", "guest")

	// A host's setting.
	warned()
	f.send("host", protocol.TypeRoomUpdateMaxPlayers, protocol.RoomUpdateMaxPlayersRequest{MaxPlayers: 4})
	cleared("host", "guest")

	// Someone joining.
	warned()
	f.send("late", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	cleared("host", "guest", "late")

	// Someone leaving.
	advance(118 * time.Minute)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest", "late")
	f.send("late", protocol.TypeRoomLeave, nil)
	cleared("host", "guest")
	f.idleHeard("late")

	// A match starting, and the match ending.
	warned()
	f.send("host", protocol.TypeRoomStart, nil)
	cleared("host", "guest")
	match := f.users["host"].CurrentMatch
	if match == nil {
		t.Fatal("the match didn't start")
	}
	advance(10 * time.Minute)
	f.matchActivity("host", match.ID)
	f.send("host", protocol.TypeMatchFinished, nil)
	if f.h.sweepIdle(); f.users["host"].CurrentMatch != nil {
		t.Fatal("the match didn't end")
	}
	advance(117 * time.Minute)
	f.h.sweepIdle()
	f.quiet("host", "guest") // two hours from the match's end, not from before it
	advance(time.Minute)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest")
}

func TestIdleMatchWithAnOldClientGoesByLengthOnly(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	advance, _ := f.idleRig(`{"matchMaxMinutes": 60}`)
	f.reporter("host")
	f.nonReporter("old")
	match := f.startMatch(2, "host", "old")
	room := f.room

	// The old client can't report input, so the match never looks idle.
	advance(55 * time.Minute)
	f.h.sweepIdle()
	f.quiet("host", "old")

	advance(3 * time.Minute)
	f.h.sweepIdle()
	want := protocol.IdleWarningPayload{Scope: protocol.IdleScopeMatch, RoomID: room.ID, MatchID: match.ID,
		SecondsLeft: 120, Rule: protocol.IdleRuleMatchMax, LimitMinutes: 60}
	if got := f.warnedOnce("host"); got != want {
		t.Fatalf("warning = %+v, want %+v", got, want)
	}
	old := f.idleHeard("old")
	if len(old.chat) != 1 ||
		old.chat[0].Message != "This game has run for 1 hour, as long as a game can run here. This room closes in 2 minutes." {
		t.Fatalf("old client heard %v: %+v", old.types, old.chat)
	}
	// Input doesn't put off the longest a match may run.
	f.matchActivity("host", match.ID)
	f.quiet("host", "old")
	advance(2 * time.Minute)
	f.h.sweepIdle()
	got := f.idleHeard("old")
	if len(got.notices) != 1 || got.notices[0] != "Your room was closed: its game ran for 1 hour, as long as a game can run here." {
		t.Fatalf("old client heard %v: %v", got.types, got.notices)
	}
	f.closedForIdle(room, "host")
}

func TestIdleMatchFollowsWhoPlaysIt(t *testing.T) {
	f := newLateJoinFixture(t, 3)
	advance, _ := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	old := f.nonReporter("old")
	match := f.startMatch(3, "host", "guest")
	room := f.room
	advance(18 * time.Minute)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest")

	// A PC that can't report joins the match: that's input, and from then on
	// the match can't be held to input at all.
	f.send("old", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: old.ID})
	admit := match.CurrentAdmission()
	if admit == nil {
		t.Fatalf("no late join: %v", f.idleHeard("host").types)
	}
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo})
	if old.CurrentMatch != match {
		t.Fatal("the late join didn't commit")
	}
	f.clearedOnce(protocol.IdleWarningClearedPayload{Scope: protocol.IdleScopeMatch, RoomID: room.ID, MatchID: match.ID},
		"host", "guest")
	f.idleHeard("old")
	advance(3 * time.Hour)
	f.h.sweepIdle()
	f.quiet("host", "guest", "old")

	// It leaves the match: the others' input counts again, and they haven't
	// given any for hours. The warning still gives them its whole time.
	f.send("old", protocol.TypeMatchFinished, nil)
	f.idleHeard("host")
	f.idleHeard("guest")
	f.h.sweepIdle()
	if got := f.warnedOnce("host", "guest"); got.Rule != protocol.IdleRuleMatchIdle || got.SecondsLeft != 120 {
		t.Fatalf("warning = %+v", got)
	}
	advance(2 * time.Minute)
	f.h.sweepIdle()
	f.closedForIdle(room, "host", "guest", "old")
}

func TestIdleIgnoresInputFromOutsideTheMatch(t *testing.T) {
	f := newLateJoinFixture(t, 3)
	advance, _ := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	f.reporter("waiting")
	f.reporter("stranger")
	match := f.startMatch(3, "host", "guest")
	room := f.room
	f.send("waiting", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	if f.users["waiting"].CurrentRoom != room {
		t.Fatal("waiting didn't join")
	}
	f.idleHeard("host")
	f.idleHeard("guest")
	f.idleHeard("waiting")
	advance(18 * time.Minute)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest", "waiting")

	f.matchActivity("stranger", match.ID)  // not in the room
	f.matchActivity("waiting", match.ID)   // in the room, not in the match
	f.matchActivity("guest", match.ID+100) // in the match, naming another
	f.send("host", protocol.TypeRoomStillHere, protocol.RoomStillHereRequest{RoomID: room.ID})
	f.send("guest", protocol.TypeChatSend, protocol.ChatSendRequest{Channel: channelRoom, Message: "brb"})
	got := f.idleHeard("host")
	if len(got.cleared) != 0 {
		t.Fatalf("cleared by something other than input: %v", got.types)
	}
	f.idleHeard("guest")
	f.idleHeard("waiting")

	advance(2 * time.Minute)
	f.h.sweepIdle()
	f.closedForIdle(room, "host", "guest", "waiting")
}

func TestIdleMatchActivityFloodCountsOncePerSecond(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	advance, _ := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	match := f.startMatch(2, "host", "guest")
	pc := f.users["guest"]
	played := func() time.Time {
		f.h.idle.mu.Lock()
		defer f.h.idle.mu.Unlock()
		return f.h.idle.rooms[f.room.ID].played[pc.ID]
	}

	c := f.client("guest") // one connection: the window is its own
	raw, _ := json.Marshal(protocol.MatchActivityRequest{MatchID: match.ID})
	advance(time.Minute)
	f.h.dispatch(c, protocol.Envelope{Type: protocol.TypeMatchActivity, Data: raw})
	counted := f.h.now()
	if !played().Equal(counted) {
		t.Fatal("the first report didn't count")
	}
	advance(500 * time.Millisecond)
	for range 10000 {
		f.h.dispatch(c, protocol.Envelope{Type: protocol.TypeMatchActivity, Data: raw})
	}
	if !played().Equal(counted) {
		t.Fatal("a flood inside the second counted")
	}
	f.quiet("host", "guest")
	advance(600 * time.Millisecond)
	f.h.dispatch(c, protocol.Envelope{Type: protocol.TypeMatchActivity, Data: raw})
	if !played().Equal(f.h.now()) {
		t.Fatal("a report a second later didn't count")
	}
}

func TestIdleCloseCleansUpLikeTheHostLeaving(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	advance, _ := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	viewer := f.reporter("viewer")
	viewer.SetState(state.UserStateIdle) // as logged in
	match := f.startMatch(2, "host", "guest")
	room := f.room
	f.broadcasting(match)
	f.watch("viewer", match)
	if viewer.GetState() != state.UserStateSpectating {
		t.Fatalf("viewer is %s", viewer.GetState())
	}
	for _, name := range []string{"host", "guest", "viewer"} {
		f.drain(name)
	}

	advance(20 * time.Minute)
	f.h.sweepIdle()
	advance(2 * time.Minute)
	f.h.sweepIdle()

	// The players: out of the room, told why, back in the lobby. Nobody
	// "dropped from the game".
	for _, name := range []string{"host", "guest"} {
		got := f.idleHeard(name)
		if len(got.left) != 1 || got.left[0] != protocol.ReasonIdle {
			f.t.Fatalf("%s heard %v", name, got.types)
		}
		for _, m := range got.chat {
			if strings.Contains(m.Message, "dropped") {
				t.Fatalf("%s heard %q", name, m.Message)
			}
		}
		if raw := got.raw[protocol.TypeBroadcastViewerCount]; raw != fmt.Sprintf(`{"matchId":%d,"viewerCount":0}`, match.ID) {
			t.Fatalf("%s's last viewer count = %s", name, raw)
		}
		u := f.users[name]
		if u.CurrentRoom != nil || u.CurrentMatch != nil || u.GetState() != state.UserStateIdle {
			t.Fatalf("%s: room %v, match %v, state %s", name, u.CurrentRoom, u.CurrentMatch, u.GetState())
		}
	}
	// The viewer: the live replay ended, as when the host leaves.
	got := f.idleHeard("viewer")
	if raw := got.raw[protocol.TypeSpectateEnd]; raw != fmt.Sprintf(`{"matchId":%d,"reason":"match_over"}`, match.ID) {
		t.Fatalf("viewer heard %v, SPECTATE_END %s", got.types, raw)
	}
	// Back in the lobby once its stream stops, on the stream's goroutine.
	waitUserState(t, viewer, state.UserStateIdle)
	// And nothing left behind: the room, the match, the live replay, the
	// clocks.
	if f.h.state.GetRoom(room.ID) != nil || f.h.state.GetMatch(match.ID) != nil {
		t.Fatal("the room or the match is still there")
	}
	if _, ok, _ := f.h.broadcasts.roomBroadcast(room.ID); ok || f.h.broadcasts.byMatch[match.ID] != nil {
		t.Fatal("the live replay is still there")
	}
	if len(f.h.idle.rooms) != 0 {
		t.Fatalf("clocks left: %+v", f.h.idle.rooms)
	}
	for _, r := range f.h.buildRoomListPayload().Rooms {
		if r.ID == room.ID {
			t.Fatal("the room list still has it")
		}
	}
	// Closing again does nothing.
	f.h.closeIdleRoom(room)
	f.h.removeUserFromRoom(f.users["host"], room, protocol.ReasonIdle)
	if got := f.idleHeard("guest"); len(got.left) != 0 {
		t.Fatalf("closed twice: %v", got.types)
	}
}

func TestIdleCloseLosesToInputOrTheMatchEnding(t *testing.T) {
	// A close sweepIdle decided on, run after the match ended.
	f := newLateJoinFixture(t, 2)
	advance, _ := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	f.startMatch(2, "host", "guest")
	room := f.room
	advance(20 * time.Minute)
	f.h.sweepIdle()
	advance(2 * time.Minute)
	f.send("host", protocol.TypeMatchFinished, nil)
	f.h.closeIdleRoom(room)
	if f.h.state.GetRoom(room.ID) != room || f.users["guest"].CurrentRoom != room {
		t.Fatal("closed after the match ended")
	}
	f.idleHeard("host")
	if got := f.idleHeard("guest"); len(got.cleared) != 1 || got.cleared[0].Scope != protocol.IdleScopeMatch {
		t.Fatalf("guest heard %v", got.types)
	}

	// ...after input.
	g := newLateJoinFixture(t, 2)
	advance, _ = g.idleRig(idleOn)
	g.reporter("host")
	g.reporter("guest")
	match := g.startMatch(2, "host", "guest")
	advance(20 * time.Minute)
	g.h.sweepIdle()
	advance(2 * time.Minute)
	g.matchActivity("guest", match.ID)
	g.h.closeIdleRoom(g.room)
	if g.h.state.GetRoom(g.room.ID) == nil {
		t.Fatal("closed after input")
	}

	// ...after the room started a match.
	k := newLateJoinFixture(t, 2)
	advance, _ = k.idleRig(idleOn)
	k.reporter("host")
	k.reporter("guest")
	k.openRoom(2, "host", "guest")
	k.h.sweepIdle()
	advance(120 * time.Minute)
	k.h.sweepIdle()
	advance(2 * time.Minute)
	k.send("host", protocol.TypeRoomStart, nil)
	k.h.closeIdleRoom(k.room)
	if k.h.state.GetRoom(k.room.ID) == nil || k.users["guest"].CurrentMatch == nil {
		t.Fatal("closed after a match started")
	}
}

// Whoever arrives after the warning hears it too, with the time that's left:
// on joining the room, and again on joining its match.
func TestIdleWarningReachesWhoeverArrivesAfterIt(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	advance, _ := f.idleRig(`{"matchMaxMinutes": 60}`)
	f.reporter("host")
	f.reporter("guest")
	joiner := f.reporter("joiner")
	f.nonReporter("old")
	match := f.startMatch(4, "host", "guest")
	room := f.room
	advance(58 * time.Minute)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest")

	f.drain("joiner")
	advance(30 * time.Second)
	f.send("joiner", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	want := protocol.IdleWarningPayload{Scope: protocol.IdleScopeMatch, RoomID: room.ID, MatchID: match.ID,
		SecondsLeft: 90, Rule: protocol.IdleRuleMatchMax, LimitMinutes: 60}
	got := f.idleHeard("joiner")
	if len(got.warnings) != 1 || got.warnings[0] != want {
		t.Fatalf("joiner heard %v: %+v, want %+v", got.types, got.warnings, want)
	}
	// After ROOM_JOIN_OK: a client ignores a warning about a room it isn't in.
	if got.types[0] != protocol.TypeRoomJoinOK {
		t.Fatalf("joiner heard %v", got.types)
	}
	f.send("old", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	if got := f.idleHeard("old"); len(got.warnings) != 0 || len(got.chat) != 1 ||
		!strings.HasSuffix(got.chat[0].Message, "This room closes in about 2 minutes.") {
		t.Fatalf("old client heard %v: %+v", got.types, got.chat)
	}
	f.quiet("host", "guest") // they've been told

	f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: joiner.ID})
	admit := match.CurrentAdmission()
	if admit == nil {
		t.Fatal("no late join")
	}
	advance(30 * time.Second)
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo})
	if joiner.CurrentMatch != match {
		t.Fatal("the late join didn't commit")
	}
	want.SecondsLeft = 60
	if got := f.warnedOnce("joiner"); got != want {
		t.Fatalf("on joining the match: %+v, want %+v", got, want)
	}
	f.quiet("host", "guest", "old")

	advance(time.Minute)
	f.h.sweepIdle()
	f.closedForIdle(room, "host", "guest", "joiner")
}

// A warning input takes back reaches someone who only joins the room, which
// isn't input.
func TestIdleMatchWarningReachesARoomJoiner(t *testing.T) {
	f := newLateJoinFixture(t, 3)
	advance, reload := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	f.reporter("joiner")
	f.reporter("late")
	match := f.startMatch(4, "host", "guest")
	advance(18 * time.Minute)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest")
	advance(time.Minute)
	f.send("joiner", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: f.room.ID})
	if got := f.warnedOnce("joiner"); got.Rule != protocol.IdleRuleMatchIdle || got.SecondsLeft != 60 {
		t.Fatalf("warning = %+v", got)
	}
	f.matchActivity("host", match.ID)
	f.clearedOnce(protocol.IdleWarningClearedPayload{Scope: protocol.IdleScopeMatch, RoomID: f.room.ID, MatchID: match.ID},
		"host", "guest", "joiner")

	// The rule's off, and the check that takes its warning back hasn't come.
	advance(18 * time.Minute)
	f.h.sweepIdle()
	reload(`{}`)
	f.send("late", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: f.room.ID})
	f.quiet("late")
}

func TestIdleCloseDuringALateJoin(t *testing.T) {
	f := newLateJoinFixture(t, 3)
	advance, _ := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	joiner := f.reporter("joiner")
	match := f.startMatch(3, "host", "guest")
	room := f.room
	f.send("joiner", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	advance(20 * time.Minute)
	f.h.sweepIdle()
	f.send("host", protocol.TypeMatchAdmit, protocol.MatchAdmitRequest{MatchID: match.ID, UserID: joiner.ID})
	admit := match.CurrentAdmission()
	if admit == nil {
		t.Fatal("no late join")
	}
	for _, name := range []string{"host", "guest", "joiner"} {
		f.drain(name)
	}

	advance(2 * time.Minute)
	f.h.sweepIdle()
	// The joiner hears the hand-off end, then the room close.
	abort, left := -1, -1
	var types []string
	for i, env := range f.drain("joiner") {
		types = append(types, env.Type)
		switch env.Type {
		case protocol.TypeMatchAdmitSignal:
			if !strings.Contains(string(env.Data), `"step":"abort"`) ||
				!strings.Contains(string(env.Data), `"reason":"match_over"`) {
				t.Fatalf("abort = %s", env.Data)
			}
			abort = i
		case protocol.TypeRoomLeft:
			left = i
		}
	}
	if abort < 0 || left < abort {
		t.Fatalf("joiner heard %v", types)
	}
	if match.CurrentAdmission() != nil {
		t.Fatal("the hand-off is still running")
	}
	f.closedForIdle(room, "host", "guest")
	// The host's go, arriving now, finds nothing to commit.
	f.send("host", protocol.TypeMatchAdmitSignal, protocol.MatchAdmitSignalPayload{
		MatchID: match.ID, AdmitID: admit.ID, Step: protocol.AdmitStepGo})
	if joiner.CurrentMatch != nil {
		t.Fatal("joined a closed match")
	}
}

func TestIdleReloadShortensOrTurnsOffARule(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	advance, reload := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	match := f.startMatch(2, "host", "guest")
	room := f.room
	advance(10 * time.Minute)
	f.h.sweepIdle()
	f.quiet("host", "guest")

	// Shortened past what's already gone by: warned at once, with the whole
	// warning.
	reload(`{"matchIdleMinutes": 5}`)
	f.h.sweepIdle()
	if got := f.warnedOnce("host", "guest"); got.SecondsLeft != 120 || got.LimitMinutes != 5 {
		t.Fatalf("warning = %+v", got)
	}
	// Turned off: the warning is taken back, and nothing closes.
	advance(time.Minute)
	reload(`{"matchIdleMinutes": 0}`)
	f.h.sweepIdle()
	f.clearedOnce(protocol.IdleWarningClearedPayload{Scope: protocol.IdleScopeMatch, RoomID: room.ID, MatchID: match.ID},
		"host", "guest")
	advance(10 * time.Hour)
	if next := f.h.sweepIdle(); !next.IsZero() {
		t.Fatalf("next check at %v with every rule for a match off", next)
	}
	f.quiet("host", "guest")

	// A rule lengthened past its warning takes it back too.
	reload(`{"matchIdleMinutes": 30}`)
	f.h.sweepIdle()
	f.warnedOnce("host", "guest")
	reload(`{"matchIdleMinutes": 1440}`)
	f.h.sweepIdle()
	f.clearedOnce(protocol.IdleWarningClearedPayload{Scope: protocol.IdleScopeMatch, RoomID: room.ID, MatchID: match.ID},
		"host", "guest")
	if f.h.state.GetRoom(room.ID) == nil {
		t.Fatal("closed")
	}
}

func TestIdleReloadCuesACheck(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	_, reload := f.idleRig(`{}`)
	reload(`{"spectatorChatForPlayers": false}`)
	select {
	case <-f.h.idleKick:
		t.Fatal("a reload that didn't touch the idle rules cued a check")
	default:
	}
	reload(`{"roomIdleMinutes": 30}`)
	select {
	case <-f.h.idleKick:
	default:
		t.Fatal("changing an idle rule didn't cue a check")
	}
}

func TestIdleTimerFiresAtTheWarningAndTheClose(t *testing.T) {
	// The real Run loop and clock, with half-second idle minutes:
	// roomIdleMinutes 10 is five seconds, and idleWarningSeconds 300 warns
	// 2.5 seconds (half of it) before.
	f := newLateJoinFixture(t, 2)
	f.configured(`{"roomIdleMinutes": 10, "matchIdleMinutes": 0, "idleWarningSeconds": 300}`)
	f.h.idleMinute = 500 * time.Millisecond
	f.reporter("host")
	f.reporter("guest")
	f.openRoom(2, "host", "guest")
	start := time.Now()
	f.h.noteRoomActivity(f.room)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.h.Run(ctx)

	inbox := f.inbox["guest"]
	wait := func(msgType string) time.Duration {
		t.Helper()
		deadline := time.After(20 * time.Second)
		for {
			select {
			case b := <-inbox:
				var env protocol.Envelope
				_ = json.Unmarshal(b, &env)
				if env.Type == msgType {
					return time.Since(start)
				}
			case <-deadline:
				t.Fatalf("no %s", msgType)
			}
		}
	}
	if at := wait(protocol.TypeIdleWarning); at < 2500*time.Millisecond || at > 3500*time.Millisecond {
		t.Fatalf("warned at %v, want about 2.5s", at)
	}
	if at := wait(protocol.TypeRoomLeft); at < 5*time.Second || at > 6*time.Second {
		t.Fatalf("closed at %v, want about 5s", at)
	}
}

func TestIdleHelloAndWire(t *testing.T) {
	h := NewHub(state.New(), "", protocol.ICEConfiguration{}, nil, nil)
	inbox := make(chan []byte, 16)
	c := &Client{hub: h, send: inbox}
	raw, _ := json.Marshal(map[string]any{"username": "mira", "clientVersion": "vdev-test", "iceSupported": true,
		"inputActivity": true})
	if err := h.handleHello(c, protocol.Envelope{Type: protocol.TypeHello, Data: raw}); err != nil {
		t.Fatal(err)
	}
	if !c.user.InputActivity {
		t.Fatal("HELLO inputActivity wasn't kept")
	}
	env := <-inbox
	if !strings.Contains(string(env), `"idleClose":true`) {
		t.Fatalf("HELLO_OK = %s", env)
	}

	// The exact bytes of each new message.
	f := newLateJoinFixture(t, 2)
	advance, _ := f.idleRig(idleOn)
	f.reporter("host")
	f.reporter("guest")
	match := f.startMatch(2, "host", "guest")
	advance(18 * time.Minute)
	f.h.sweepIdle()
	got := f.idleHeard("guest")
	want := fmt.Sprintf(`{"scope":"match","roomId":%d,"matchId":%d,"secondsLeft":120,"rule":"matchIdle","limitMinutes":20}`,
		f.room.ID, match.ID)
	if got.raw[protocol.TypeIdleWarning] != want {
		t.Fatalf("IDLE_WARNING = %s\nwant %s", got.raw[protocol.TypeIdleWarning], want)
	}
	f.matchActivity("host", match.ID)
	got = f.idleHeard("guest")
	if want := fmt.Sprintf(`{"scope":"match","roomId":%d,"matchId":%d}`, f.room.ID, match.ID); got.raw[protocol.TypeIdleWarningCleared] != want {
		t.Fatalf("IDLE_WARNING_CLEARED = %s\nwant %s", got.raw[protocol.TypeIdleWarningCleared], want)
	}
	f.send("host", protocol.TypeMatchFinished, nil)
	advance(118 * time.Minute)
	f.h.sweepIdle()
	f.idleHeard("host")
	got = f.idleHeard("guest")
	if want := fmt.Sprintf(`{"scope":"room","roomId":%d,"secondsLeft":120,"rule":"roomIdle","limitMinutes":120}`, f.room.ID); got.raw[protocol.TypeIdleWarning] != want {
		t.Fatalf("IDLE_WARNING = %s\nwant %s", got.raw[protocol.TypeIdleWarning], want)
	}
	f.send("host", protocol.TypeRoomStillHere, protocol.RoomStillHereRequest{RoomID: f.room.ID})
	if want := fmt.Sprintf(`{"scope":"room","roomId":%d}`, f.room.ID); f.idleHeard("guest").raw[protocol.TypeIdleWarningCleared] != want {
		t.Fatal("room IDLE_WARNING_CLEARED isn't", want)
	}
	advance(120 * time.Minute)
	f.h.sweepIdle()
	advance(2 * time.Minute)
	f.h.sweepIdle()
	if got := f.idleHeard("guest").raw[protocol.TypeRoomLeft]; got != `{"reason":"idle"}` {
		t.Fatalf("ROOM_LEFT = %s", got)
	}
}

func TestIdleTexts(t *testing.T) {
	for n, want := range map[int]string{1: "1 minute", 20: "20 minutes", 60: "1 hour", 90: "1 hour 30 minutes",
		120: "2 hours", 1440: "1 day", 10080: "7 days", 1500: "25 hours"} {
		if got := minutesText(n); got != want {
			t.Fatalf("minutesText(%d) = %q, want %q", n, got, want)
		}
	}
	for n, want := range map[int]string{30: "30 seconds", 60: "1 minute", 89: "89 seconds", 120: "2 minutes",
		150: "about 3 minutes", 600: "10 minutes"} {
		if got := secondsText(n); got != want {
			t.Fatalf("secondsText(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestRoomDissolvesOnce(t *testing.T) {
	// Another path is ending the room already (an idle close as its host
	// leaves, say): the host's leave doesn't tell the members a second time.
	f := newLateJoinFixture(t, 2)
	f.user("host", true)
	f.user("guest", true)
	f.openRoom(2, "host", "guest")
	if !f.room.MarkClosed() {
		t.Fatal("the first claim was refused")
	}
	f.drain("guest")
	f.send("host", protocol.TypeRoomLeave, nil)
	if _, ok := findEnvelope(f.drain("guest"), protocol.TypeRoomLeft); ok {
		t.Fatal("the members were told twice")
	}
	if _, ok := findEnvelope(f.drain("host"), protocol.TypeRoomLeft); !ok {
		t.Fatal("the host wasn't told it left")
	}
	if f.room.MarkClosed() {
		t.Fatal("claimed twice")
	}
}
