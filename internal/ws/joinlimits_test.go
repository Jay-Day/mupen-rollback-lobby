package ws

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/config"
	"github.com/jay-day/rmgk-lobby/internal/moderation"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

func (f *lateJoinFixture) joinWithPing(name string, room *state.Room, pingMs int) []protocol.Envelope {
	f.t.Helper()
	f.drain(name)
	f.send(name, protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID, PingMs: pingMs})
	return f.drain(name)
}

// configured gives f a hub that reads lobby.json from a file holding cfg;
// call it before anyone joins. The function it returns rewrites the file and
// reloads it, as the server's file watcher does.
func (f *lateJoinFixture) configured(cfg string) func(string) {
	f.t.Helper()
	path := filepath.Join(f.t.TempDir(), "lobby.json")
	write := func(data string) {
		f.t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	write(cfg)
	settings, err := config.Open(path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.h = NewHub(state.New(), "", protocol.ICEConfiguration{}, nil, settings)
	return func(data string) {
		f.t.Helper()
		write(data)
		settings.Reload()
	}
}

// joinLimitsShown checks the limits room shows in name's last room state and
// in the room list.
func (f *lateJoinFixture) joinLimitsShown(name string, room *state.Room, maxPing int, wiredOnly bool) {
	f.t.Helper()
	st := roomStateOf(f.t, f.drain(name))
	if st.JoinLimits == nil || st.JoinLimits.MaxPing != maxPing || st.JoinLimits.WiredOnly != wiredOnly {
		f.t.Fatalf("%s's room state limits = %+v, want (%d, %v)", name, st.JoinLimits, maxPing, wiredOnly)
	}
	for _, r := range f.h.buildRoomListPayload().Rooms {
		if r.ID == room.ID && (r.MaxPing != maxPing || r.WiredOnly != wiredOnly) {
			f.t.Fatalf("room list limits = (%d, %v), want (%d, %v)", r.MaxPing, r.WiredOnly, maxPing, wiredOnly)
		}
	}
}

// hello logs c in through HELLO, as a current client.
func hello(t *testing.T, h *Hub, c *Client, name string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"username": name, "clientVersion": "vdev-test", "iceSupported": true})
	if err := h.handleHello(c, protocol.Envelope{Type: protocol.TypeHello, Data: raw}); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
}

func TestJoinLimitsTheLobbyDoesntAllowAreNeitherSetNorApplied(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cfg       string
		maxPing   int
		wiredOnly bool
	}{
		{"wired only off", `{"allowRoomWiredOnly": false}`, 100, false},
		{"max ping off", `{"allowRoomMaxPing": false}`, 0, true},
		{"both off", `{"allowRoomWiredOnly": false, "allowRoomMaxPing": false}`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLateJoinFixture(t, 4)
			f.configured(tc.cfg)
			f.capableUser("host")
			f.capableUser("laptop").Connection = "wifi"
			f.capableUser("far").Connection = "lan"

			// A client that doesn't know about the switches asks for both.
			f.send("host", protocol.TypeRoomCreate, protocol.RoomCreateRequest{
				Name: "room", Rom: testRom, MaxPlayers: 4, Prediction: 7, MaxPing: 100, WiredOnly: true,
			})
			room := f.users["host"].CurrentRoom
			if room == nil {
				t.Fatalf("room wasn't created: %+v", f.drain("host"))
			}
			if maxPing, wiredOnly := room.JoinLimits(); maxPing != tc.maxPing || wiredOnly != tc.wiredOnly {
				t.Fatalf("room keeps (%d, %v), want (%d, %v)", maxPing, wiredOnly, tc.maxPing, tc.wiredOnly)
			}
			f.joinLimitsShown("host", room, tc.maxPing, tc.wiredOnly)

			envs := f.joinWithPing("laptop", room, 20)
			if tc.wiredOnly {
				if got := reasonOf(t, envs, protocol.TypeRoomJoinFail); got != protocol.ReasonWiredOnly {
					t.Fatalf("laptop: reason %q", got)
				}
			} else if _, ok := findEnvelope(envs, protocol.TypeRoomJoinOK); !ok {
				t.Fatalf("a player on Wi-Fi was turned away: %+v", envs)
			}
			envs = f.joinWithPing("far", room, 500)
			if tc.maxPing > 0 {
				if got := reasonOf(t, envs, protocol.TypeRoomJoinFail); got != protocol.ReasonPingTooHigh {
					t.Fatalf("far: reason %q", got)
				}
			} else if _, ok := findEnvelope(envs, protocol.TypeRoomJoinOK); !ok {
				t.Fatalf("a player with a high ping was turned away: %+v", envs)
			}
		})
	}
}

func TestJoinLimitsUpdateLeavesOutWhatTheLobbyDoesntAllow(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.configured(`{"allowRoomWiredOnly": false}`)
	f.capableUser("host")
	f.capableUser("laptop").Connection = "wifi"
	room := f.createRoom("host", 4)

	f.send("host", protocol.TypeRoomUpdateJoinLimits, protocol.RoomUpdateJoinLimitsRequest{MaxPing: 50, WiredOnly: true})
	if maxPing, wiredOnly := room.JoinLimits(); maxPing != 50 || wiredOnly {
		t.Fatalf("limits = (%d, %v), want (50, false)", maxPing, wiredOnly)
	}
	f.joinLimitsShown("host", room, 50, false)
	if _, ok := findEnvelope(f.joinWithPing("laptop", room, 20), protocol.TypeRoomJoinOK); !ok {
		t.Fatal("a player on Wi-Fi was turned away")
	}
}

func TestJoinLimitsUpdateThatChangesNothingAnswersTheHost(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.configured(`{"allowRoomWiredOnly": false}`)
	f.capableUser("host")
	f.capableUser("guest")
	room := f.createRoom("host", 4)
	f.joinWithPing("guest", room, 20)
	f.drain("host")

	// Only the limit that's switched off: nothing changes, and the host's
	// control goes back.
	f.send("host", protocol.TypeRoomUpdateJoinLimits, protocol.RoomUpdateJoinLimitsRequest{WiredOnly: true})
	f.joinLimitsShown("host", room, 0, false)
	if envs := f.drain("guest"); len(envs) != 0 {
		t.Fatalf("guest was sent %v", types(envs))
	}

	// The limits it has already, all allowed, still aren't answered.
	f.send("host", protocol.TypeRoomUpdateJoinLimits, protocol.RoomUpdateJoinLimitsRequest{})
	if envs := f.drain("host"); len(envs) != 0 {
		t.Fatalf("an unchanged update was answered with %v", types(envs))
	}
}

func TestRefusedRenameHidesLimitsTheLobbyDoesntAllow(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(`{}`)
	f.capableUser("host")
	f.send("host", protocol.TypeRoomCreate, protocol.RoomCreateRequest{
		Name: "room", Rom: testRom, MaxPlayers: 4, Prediction: 7, MaxPing: 100, WiredOnly: true,
	})
	room := f.users["host"].CurrentRoom
	reload(`{"allowRoomWiredOnly": false}`)
	f.drain("host")

	f.send("host", protocol.TypeRoomUpdateName, protocol.RoomUpdateNameRequest{Name: " "})
	f.joinLimitsShown("host", room, 100, false)

	f.h.refuseRoomRename(f.client("host"), room, time.Second)
	f.joinLimitsShown("host", room, 100, false)

	f.h.mod = moderation.NewManager(moderation.NewFilter(nil), &moderation.AdminStore{}, "")
	f.h.mod.MuteNamed(f.client("host").ip, "host", "mod", "", 0)
	f.send("host", protocol.TypeRoomUpdateName, protocol.RoomUpdateNameRequest{Name: "Read this"})
	f.joinLimitsShown("host", room, 100, false)
}

func TestJoinLimitsComeAndGoWithTheLobbysSettings(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(`{}`)
	f.capableUser("host")
	f.capableUser("guest").Connection = "lan"
	f.capableUser("laptop").Connection = "wifi"
	f.capableUser("phone").Connection = "cellular"
	f.capableUser("other")
	f.send("host", protocol.TypeRoomCreate, protocol.RoomCreateRequest{
		Name: "room", Rom: testRom, MaxPlayers: 4, Prediction: 7, MaxPing: 100, WiredOnly: true,
	})
	room := f.users["host"].CurrentRoom
	if _, ok := findEnvelope(f.joinWithPing("guest", room, 20), protocol.TypeRoomJoinOK); !ok {
		t.Fatal("guest wasn't let in")
	}
	f.createRoom("other", 2) // no limits: nothing about it changes
	for _, name := range []string{"host", "guest", "other"} {
		f.drain(name)
	}

	// Turned off, the room's players see the limit go, and it lets anyone in.
	reload(`{"allowRoomWiredOnly": false}`)
	f.joinLimitsShown("host", room, 100, false)
	f.joinLimitsShown("guest", room, 100, false)
	if envs := f.drain("other"); len(envs) != 0 {
		t.Fatalf("a room without limits was sent again: %+v", envs)
	}
	if maxPing, wiredOnly := room.JoinLimits(); maxPing != 100 || !wiredOnly {
		t.Fatalf("the room forgot its limits: (%d, %v)", maxPing, wiredOnly)
	}
	if _, ok := findEnvelope(f.joinWithPing("laptop", room, 20), protocol.TypeRoomJoinOK); !ok {
		t.Fatal("a player on Wi-Fi was turned away")
	}
	f.drain("host")

	// A reload that changes something else sends nothing.
	reload(`{"allowRoomWiredOnly": false, "roomJoinLimit": 20}`)
	if envs := f.drain("host"); len(envs) != 0 {
		t.Fatalf("an unrelated reload sent %+v", envs)
	}

	// Back on, it's shown and applied again; whoever got in meanwhile stays.
	reload(`{}`)
	f.joinLimitsShown("host", room, 100, true)
	if got := reasonOf(t, f.joinWithPing("phone", room, 20), protocol.TypeRoomJoinFail); got != protocol.ReasonWiredOnly {
		t.Fatalf("phone: reason %q", got)
	}
	if f.users["laptop"].CurrentRoom != room {
		t.Fatal("the player on Wi-Fi lost their seat")
	}

	// The max ping goes on its own.
	reload(`{"allowRoomMaxPing": false}`)
	f.joinLimitsShown("host", room, 0, true)
}

func TestPingCheckFollowsTheLobbysJoinLimits(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(`{}`)
	host := f.pingCheckUser("host")
	f.pingCheckUser("laptop").Connection = "wifi"
	f.send("host", protocol.TypeRoomCreate, protocol.RoomCreateRequest{
		Name: "room", Rom: testRom, MaxPlayers: 4, Prediction: 7, WiredOnly: true,
	})
	room := host.CurrentRoom
	f.pingCheckRefused("laptop", room, "", protocol.ReasonWiredOnly)
	reload(`{"allowRoomWiredOnly": false}`)
	if reply := f.requestPingCheck("laptop", room, ""); !reply.OK || reply.PeerUserID != host.ID {
		t.Fatalf("with wired only off: %+v", reply)
	}
}

func TestHelloOKSaysWhichJoinLimitsAreAllowed(t *testing.T) {
	for _, tc := range []struct {
		cfg  string // "": no lobby.json store at all
		wire string
	}{
		{"", `"joinLimits":{"wiredOnly":true,"maxPing":true}`},
		{`{}`, `"joinLimits":{"wiredOnly":true,"maxPing":true}`},
		{`{"allowRoomWiredOnly": false}`, `"joinLimits":{"wiredOnly":false,"maxPing":true}`},
		{`{"allowRoomMaxPing": false}`, `"joinLimits":{"wiredOnly":true,"maxPing":false}`},
		{`{"allowRoomWiredOnly": false, "allowRoomMaxPing": false}`, `"joinLimits":{"wiredOnly":false,"maxPing":false}`},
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
		if !strings.Contains(string(env.Data), tc.wire) || !strings.Contains(string(env.Data), `"viewerList":true`) {
			t.Fatalf("%s: HELLO_OK is %s, want it to hold %s and the viewer list", tc.cfg, env.Data, tc.wire)
		}
	}
}

func TestLobbySwitchesReachAPlayerLoggingInDuringTheReload(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(`{}`)
	c := &Client{hub: f.h, send: make(chan []byte, 64), ip: "192.168.1.20"}
	// HELLO_OK is out, but the hub's loop hasn't listed the connection yet
	// when the reload tells everyone.
	hello(t, f.h, c, "mira")
	reload(`{"allowRoomMaxPing": false, "spectatorChatForPlayers": false}`)
	envs := drainClient(t, c)
	ok := payloadOf[protocol.HelloOKResponse](t, envs, protocol.TypeHelloOK)
	if ok.JoinLimits != (protocol.JoinLimitsAllowedPayload{WiredOnly: true, MaxPing: true}) || !ok.SpectatorChat {
		t.Fatalf("HELLO_OK joinLimits = %+v, spectatorChat %v", ok.JoinLimits, ok.SpectatorChat)
	}
	if hasType(envs, protocol.TypeJoinLimitsAllowed) || hasType(envs, protocol.TypeSpectatorChatForPlayers) {
		t.Fatalf("a connection the hub hadn't listed was told: %v", types(envs))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.h.Run(ctx) // lists it, and catches it up
	want := map[string]string{
		protocol.TypeJoinLimitsAllowed:       `{"wiredOnly":true,"maxPing":false}`,
		protocol.TypeSpectatorChatForPlayers: `{"on":false}`,
	}
	for len(want) > 0 {
		select {
		case raw := <-c.send:
			var env protocol.Envelope
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatal(err)
			}
			if data, ok := want[env.Type]; !ok || string(env.Data) != data {
				t.Fatalf("got %s %s", env.Type, env.Data)
			}
			delete(want, env.Type)
		case <-time.After(2 * time.Second):
			t.Fatalf("still waiting for %v after registration", want)
		}
	}
	// Told once.
	f.h.tellSwitches()
	if envs := drainClient(t, c); len(envs) != 0 {
		t.Fatalf("told again: %+v", envs)
	}
}

func TestJoinLimitsAllowedReachesEveryoneOnReload(t *testing.T) {
	f := newModFixture(t)
	f.setConfig(`{"roomListMinIntervalMs": 0}`)
	ace, hi := f.join("Ace", "203.0.113.5")
	if hi.JoinLimits != (protocol.JoinLimitsAllowedPayload{WiredOnly: true, MaxPing: true}) {
		t.Fatalf("HELLO_OK joinLimits = %+v", hi.JoinLimits)
	}
	bee, _ := f.join("Bee", "203.0.113.6")
	ace.send(protocol.TypeRoomCreate, protocol.RoomCreateRequest{Name: "Wired", Rom: testRom, MaxPlayers: 4,
		MaxPing: 120, WiredOnly: true})
	mustAwait(t, ace, protocol.TypeRoomCreated)
	ace.collect()
	bee.collect()

	f.setConfig(`{"roomListMinIntervalMs": 0, "allowRoomWiredOnly": false}`)
	for name, c := range map[string]*wsConn{"Ace": ace, "Bee": bee} {
		envs := c.collect()
		env, ok := findEnvelope(envs, protocol.TypeJoinLimitsAllowed)
		if !ok || string(env.Data) != `{"wiredOnly":false,"maxPing":true}` {
			t.Fatalf("%s got %v (JOIN_LIMITS_ALLOWED %s)", name, types(envs), env.Data)
		}
		list := payloadOf[protocol.RoomListPayload](t, envs, protocol.TypeRoomList)
		if len(list.Rooms) != 1 || list.Rooms[0].WiredOnly || list.Rooms[0].MaxPing != 120 {
			t.Fatalf("%s's room list = %+v", name, list.Rooms)
		}
		if name == "Ace" {
			st := payloadOf[protocol.RoomStatePayload](t, envs, protocol.TypeRoomState)
			if st.JoinLimits == nil || st.JoinLimits.WiredOnly || st.JoinLimits.MaxPing != 120 {
				t.Fatalf("Ace's room state limits = %+v", st.JoinLimits)
			}
		}
	}
	// Logging in now, HELLO_OK says so.
	if _, cee := f.join("Cee", "203.0.113.7"); cee.JoinLimits != (protocol.JoinLimitsAllowedPayload{WiredOnly: false, MaxPing: true}) {
		t.Fatalf("Cee's HELLO_OK joinLimits = %+v", cee.JoinLimits)
	}
	ace.collect()

	// A reload that changes something else tells nobody.
	f.setConfig(`{"roomListMinIntervalMs": 0, "allowRoomWiredOnly": false, "roomJoinLimit": 20}`)
	if envs := ace.collect(); hasType(envs, protocol.TypeJoinLimitsAllowed) || hasType(envs, protocol.TypeRoomState) {
		t.Fatalf("an unrelated reload sent %v", types(envs))
	}

	f.setConfig(`{"roomListMinIntervalMs": 0}`)
	envs := ace.collect()
	if env, ok := findEnvelope(envs, protocol.TypeJoinLimitsAllowed); !ok || string(env.Data) != `{"wiredOnly":true,"maxPing":true}` {
		t.Fatalf("back on: got %v", types(envs))
	}
	if st := payloadOf[protocol.RoomStatePayload](t, envs, protocol.TypeRoomState); st.JoinLimits == nil || !st.JoinLimits.WiredOnly {
		t.Fatalf("back on: room state limits = %+v", st.JoinLimits)
	}
}

func TestJoinLimitsTurnAwayWiFiAndHighPing(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.capableUser("host")
	f.capableUser("laptop").Connection = "wifi"
	f.capableUser("phone").Connection = "cellular"
	f.capableUser("far").Connection = "lan"
	f.capableUser("near").Connection = "lan"
	f.capableUser("unknown").Connection = "lan"

	f.send("host", protocol.TypeRoomCreate, protocol.RoomCreateRequest{
		Name: "room", Rom: protocol.RomInfo{Name: "rom", MD5: "abc"}, MaxPlayers: 4, Prediction: 7,
		MaxPing: 100, WiredOnly: true,
	})
	room := f.users["host"].CurrentRoom
	if room == nil {
		t.Fatal("room wasn't created")
	}
	created := roomStateOf(t, f.drain("host"))
	if created.JoinLimits == nil || created.JoinLimits.MaxPing != 100 || !created.JoinLimits.WiredOnly {
		t.Fatalf("room state limits = %+v", created.JoinLimits)
	}
	list := f.h.buildRoomListPayload()
	if len(list.Rooms) != 1 || list.Rooms[0].MaxPing != 100 || !list.Rooms[0].WiredOnly {
		t.Fatalf("room list = %+v", list.Rooms)
	}

	for _, name := range []string{"laptop", "phone"} {
		if got := reasonOf(t, f.joinWithPing(name, room, 20), protocol.TypeRoomJoinFail); got != protocol.ReasonWiredOnly {
			t.Fatalf("%s: reason %q, want %q", name, got, protocol.ReasonWiredOnly)
		}
	}
	if got := reasonOf(t, f.joinWithPing("far", room, 140), protocol.TypeRoomJoinFail); got != protocol.ReasonPingTooHigh {
		t.Fatalf("far: reason %q, want %q", got, protocol.ReasonPingTooHigh)
	}
	if _, ok := findEnvelope(f.joinWithPing("near", room, 100), protocol.TypeRoomJoinOK); !ok {
		t.Fatal("near (exactly at the limit) wasn't let in")
	}
	// A client that can't tell its ping (an older one) isn't held to it.
	if _, ok := findEnvelope(f.joinWithPing("unknown", room, 0), protocol.TypeRoomJoinOK); !ok {
		t.Fatal("a joiner with no ping report wasn't let in")
	}
}

func TestJoinLimitsCheckEveryPlayerOnThePC(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.capableUser("host")
	f.capableUser("mira").Connection = "lan"
	f.addLocal("mira", "sam").Connection = "wifi"
	f.send("host", protocol.TypeRoomCreate, protocol.RoomCreateRequest{
		Name: "room", Rom: protocol.RomInfo{Name: "rom", MD5: "abc"}, MaxPlayers: 4, WiredOnly: true,
	})
	room := f.users["host"].CurrentRoom
	if got := reasonOf(t, f.joinWithPing("mira", room, 20), protocol.TypeRoomJoinFail); got != protocol.ReasonWiredOnly {
		t.Fatalf("reason %q, want %q", got, protocol.ReasonWiredOnly)
	}
}

func TestJoinLimitsUpdateIsHostOnlyAndKeepsSeatedPlayers(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.capableUser("host")
	f.capableUser("guest").Connection = "wifi"
	f.capableUser("late").Connection = "wifi"
	room := f.createRoom("host", 4)
	if _, ok := findEnvelope(f.joinWithPing("guest", room, 300), protocol.TypeRoomJoinOK); !ok {
		t.Fatal("an unlimited room turned someone away")
	}

	f.send("guest", protocol.TypeRoomUpdateJoinLimits, protocol.RoomUpdateJoinLimitsRequest{MaxPing: 50, WiredOnly: true})
	if maxPing, wiredOnly := room.JoinLimits(); maxPing != 0 || wiredOnly {
		t.Fatalf("a guest changed the limits to (%d, %v)", maxPing, wiredOnly)
	}

	f.drain("guest")
	f.send("host", protocol.TypeRoomUpdateJoinLimits, protocol.RoomUpdateJoinLimitsRequest{MaxPing: 5000, WiredOnly: true})
	if maxPing, wiredOnly := room.JoinLimits(); maxPing != maxJoinPing || !wiredOnly {
		t.Fatalf("limits = (%d, %v), want (%d, true)", maxPing, wiredOnly, maxJoinPing)
	}
	// The guest on Wi-Fi keeps their seat and hears the new limits.
	if f.users["guest"].CurrentRoom != room {
		t.Fatal("the guest lost their seat")
	}
	if st := roomStateOf(t, f.drain("guest")); st.JoinLimits == nil || !st.JoinLimits.WiredOnly {
		t.Fatalf("guest's room state limits = %+v", st.JoinLimits)
	}
	if got := reasonOf(t, f.joinWithPing("late", room, 10), protocol.TypeRoomJoinFail); got != protocol.ReasonWiredOnly {
		t.Fatalf("late: reason %q", got)
	}
}
