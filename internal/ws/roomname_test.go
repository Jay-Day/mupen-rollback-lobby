package ws

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jay-day/rmgk-lobby/internal/moderation"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/ratelimit"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

func (f *lateJoinFixture) rename(name, to string) {
	f.t.Helper()
	f.send(name, protocol.TypeRoomUpdateName, protocol.RoomUpdateNameRequest{Name: to})
}

// renameFixture is a host and a guest in a room, and someone in the lobby
// outside it, all connected so lobby-wide messages reach them.
func renameFixture(t *testing.T) (*lateJoinFixture, *state.Room) {
	t.Helper()
	f := newLateJoinFixture(t, 4)
	f.capableUser("host")
	f.capableUser("guest")
	f.capableUser("outside")
	room := f.createRoom("host", 4)
	if !roomStateOf(t, f.joinWithPing("guest", room, 0)).Renamable {
		t.Fatal("a room the host made isn't marked renamable")
	}
	for _, name := range []string{"host", "guest", "outside"} {
		f.h.clients[f.users[name].ID] = f.client(name)
		f.drain(name)
	}
	f.sendNextRoomListAtOnce()
	return f, room
}

func TestHostRenamesTheRoomForEveryone(t *testing.T) {
	f, room := renameFixture(t)

	f.rename("host", "  Friday Doubles  ")
	if room.Name != "Friday Doubles" {
		t.Fatalf("name = %q, want it trimmed", room.Name)
	}
	for _, member := range []string{"host", "guest"} {
		envs := f.drain(member)
		if got := roomStateOf(t, envs).Name; got != "Friday Doubles" {
			t.Fatalf("%s's room state says %q", member, got)
		}
		if list := roomListFrom(t, envs); len(list.Rooms) != 1 || list.Rooms[0].Name != "Friday Doubles" {
			t.Fatalf("%s's room list = %+v", member, list.Rooms)
		}
	}
	// Outside the room: the room list, and the members' presence, which
	// names the room they're in. Not the room's own state.
	envs := f.drain("outside")
	if _, ok := findEnvelope(envs, protocol.TypeRoomState); ok {
		t.Fatal("someone outside the room got its state")
	}
	if list := roomListFrom(t, envs); len(list.Rooms) != 1 || list.Rooms[0].Name != "Friday Doubles" {
		t.Fatalf("room list = %+v", list.Rooms)
	}
	inRoom, deltas := map[string]string{}, 0
	for _, env := range envs {
		if env.Type != protocol.TypePresenceDelta {
			continue
		}
		deltas++
		for _, u := range payloadOf[protocol.PresenceDeltaPayload](t, []protocol.Envelope{env}, protocol.TypePresenceDelta).Updated {
			inRoom[u.Username] = u.CurrentRoomName
		}
	}
	if inRoom["host"] != "Friday Doubles" || inRoom["guest"] != "Friday Doubles" {
		t.Fatalf("presence names the members' room as %v", inRoom)
	}
	if deltas != 1 {
		t.Fatalf("%d presence messages for one rename, want 1 for the whole room", deltas)
	}

	// The same name again changes nothing, and nothing goes out.
	f.sendNextRoomListAtOnce()
	f.rename("host", "Friday Doubles")
	for _, name := range []string{"host", "guest", "outside"} {
		if envs := f.drain(name); len(envs) != 0 {
			t.Fatalf("an unchanged name reached %s: %v", name, types(envs))
		}
	}
}

func TestOnlyTheHostRenames(t *testing.T) {
	f, room := renameFixture(t)
	f.rename("guest", "Guest's room now")
	if room.Name != "room" {
		t.Fatalf("a guest renamed the room to %q", room.Name)
	}
	for _, name := range []string{"host", "guest", "outside"} {
		if envs := f.drain(name); len(envs) != 0 {
			t.Fatalf("a guest's rename reached %s: %v", name, types(envs))
		}
	}
	// Nor does anyone outside it.
	f.rename("outside", "Mine")
	if room.Name != "room" {
		t.Fatalf("someone outside renamed the room to %q", room.Name)
	}
}

func TestRoomNameIsCleanedAsAtCreate(t *testing.T) {
	f, room := renameFixture(t)

	// Nothing left of it: refused, and the host is sent the room as it is so
	// its field goes back. Nobody else hears of it.
	for _, blank := range []string{"", "   ", "‮⁦"} {
		f.rename("host", blank)
		if room.Name != "room" {
			t.Fatalf("%q renamed the room to %q", blank, room.Name)
		}
		envs := f.drain("host")
		if got := roomStateOf(t, envs).Name; got != "room" {
			t.Fatalf("after %q the host was sent %q", blank, got)
		}
		if _, ok := findEnvelope(envs, protocol.TypeModNotice); ok {
			t.Fatalf("a blank name got a notice: %v", types(envs))
		}
		if envs := f.drain("guest"); len(envs) != 0 {
			t.Fatalf("a refused name reached the guest: %v", types(envs))
		}
	}

	// Clipped to the create limit, in characters.
	f.rename("host", strings.Repeat("バ", roomNameMaxLen+12))
	if n := utf8.RuneCountInString(room.Name); n != roomNameMaxLen || room.Name != strings.Repeat("バ", roomNameMaxLen) {
		t.Fatalf("name kept %d characters: %q", n, room.Name)
	}
	// Bidi controls go, as at create.
	f.rename("host", "Friday‮ Doubles")
	if room.Name != "Friday Doubles" {
		t.Fatalf("name = %q", room.Name)
	}
}

func TestRoomNameGoesThroughTheFilter(t *testing.T) {
	f, room := renameFixture(t)
	f.h.mod = moderation.NewManager(moderation.NewFilter([]string{"badword"}), &moderation.AdminStore{}, "")

	f.rename("host", "badword room")
	if room.Name != "room" {
		t.Fatalf("a filtered name got in: %q", room.Name)
	}
	envs := f.drain("host")
	if got := roomStateOf(t, envs).Name; got != "room" {
		t.Fatalf("the host was sent %q after a filtered name", got)
	}
	notice := payloadOf[protocol.ModNoticePayload](t, envs, protocol.TypeModNotice)
	if notice.Severity != "warn" || !strings.Contains(notice.Text, "filter") {
		t.Fatalf("notice = %+v", notice)
	}
	for _, name := range []string{"guest", "outside"} {
		if envs := f.drain(name); len(envs) != 0 {
			t.Fatalf("a filtered name reached %s: %v", name, types(envs))
		}
	}
	f.rename("host", "Weekly bracket")
	if room.Name != "Weekly bracket" {
		t.Fatalf("a clean name was refused: %q", room.Name)
	}
}

func TestMutedHostCantRename(t *testing.T) {
	f, room := renameFixture(t)
	f.h.mod = moderation.NewManager(moderation.NewFilter(nil), &moderation.AdminStore{}, "")
	f.h.mod.MuteNamed(f.client("host").ip, "host", "mod", "", 0)

	f.rename("host", "Read this")
	if got := room.GetName(); got != "room" {
		t.Fatalf("a muted host renamed the room to %q", got)
	}
	envs := f.drain("host")
	if got := roomStateOf(t, envs).Name; got != "room" {
		t.Fatalf("the muted host was sent %q", got)
	}
	if n := payloadOf[protocol.ModNoticePayload](t, envs, protocol.TypeModNotice); !strings.Contains(n.Text, "muted") {
		t.Fatalf("notice = %+v", n)
	}
	for _, name := range []string{"guest", "outside"} {
		if envs := f.drain(name); len(envs) != 0 {
			t.Fatalf("a muted host's name reached %s: %v", name, types(envs))
		}
	}
}

// Other connections and the moderator website read the name while the host
// changes it. Only the race detector (go test -race) fails this one.
func TestRoomNameIsReadSafelyDuringARename(t *testing.T) {
	f, room := renameFixture(t)
	guest := f.users["guest"]
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			f.h.presenceUserFromState(guest)
			f.h.LiveSnapshot()
			roomStatePayload(room)
		}
	}()
	for i := 0; i < 200; i++ {
		f.rename("host", strings.Repeat("x", 1+i%roomNameMaxLen))
	}
	<-done
}

func TestRoomRenamesDuringAMatchButNotQuickMatch(t *testing.T) {
	f, room := renameFixture(t)

	// The name is no part of the match: like the join limits, it can change
	// while one runs.
	room.State = state.RoomStateInGame
	f.rename("host", "Finals")
	if room.Name != "Finals" {
		t.Fatalf("not renamed during a match: %q", room.Name)
	}
	if got := roomStateOf(t, f.drain("guest")).Name; got != "Finals" {
		t.Fatalf("guest's room state says %q", got)
	}

	room.State = state.RoomStateWaiting
	room.QuickMatch = true
	f.rename("host", "Quick")
	if room.Name != "Finals" {
		t.Fatalf("a quick match room was renamed: %q", room.Name)
	}
	if roomStatePayload(room).Renamable {
		t.Fatal("a quick match room is marked renamable")
	}
}

func TestRoomRenameRefusedRestoresTheName(t *testing.T) {
	f, _ := newLimitFixture(t, only(once(ratelimit.ActionLobbyUpdate)))
	host, _ := f.join("Host", playerIP)
	host.send(protocol.TypeRoomCreate, testRoom)
	room := decode[protocol.RoomCreatedResponse](t, mustAwait(t, host, protocol.TypeRoomCreated)).RoomID
	member, _ := f.join("Member", bystanderIP)
	member.send(protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room})
	mustAwait(t, member, protocol.TypeRoomJoinOK)
	member.collect()
	host.collect()

	host.send(protocol.TypeRoomUpdateName, protocol.RoomUpdateNameRequest{Name: "First"})
	if st := decode[protocol.RoomStatePayload](t, mustAwait(t, member, protocol.TypeRoomState)); st.Name != "First" {
		t.Fatalf("allowed rename reached the room as %q", st.Name)
	}
	host.collect()
	member.collect()

	// the name it already has costs nothing and isn't answered
	host.send(protocol.TypeRoomUpdateName, protocol.RoomUpdateNameRequest{Name: "First"})
	if envs := host.collect(); len(envs) != 0 {
		t.Fatalf("an unchanged name was answered with %v", types(envs))
	}

	host.send(protocol.TypeRoomUpdateName, protocol.RoomUpdateNameRequest{Name: "Second"})
	envs := host.collect()
	st, ok := findEnvelope(envs, protocol.TypeRoomState)
	if !ok || decode[protocol.RoomStatePayload](t, st).Name != "First" || !hasType(envs, protocol.TypeModNotice) {
		t.Fatalf("refused rename answered with %v, want the room as it stands and a notice", types(envs))
	}
	quiet(t, member, "refused rename")
	// another refusal right away gives the name back too, without the notice
	host.send(protocol.TypeRoomUpdateName, protocol.RoomUpdateNameRequest{Name: "Third"})
	envs = host.collect()
	st, ok = findEnvelope(envs, protocol.TypeRoomState)
	if !ok || decode[protocol.RoomStatePayload](t, st).Name != "First" || hasType(envs, protocol.TypeModNotice) {
		t.Fatalf("second refusal answered with %v, want just the room as it stands", types(envs))
	}
	quiet(t, member, "second refused rename")
}
