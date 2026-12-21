package ws

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jay-day/rmgk-lobby/internal/moderation"
	"github.com/jay-day/rmgk-lobby/internal/modlog"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// sharesSpectatorChat is a current client: it shows spectator chat and
// follows lobby.json's spectatorChatForPlayers as it changes.
func (f *lateJoinFixture) sharesSpectatorChat(name string) *state.User {
	u := f.socialUser(name)
	u.SpectatorChat = true
	u.SpectatorChatLive = true
	return u
}

// loggedInWithoutLive is a client that shows spectator chat but doesn't
// follow spectatorChatForPlayers (no HELLO spectatorChatLive), logged in
// now: it keeps what its HELLO_OK said.
func (f *lateJoinFixture) loggedInWithoutLive(name string) *state.User {
	f.t.Helper()
	u := f.socialUser(name)
	u.SpectatorChat = true
	f.h.sendHelloOK(f.h.clients[u.ID], "", protocol.HelloOKResponse{UserID: u.ID, Username: name})
	if _, ok := findEnvelope(f.drain(name), protocol.TypeHelloOK); !ok {
		f.t.Fatalf("%s got no HELLO_OK", name)
	}
	return u
}

// broadcasting starts a broadcast of m, hosted by its first player.
func (f *lateJoinFixture) broadcasting(m *state.Match) {
	f.t.Helper()
	ids := make([]uint64, 0, len(m.Players))
	for _, player := range m.Players {
		ids = append(ids, player.ID)
	}
	if !f.h.broadcasts.begin(m.ID, m.RoomID, m.Players[0].ID, ids, "", false) {
		f.t.Fatal("broadcast didn't begin")
	}
	f.t.Cleanup(func() { f.h.broadcasts.endByMatch(m.ID) })
}

func (f *lateJoinFixture) watch(name string, m *state.Match) {
	f.t.Helper()
	f.h.broadcasts.spectateStart(f.client(name), m.ID)
	if !f.watching(name, m) {
		f.t.Fatalf("%s isn't watching", name)
	}
}

func (f *lateJoinFixture) watching(name string, m *state.Match) bool {
	b := f.h.broadcasts.byMatch[m.ID]
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.spectators[f.users[name].ID] != nil
}

func (f *lateJoinFixture) sayOnSpectatorChat(name, message string) {
	f.t.Helper()
	f.send(name, protocol.TypeChatSend, protocol.ChatSendRequest{Channel: channelSpectate, Message: message})
}

func (f *lateJoinFixture) chatHeardBy(name string) []protocol.ChatMsgPayload {
	f.t.Helper()
	var out []protocol.ChatMsgPayload
	for _, env := range f.drain(name) {
		if env.Type != protocol.TypeChatMsg {
			continue
		}
		var msg protocol.ChatMsgPayload
		if err := json.Unmarshal(env.Data, &msg); err != nil {
			f.t.Fatalf("bad chat: %v", err)
		}
		out = append(out, msg)
	}
	return out
}

// heardOnce fails unless name got exactly this line, and returns it.
func (f *lateJoinFixture) heardOnce(name, message string) protocol.ChatMsgPayload {
	f.t.Helper()
	got := f.chatHeardBy(name)
	if len(got) != 1 || got[0].Message != message || got[0].Channel != channelSpectate {
		f.t.Fatalf("%s heard %+v, want %q", name, got, message)
	}
	return got[0]
}

func (f *lateJoinFixture) heardNothing(name string) {
	f.t.Helper()
	if got := f.chatHeardBy(name); len(got) != 0 {
		f.t.Fatalf("%s heard %+v", name, got)
	}
}

func spectatorChatMatch(t *testing.T) (*lateJoinFixture, *state.Match) {
	f := newLateJoinFixture(t, 4)
	f.sharesSpectatorChat("mira")
	f.sharesSpectatorChat("kart")
	f.sharesSpectatorChat("viewer")
	match := f.startMatch(2, "mira", "kart")
	f.broadcasting(match)
	f.watch("viewer", match)
	return f, match
}

func TestSpectatorCommentsReachThePlayers(t *testing.T) {
	f, _ := spectatorChatMatch(t)

	f.sayOnSpectatorChat("viewer", "that edgeguard!!")

	for _, name := range []string{"viewer", "mira", "kart"} {
		if got := f.heardOnce(name, "that edgeguard!!"); got.FromPlayer {
			t.Fatalf("%s was told a viewer is a player", name)
		}
	}
}

func TestPlayersCanAnswerTheirSpectators(t *testing.T) {
	f, _ := spectatorChatMatch(t)

	f.sayOnSpectatorChat("mira", "ty, close one")

	for _, name := range []string{"viewer", "mira", "kart"} {
		got := f.heardOnce(name, "ty, close one")
		if !got.FromPlayer || got.FromUsername != "mira" {
			t.Fatalf("%s got %+v", name, got)
		}
	}
}

func TestOldSpectatorsKeepThePromiseTheirClientMade(t *testing.T) {
	f, match := spectatorChatMatch(t)
	f.socialUser("oldviewer") // told the players can't read this
	f.watch("oldviewer", match)

	f.sayOnSpectatorChat("oldviewer", "kart keeps rolling in")

	f.heardOnce("oldviewer", "kart keeps rolling in")
	f.heardOnce("viewer", "kart keeps rolling in")
	f.heardNothing("mira")
	f.heardNothing("kart")

	// They still see what the players say, like anyone else watching.
	f.sayOnSpectatorChat("mira", "gg")
	f.heardOnce("oldviewer", "gg")
}

func TestOldPlayersGetNothingAndCantPost(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.sharesSpectatorChat("mira")
	f.socialUser("oldplayer")
	f.sharesSpectatorChat("viewer")
	match := f.startMatch(2, "mira", "oldplayer")
	f.broadcasting(match)
	f.watch("viewer", match)

	f.sayOnSpectatorChat("viewer", "hello")
	f.heardOnce("mira", "hello")
	f.heardNothing("oldplayer")
	f.chatHeardBy("viewer")

	f.sayOnSpectatorChat("oldplayer", "from an old client")
	f.heardNothing("mira")
	f.heardNothing("viewer")
}

func TestSpectatorChatStaysWithThoseInTheMatch(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.sharesSpectatorChat("mira")
	kart := f.sharesSpectatorChat("kart")
	waiting := f.sharesSpectatorChat("waiting")
	f.sharesSpectatorChat("viewer")
	f.sharesSpectatorChat("lobby")
	match := f.startMatch(3, "mira", "kart")
	f.broadcasting(match)
	f.watch("viewer", match)
	// Seated beside the running match, not in it yet.
	if err := f.h.seatUser(waiting, f.room, state.UserStateInRoom); err != nil {
		t.Fatal(err)
	}
	f.drain("waiting")

	f.sayOnSpectatorChat("viewer", "one")
	f.heardNothing("waiting")
	f.heardNothing("lobby")
	f.heardOnce("mira", "one")
	f.chatHeardBy("kart")
	f.chatHeardBy("viewer")

	// Nor can they post, and neither can someone in the lobby.
	f.sayOnSpectatorChat("waiting", "from the room")
	f.sayOnSpectatorChat("lobby", "from the lobby")
	f.heardNothing("viewer")
	f.heardNothing("mira")

	// Dropping out ends it.
	kart.CurrentMatch = nil
	f.sayOnSpectatorChat("viewer", "two")
	f.heardNothing("kart")
	f.heardOnce("mira", "two")

	// Joining mid-match starts it.
	waiting.CurrentMatch = match
	f.sayOnSpectatorChat("viewer", "three")
	f.heardOnce("waiting", "three")
}

func TestLocalPlayersGetOneCopyThroughTheirOwner(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.sharesSpectatorChat("mira")
	f.addLocal("mira", "sam")
	f.sharesSpectatorChat("kart")
	f.sharesSpectatorChat("viewer")
	f.drain("mira")
	match := f.startMatch(3, "mira", "kart")
	f.broadcasting(match)
	f.watch("viewer", match)

	f.sayOnSpectatorChat("viewer", "@sam nice")
	f.heardOnce("mira", "@sam nice")
}

func TestSpectatorChatEndsWithTheBroadcast(t *testing.T) {
	f, match := spectatorChatMatch(t)
	f.h.broadcasts.endByMatch(match.ID)
	f.sayOnSpectatorChat("mira", "anyone there?")
	f.sayOnSpectatorChat("viewer", "still here")
	for _, name := range []string{"viewer", "mira", "kart"} {
		f.heardNothing(name)
	}
}

func TestNoBroadcastNoSpectatorChat(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.sharesSpectatorChat("mira")
	f.sharesSpectatorChat("kart")
	f.startMatch(2, "mira", "kart")

	f.sayOnSpectatorChat("mira", "hello?")

	f.heardNothing("mira")
	f.heardNothing("kart")
}

func TestPlayersAnswersObeyMuteAndFilter(t *testing.T) {
	f, _ := spectatorChatMatch(t)
	f.h.mod = moderation.NewManager(moderation.NewFilter([]string{"badword"}), &moderation.AdminStore{}, "")
	raw := func(msg string) protocol.Envelope {
		data, _ := json.Marshal(protocol.ChatSendRequest{Channel: channelSpectate, Message: msg})
		return protocol.Envelope{Type: protocol.TypeChatSend, Data: data}
	}
	mira := f.client("mira")
	mira.ip = "198.51.100.1"

	f.h.dispatch(mira, raw("a badword here"))
	f.heardNothing("viewer")

	f.h.mod.MuteNamed("198.51.100.1", "mira", "mod", "", 0)
	f.h.dispatch(mira, raw("hello"))
	f.heardNothing("viewer")
}

func (f *lateJoinFixture) sayOnSpectatorChatIn(name string, matchID uint64, message string) {
	f.t.Helper()
	f.send(name, protocol.TypeChatSend, protocol.ChatSendRequest{Channel: channelSpectate, Message: message,
		MatchID: matchID})
}

// heardOnlyBy checks everyone: the named heard message once, stamped with
// matchID and fromPlayer, and nobody else heard anything.
func (f *lateJoinFixture) heardOnlyBy(message string, matchID uint64, fromPlayer bool, names ...string) {
	f.t.Helper()
	want := map[string]bool{}
	for _, name := range names {
		want[name] = true
	}
	for name := range f.users {
		if !want[name] {
			f.heardNothing(name)
			continue
		}
		if got := f.heardOnce(name, message); got.MatchID != matchID || got.FromPlayer != fromPlayer {
			f.t.Fatalf("%s heard %+v, want match %d fromPlayer %v", name, got, matchID, fromPlayer)
		}
	}
}

// twoLiveReplays broadcasts two matches, mira and kart's (a) and sam and lin's
// (b), with "both" watching both and onlyA and onlyB one each.
func twoLiveReplays(t *testing.T) (f *lateJoinFixture, a, b *state.Match) {
	f = newLateJoinFixture(t, 4)
	for _, name := range []string{"mira", "kart", "sam", "lin", "both", "onlyA", "onlyB"} {
		f.sharesSpectatorChat(name)
	}
	a = f.startMatch(2, "mira", "kart")
	b = f.startMatch(2, "sam", "lin")
	f.broadcasting(a)
	f.broadcasting(b)
	f.watch("both", a)
	f.watch("both", b)
	f.watch("onlyA", a)
	f.watch("onlyB", b)
	for name := range f.users {
		f.drain(name)
	}
	return f, a, b
}

func TestSpectatorChatGoesToTheReplayItNames(t *testing.T) {
	f, a, b := twoLiveReplays(t)

	f.sayOnSpectatorChatIn("both", a.ID, "left screen")
	f.heardOnlyBy("left screen", a.ID, false, "both", "onlyA", "mira", "kart")

	f.sayOnSpectatorChatIn("both", b.ID, "right screen")
	f.heardOnlyBy("right screen", b.ID, false, "both", "onlyB", "sam", "lin")

	// Players answer on their own match's chat, which is stamped too.
	f.sayOnSpectatorChatIn("sam", b.ID, "ty")
	f.heardOnlyBy("ty", b.ID, true, "both", "onlyB", "sam", "lin")
}

func TestSpectatorChatForAReplayNotWatchedGoesNowhere(t *testing.T) {
	f, a, b := twoLiveReplays(t)

	// Never to the stream they do watch instead.
	f.sayOnSpectatorChatIn("onlyA", b.ID, "wrong stream")
	f.heardOnlyBy("wrong stream", 0, false)
	// A player can't post into another match's replay by naming it.
	f.sayOnSpectatorChatIn("mira", b.ID, "not my match")
	f.heardOnlyBy("not my match", 0, false)
	// Nor into a match that isn't being broadcast.
	f.sayOnSpectatorChatIn("both", b.ID+100, "nowhere")
	f.heardOnlyBy("nowhere", 0, false)

	// Closing one leaves its chat, and only its chat.
	f.h.broadcasts.spectateStop(f.users["both"].ID, a.ID)
	f.sayOnSpectatorChatIn("both", a.ID, "closed it")
	f.heardOnlyBy("closed it", 0, false)
	f.sayOnSpectatorChatIn("both", b.ID, "still open")
	f.heardOnlyBy("still open", b.ID, false, "both", "onlyB", "sam", "lin")
}

func TestSpectatorChatNamingNoReplayGoesToTheNewest(t *testing.T) {
	f, a, b := twoLiveReplays(t)

	// Older clients don't say. b was opened last, so it's the one they show.
	f.sayOnSpectatorChat("both", "no id")
	f.heardOnlyBy("no id", b.ID, false, "both", "onlyB", "sam", "lin")

	// Opening a again makes it the newest.
	f.watch("both", a)
	f.sayOnSpectatorChat("both", "again")
	f.heardOnlyBy("again", a.ID, false, "both", "onlyA", "mira", "kart")

	// A player still talks to their own match's viewers, whatever they watch.
	f.watch("mira", b)
	f.sayOnSpectatorChat("mira", "from the match")
	f.heardOnlyBy("from the match", a.ID, true, "both", "onlyA", "mira", "kart")

	// The only viewer of one replay is unaffected.
	f.sayOnSpectatorChat("onlyB", "one stream")
	f.heardOnlyBy("one stream", b.ID, false, "both", "onlyB", "mira", "sam", "lin")
}

func TestModLogFilesSpectatorChatUnderTheReplayItNames(t *testing.T) {
	f, a, b := twoLiveReplays(t)
	logs := captureLogs(t)
	log, _ := modlog.Open("")
	f.h.SetModLog(log)
	f.h.mod = moderation.NewManager(moderation.NewFilter([]string{"badword"}), &moderation.AdminStore{}, "")

	f.sayOnSpectatorChatIn("both", b.ID, "nice")
	f.sayOnSpectatorChatIn("both", a.ID, "a badword")
	f.sayOnSpectatorChatIn("both", b.ID, "a badword")

	chat := logs.lines("chat")
	on := func(m *state.Match) []string {
		return []string{"channel=spectate", fmt.Sprintf("room=%d ", m.RoomID), fmt.Sprintf("match=%d", m.ID)}
	}
	if !hasLine(chat, append(on(b), "text=nice")...) {
		t.Fatalf("delivered line isn't filed under its replay: %q", chat)
	}
	for _, m := range []*state.Match{a, b} {
		if !hasLine(chat, append(on(m), "blocked=filter")...) {
			t.Fatalf("blocked line for match %d isn't filed under it: %q", m.ID, chat)
		}
	}
}

// spectatorChatMatchWith is a broadcast match of mira (with sam, a local
// player, on her PC) and kart, watched by viewer and viewer2, on a lobby whose
// lobby.json holds cfg. reload rewrites it, as the file watcher would.
func spectatorChatMatchWith(t *testing.T, cfg string) (f *lateJoinFixture, match *state.Match, reload func(string)) {
	f = newLateJoinFixture(t, 4)
	reload = f.configured(cfg)
	f.sharesSpectatorChat("mira")
	f.addLocal("mira", "sam")
	f.sharesSpectatorChat("kart")
	f.sharesSpectatorChat("viewer")
	f.sharesSpectatorChat("viewer2")
	match = f.startMatch(3, "mira", "kart")
	f.broadcasting(match)
	f.watch("viewer", match)
	f.watch("viewer2", match)
	for name := range f.users {
		f.drain(name)
	}
	return f, match, reload
}

func TestSpectatorChatForPlayersOffKeepsThePlayersOut(t *testing.T) {
	f, match, _ := spectatorChatMatchWith(t, `{"spectatorChatForPlayers": false}`)
	if len(match.Players) != 3 {
		t.Fatalf("sam isn't playing: %d players", len(match.Players))
	}

	// The viewers still chat among themselves; mira's PC (sam's too) and
	// kart's hear none of it, though their clients could show it.
	f.sayOnSpectatorChat("viewer", "that edgeguard!!")
	f.heardOnlyBy("that edgeguard!!", match.ID, false, "viewer", "viewer2")
	f.sayOnSpectatorChatIn("viewer2", match.ID, "named")
	f.heardOnlyBy("named", match.ID, false, "viewer", "viewer2")

	// A player's line goes nowhere, as from a client that can't show the chat:
	// not to the viewers, and no echo.
	f.sayOnSpectatorChat("mira", "ty")
	f.heardOnlyBy("ty", 0, false)
	f.sayOnSpectatorChatIn("kart", match.ID, "gg")
	f.heardOnlyBy("gg", 0, false)
}

func TestSpectatorChatForPlayersOffLeavesOtherReplaysAlone(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.configured(`{"spectatorChatForPlayers": false}`)
	for _, name := range []string{"mira", "kart", "sam", "lin", "both", "onlyB"} {
		f.sharesSpectatorChat(name)
	}
	a := f.startMatch(2, "mira", "kart")
	b := f.startMatch(2, "sam", "lin")
	f.broadcasting(a)
	f.broadcasting(b)
	f.watch("both", a)
	f.watch("both", b)
	f.watch("onlyB", b)
	f.watch("mira", b) // plays a, watches b
	for name := range f.users {
		f.drain(name)
	}

	// Watching b, mira is one of its viewers, whatever she plays.
	f.sayOnSpectatorChatIn("onlyB", b.ID, "right screen")
	f.heardOnlyBy("right screen", b.ID, false, "both", "onlyB", "mira")
	f.sayOnSpectatorChatIn("mira", b.ID, "from a viewer")
	f.heardOnlyBy("from a viewer", b.ID, false, "both", "onlyB", "mira")
	// Her own match's viewers are still out of reach.
	f.sayOnSpectatorChatIn("mira", a.ID, "to my viewers")
	f.heardOnlyBy("to my viewers", 0, false)
	f.sayOnSpectatorChatIn("both", a.ID, "left screen")
	f.heardOnlyBy("left screen", a.ID, false, "both")
}

func TestSpectatorChatForPlayersFlipsMidMatch(t *testing.T) {
	f, match, reload := spectatorChatMatchWith(t, `{}`)
	f.sayOnSpectatorChat("viewer", "one")
	f.heardOnlyBy("one", match.ID, false, "viewer", "viewer2", "mira", "kart")

	reload(`{"spectatorChatForPlayers": false}`)
	f.sayOnSpectatorChat("viewer", "two")
	f.heardOnlyBy("two", match.ID, false, "viewer", "viewer2")
	f.sayOnSpectatorChat("kart", "three")
	f.heardOnlyBy("three", 0, false)

	reload(`{}`)
	f.sayOnSpectatorChat("kart", "four")
	f.heardOnlyBy("four", match.ID, true, "viewer", "viewer2", "mira", "kart")
}

func TestSpectatorChatForPlayersOffInTheModLog(t *testing.T) {
	f, match, _ := spectatorChatMatchWith(t, `{"spectatorChatForPlayers": false}`)
	logs := captureLogs(t)
	log, _ := modlog.Open("")
	f.h.SetModLog(log)

	f.sayOnSpectatorChat("viewer", "viewers only")
	f.sayOnSpectatorChat("kart", "nobody hears this")

	chat := logs.lines("chat")
	if !hasLine(chat, "channel=spectate", fmt.Sprintf("match=%d", match.ID), "text=\"viewers only\"") {
		t.Fatalf("a viewer's line isn't logged under its replay: %q", chat)
	}
	if hasLine(chat, "nobody hears this") {
		t.Fatalf("a player's line that went nowhere was logged: %q", chat)
	}
}

// Who's watching isn't chat: with players kept out of spectator chat, they
// still see how many watch their match and who, in BROADCAST_VIEWER_COUNT and
// the room list (HELLO_OK's viewerList: TestHelloOKSaysWhetherPlayersShareSpectatorChat).
func TestSpectatorChatForPlayersOffLeavesTheViewerListAlone(t *testing.T) {
	f, match, reload := spectatorChatMatchWith(t, `{}`)
	reload(`{"spectatorChatForPlayers": false}`)
	f.sharesSpectatorChat("viewer3")
	viewers := func(names ...string) []uint64 {
		var ids []uint64
		for _, name := range names {
			ids = append(ids, f.users[name].ID)
		}
		slices.Sort(ids)
		return ids
	}
	heard := func(want []uint64) {
		t.Helper()
		for _, name := range []string{"mira", "kart"} {
			count := payloadOf[protocol.BroadcastViewerCountPayload](t, f.drain(name), protocol.TypeBroadcastViewerCount)
			if count.MatchID != match.ID || count.ViewerCount != len(want) || !slices.Equal(count.ViewerIDs, want) {
				t.Fatalf("%s's viewer count is %+v, want %v", name, count, want)
			}
			f.h.sendRoomListTo(f.h.clients[f.users[name].ID])
			list := payloadOf[protocol.RoomListPayload](t, f.drain(name), protocol.TypeRoomList)
			i := slices.IndexFunc(list.Rooms, func(r protocol.RoomSummary) bool { return r.MatchID == match.ID })
			if i < 0 || list.Rooms[i].ViewerCount != len(want) || !slices.Equal(list.Rooms[i].ViewerIDs, want) {
				t.Fatalf("%s's room list is %+v, want %v watching match %d", name, list.Rooms, want, match.ID)
			}
		}
	}

	f.watch("viewer3", match)
	heard(viewers("viewer", "viewer2", "viewer3"))
	f.h.broadcasts.spectateStop(f.users["viewer"].ID, match.ID)
	heard(viewers("viewer2", "viewer3"))
}

func TestHelloOKSaysWhetherPlayersShareSpectatorChat(t *testing.T) {
	for _, tc := range []struct {
		cfg  string // "": no lobby.json store at all
		want bool
	}{
		{"", true},
		{`{}`, true},
		{`{"spectatorChatForPlayers": true}`, true},
		{`{"spectatorChatForPlayers": false}`, false},
	} {
		f := newLateJoinFixture(t, 4)
		if tc.cfg != "" {
			f.configured(tc.cfg)
		}
		c := &Client{hub: f.h, send: make(chan []byte, 64), ip: "192.168.1.20"}
		hello(t, f.h, c, "mira")
		env, ok := findEnvelope(drainClient(t, c), protocol.TypeHelloOK)
		if !ok {
			t.Fatalf("%s: no HELLO_OK", tc.cfg)
		}
		// Off, it's left out, exactly as a lobby from before spectator chat.
		// The viewer list is offered either way.
		has := strings.Contains(string(env.Data), `"spectatorChat":true`)
		if has != tc.want || (!tc.want && strings.Contains(string(env.Data), "spectatorChat")) ||
			!strings.Contains(string(env.Data), `"viewerList":true`) {
			t.Fatalf("%s: HELLO_OK is %s", tc.cfg, env.Data)
		}
	}
}

func TestSpectatorChatForPlayersReachesEveryoneOnReload(t *testing.T) {
	f := newModFixture(t)
	ace, hi := f.join("Ace", "203.0.113.5")
	if !hi.SpectatorChat {
		t.Fatal("HELLO_OK doesn't say players share spectator chat")
	}
	bee, _ := f.join("Bee", "203.0.113.6")

	f.setConfig(`{"spectatorChatForPlayers": false}`)
	for name, c := range map[string]*wsConn{"Ace": ace, "Bee": bee} {
		envs := c.collect()
		env, ok := findEnvelope(envs, protocol.TypeSpectatorChatForPlayers)
		if !ok || string(env.Data) != `{"on":false}` || hasType(envs, protocol.TypeJoinLimitsAllowed) {
			t.Fatalf("%s got %v (SPECTATOR_CHAT_FOR_PLAYERS %s)", name, types(envs), env.Data)
		}
	}
	if _, cee := f.join("Cee", "203.0.113.7"); cee.SpectatorChat {
		t.Fatal("HELLO_OK says players share spectator chat while it's off")
	}

	// A reload that changes something else tells nobody.
	f.setConfig(`{"spectatorChatForPlayers": false, "roomJoinLimit": 20}`)
	if envs := ace.collect(); hasType(envs, protocol.TypeSpectatorChatForPlayers) {
		t.Fatalf("an unrelated reload sent %v", types(envs))
	}

	// Back on, together with a join limit going off: one message for each.
	f.setConfig(`{"allowRoomWiredOnly": false}`)
	envs := ace.collect()
	if env, ok := findEnvelope(envs, protocol.TypeSpectatorChatForPlayers); !ok || string(env.Data) != `{"on":true}` {
		t.Fatalf("back on: got %v", types(envs))
	}
	if env, ok := findEnvelope(envs, protocol.TypeJoinLimitsAllowed); !ok || string(env.Data) != `{"wiredOnly":false,"maxPing":true}` {
		t.Fatalf("join limits: got %v", types(envs))
	}
}

func TestTurningSpectatorChatOnLeavesOutViewersWhoLoggedInWhileOff(t *testing.T) {
	f, match, reload := spectatorChatMatchWith(t, `{"spectatorChatForPlayers": false}`)
	f.loggedInWithoutLive("oldviewer") // told the players can't read this
	f.watch("oldviewer", match)
	f.sayOnSpectatorChat("viewer", "off")
	f.heardOnlyBy("off", match.ID, false, "viewer", "viewer2", "oldviewer")

	reload(`{}`)
	// It's still told; its client ignores the message.
	if env, ok := findEnvelope(f.drain("oldviewer"), protocol.TypeSpectatorChatForPlayers); !ok || string(env.Data) != `{"on":true}` {
		t.Fatalf("oldviewer wasn't sent SPECTATOR_CHAT_FOR_PLAYERS: %s", env.Data)
	}

	// Its lines still reach the other viewers, and only them.
	f.sayOnSpectatorChat("oldviewer", "kart keeps rolling in")
	f.heardOnlyBy("kart keeps rolling in", match.ID, false, "viewer", "viewer2", "oldviewer")
	f.sayOnSpectatorChatIn("oldviewer", match.ID, "named")
	f.heardOnlyBy("named", match.ID, false, "viewer", "viewer2", "oldviewer")

	// The viewers on current clients follow the switch, and so do the players.
	f.sayOnSpectatorChat("viewer", "on")
	f.heardOnlyBy("on", match.ID, false, "viewer", "viewer2", "oldviewer", "mira", "kart")
	f.sayOnSpectatorChat("kart", "ty")
	f.heardOnlyBy("ty", match.ID, true, "viewer", "viewer2", "oldviewer", "mira", "kart")
}

func TestTurningSpectatorChatOnLeavesOutPlayersWhoLoggedInWhileOff(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(`{"spectatorChatForPlayers": false}`)
	f.sharesSpectatorChat("mira")
	f.addLocal("mira", "sam")
	f.loggedInWithoutLive("oldplayer")
	f.addLocal("oldplayer", "lin")
	f.sharesSpectatorChat("viewer")
	match := f.startMatch(4, "mira", "oldplayer")
	if len(match.Players) != 4 {
		t.Fatalf("the local players aren't playing: %d players", len(match.Players))
	}
	f.broadcasting(match)
	f.watch("viewer", match)
	reload(`{}`)
	for name := range f.users {
		f.drain(name)
	}

	// mira's PC follows the switch; oldplayer's still says it's off.
	f.sayOnSpectatorChat("viewer", "hello")
	f.heardOnlyBy("hello", match.ID, false, "viewer", "mira")
	f.sayOnSpectatorChat("mira", "hi")
	f.heardOnlyBy("hi", match.ID, true, "viewer", "mira")
	f.sayOnSpectatorChat("oldplayer", "from a PC that was told it's off")
	f.heardOnlyBy("from a PC that was told it's off", 0, false)
	f.sayOnSpectatorChatIn("oldplayer", match.ID, "named")
	f.heardOnlyBy("named", 0, false)

	// Local players go by their owner's connection.
	for name, want := range map[string]bool{"mira": true, "sam": true, "oldplayer": false, "lin": false} {
		if got := f.h.sharesSpectatorChat(f.users[name]); got != want {
			t.Fatalf("%s shares spectator chat: %v, want %v", name, got, want)
		}
	}
}

func TestSpectatorChatComesBackForOldClientsThatLoggedInWhileOn(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(`{}`)
	f.sharesSpectatorChat("mira")
	f.loggedInWithoutLive("kart")
	f.loggedInWithoutLive("oldviewer")
	f.sharesSpectatorChat("viewer")
	match := f.startMatch(2, "mira", "kart")
	f.broadcasting(match)
	f.watch("viewer", match)
	f.watch("oldviewer", match)
	everyone := []string{"viewer", "oldviewer", "mira", "kart"}

	f.sayOnSpectatorChat("oldviewer", "one")
	f.heardOnlyBy("one", match.ID, false, everyone...)

	// Off is off for every connection, whatever it was told.
	reload(`{"spectatorChatForPlayers": false}`)
	f.sayOnSpectatorChat("oldviewer", "two")
	f.heardOnlyBy("two", match.ID, false, "viewer", "oldviewer")
	f.sayOnSpectatorChat("kart", "three")
	f.heardOnlyBy("three", 0, false)

	// Back on, they share again: their clients never stopped saying the
	// players read along.
	reload(`{}`)
	f.sayOnSpectatorChat("oldviewer", "four")
	f.heardOnlyBy("four", match.ID, false, everyone...)
	f.sayOnSpectatorChat("kart", "five")
	f.heardOnlyBy("five", match.ID, true, everyone...)
}

func TestHelloSpectatorChatLiveFollowsTheSwitch(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(`{"spectatorChatForPlayers": false}`)
	ip := 20
	login := func(name string, fields map[string]any) *state.User {
		t.Helper()
		fields["username"], fields["clientVersion"] = name, "vdev-test"
		raw, _ := json.Marshal(fields)
		ip++
		c := &Client{hub: f.h, send: make(chan []byte, 64), ip: fmt.Sprintf("192.168.1.%d", ip)}
		if err := f.h.handleHello(c, protocol.Envelope{Type: protocol.TypeHello, Data: raw}); err != nil {
			t.Fatalf("HELLO %s: %v", name, err)
		}
		return c.user
	}
	live := func() map[string]any { return map[string]any{"spectatorChat": true, "spectatorChatLive": true} }
	old := func() map[string]any { return map[string]any{"spectatorChat": true} }
	users := map[string]*state.User{
		"liveWhileOff": login("liveWhileOff", live()),
		"oldWhileOff":  login("oldWhileOff", old()),
		"liveOnly":     login("liveOnly", map[string]any{"spectatorChatLive": true}),
	}
	reload(`{}`)
	users["liveWhileOn"] = login("liveWhileOn", live())
	users["oldWhileOn"] = login("oldWhileOn", old())

	check := func(when string, want map[string]bool) {
		t.Helper()
		for name, u := range users {
			if got := f.h.sharesSpectatorChat(u); got != want[name] {
				t.Fatalf("%s: %s shares spectator chat: %v, want %v", when, name, got, want[name])
			}
		}
	}
	on := map[string]bool{"liveWhileOff": true, "liveWhileOn": true, "oldWhileOn": true}
	check("on", on)
	reload(`{"spectatorChatForPlayers": false}`)
	check("off", nil)
	reload(`{}`)
	check("on again", on)
}

func TestLocalPlayersAddedLaterShareTheFlag(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.sharesSpectatorChat("mira")
	if sam := f.addLocal("mira", "sam"); !sam.SpectatorChat {
		t.Fatal("a local player of a client that shares spectator chat should too")
	}
}
