package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/moderation"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
)

// rulesetsWeek is a lobby.json for a tournament week: its ruleset, offered
// from Dec 28 until Jan 4, an edit of a pack's preset, and a pack's preset
// taken out.
const rulesetsWeek = `{
  "rulesets": [
    {"id": "maafia-monthly", "game": "smash-remix-2.0.1", "label": "Maafia Monthly",
     "description": "December bracket rules",
     "translations": {"ja": {"label": "マアフィア月例", "description": "12月のルール"}},
     "options": ["stage-list", "skip-to-css", "tournament-profile"],
     "stageLists": {"stage-list": "STG-4083-3FMJ-TVW"},
     "withPlayers": [{"minPlayers": 4, "options": ["teams-default"], "description": "starts on Team Battle",
       "translations": {"ja": {"description": "チーム戦で始まる"}}}],
     "from": "2026-12-28T00:00:00Z", "until": "2027-01-04T00:00:00Z"},
    {"id": "remix-tournament", "game": "smash-remix-2.0.1", "label": "Remix Tournament",
     "options": ["stage-list", "skip-to-css", "tournament-profile"], "stageLists": {"stage-list": "dream-land"}}
  ],
  "hiddenRulesets": [{"game": "smash-remix-2.0.1", "id": "vanilla-tournament"}]
}`

// The GAME_RULESETS entries rulesetsWeek makes, byte for byte: what the
// client is written against.
const (
	maafiaWire = `{"id":"maafia-monthly","game":"smash-remix-2.0.1","label":"Maafia Monthly",` +
		`"description":"December bracket rules",` +
		`"translations":{"ja":{"label":"マアフィア月例","description":"12月のルール"}},` +
		`"options":["stage-list","skip-to-css","tournament-profile"],` +
		`"stageLists":{"stage-list":"STG-4083-3FMJ-TVW"},` +
		`"withPlayers":[{"minPlayers":4,"options":["teams-default"],"description":"starts on Team Battle",` +
		`"translations":{"ja":{"description":"チーム戦で始まる"}}}]}`
	remixWire = `{"id":"remix-tournament","game":"smash-remix-2.0.1","label":"Remix Tournament",` +
		`"options":["stage-list","skip-to-css","tournament-profile"],"stageLists":{"stage-list":"dream-land"}}`
	weekHidden   = `[{"game":"smash-remix-2.0.1","id":"vanilla-tournament"}]`
	noRulesets   = `{"rulesets":[],"hidden":[]}`
	beforeTheCup = `{"rulesets":[` + remixWire + `],"hidden":` + weekHidden + `}`
	duringTheCup = `{"rulesets":[` + maafiaWire + `,` + remixWire + `],"hidden":` + weekHidden + `}`
)

func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// at sets the hub's clock; call it after configured, which makes a new hub.
func (f *lateJoinFixture) at(when string) {
	t := mustTime(when)
	f.h.now = func() time.Time { return t }
}

// loggedIn logs name in through HELLO and lists the connection, as the hub's
// loop does.
func (f *lateJoinFixture) loggedIn(name string) *Client {
	f.t.Helper()
	c := &Client{hub: f.h, send: make(chan []byte, 64), ip: "192.168.1.20"}
	hello(f.t, f.h, c, name)
	f.h.mu.Lock()
	f.h.clients[c.user.ID] = c
	f.h.mu.Unlock()
	return c
}

// rulesetsHeard returns the GAME_RULESETS payloads in envs, in order.
func rulesetsHeard(envs []protocol.Envelope) []string {
	var out []string
	for _, env := range envs {
		if env.Type == protocol.TypeGameRulesets {
			out = append(out, string(env.Data))
		}
	}
	return out
}

// heardRulesets fails unless c got exactly the GAME_RULESETS payloads want
// since it was last drained.
func heardRulesets(t *testing.T, name string, c *Client, want ...string) {
	t.Helper()
	got := rulesetsHeard(drainClient(t, c))
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s heard GAME_RULESETS\n%s\nwant\n%s", name, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestGameRulesetsFollowHelloOK(t *testing.T) {
	for _, tc := range []struct {
		cfg, when, want string
	}{
		{"", "2026-12-30T12:00:00Z", noRulesets}, // no lobby.json at all
		{`{}`, "2026-12-30T12:00:00Z", noRulesets},
		{rulesetsWeek, "2026-12-01T00:00:00Z", beforeTheCup},
		{rulesetsWeek, "2026-12-30T12:00:00Z", duringTheCup},
		{rulesetsWeek, "2027-01-04T00:00:00Z", beforeTheCup},
	} {
		f := newLateJoinFixture(t, 4)
		if tc.cfg != "" {
			f.configured(tc.cfg)
		}
		f.at(tc.when)
		c := &Client{hub: f.h, send: make(chan []byte, 64), ip: "192.168.1.20"}
		hello(t, f.h, c, "mira")
		envs := drainClient(t, c)
		// HELLO_OK says it's coming, and it comes next, even when empty.
		if len(envs) < 2 || envs[0].Type != protocol.TypeHelloOK || envs[1].Type != protocol.TypeGameRulesets {
			t.Fatalf("%s at %s: got %v", tc.cfg, tc.when, types(envs))
		}
		if !strings.Contains(string(envs[0].Data), `"gameRulesets":true`) {
			t.Fatalf("HELLO_OK is %s", envs[0].Data)
		}
		if got := rulesetsHeard(envs); len(got) != 1 || got[0] != tc.want {
			t.Fatalf("%s at %s: GAME_RULESETS %v\nwant %s", tc.cfg, tc.when, got, tc.want)
		}
	}
}

func TestGameRulesetsFollowReloads(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(rulesetsWeek)
	f.at("2026-12-30T12:00:00Z")
	mira, kart := f.loggedIn("mira"), f.loggedIn("kart")
	drainClient(t, mira)
	drainClient(t, kart)
	both := func(want ...string) {
		t.Helper()
		heardRulesets(t, "mira", mira, want...)
		heardRulesets(t, "kart", kart, want...)
	}

	// A reload that changes something else tells nobody.
	reload(strings.Replace(rulesetsWeek, `"rulesets"`, `"roomJoinLimit": 20, "rulesets"`, 1))
	both()

	// Editing one that's offered: everyone gets the new list, once.
	edited := strings.Replace(rulesetsWeek, "December bracket rules", "Bracket at 3pm ET", 1)
	reload(edited)
	both(strings.Replace(duringTheCup, "December bracket rules", "Bracket at 3pm ET", 1))
	f.h.tellSwitches()
	both()

	// Adding or editing one that isn't offered yet changes nothing they see.
	later := strings.Replace(edited, `"rulesets": [`, `"rulesets": [
    {"id": "february-cup", "game": "smash-remix-2.0.1", "label": "February Cup", "options": ["stage-list"],
     "stageLists": {"stage-list": "dream-land"}, "from": "2027-02-01T00:00:00Z"},`, 1)
	reload(later)
	reload(strings.Replace(later, "February Cup", "Feb Cup", 1))
	both()

	// Taking them all out brings the packs' presets back.
	reload(`{}`)
	both(noRulesets)
}

func TestGameRulesetsFollowTheClock(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.configured(rulesetsWeek)
	f.at("2026-12-27T23:00:00Z")
	mira := f.loggedIn("mira")
	heardRulesets(t, "mira", mira, beforeTheCup)
	offered := rulesetsWire(f.h.cfg(), f.h.now())

	// The timer waits for Dec 28, an hour at most at a time.
	if wait, ok := rulesetsWait(f.h.cfg(), f.h.now()); !ok || wait != rulesetsMaxWait {
		t.Fatalf("wait %v %v, want %v", wait, ok, rulesetsMaxWait)
	}
	if wait, ok := rulesetsWait(f.h.cfg(), mustTime("2026-12-27T23:59:59Z")); !ok || wait != time.Second+rulesetsSlack {
		t.Fatalf("wait %v %v, want 1s and the slack", wait, ok)
	}
	// Fired a little early, it changes nothing.
	f.at("2026-12-27T23:59:59Z")
	f.h.rulesetsDue(offered)
	heardRulesets(t, "mira", mira)

	f.at("2026-12-28T00:00:00Z")
	f.h.rulesetsDue(offered)
	heardRulesets(t, "mira", mira, duringTheCup)
	offered = rulesetsWire(f.h.cfg(), f.h.now())
	f.h.rulesetsDue(offered)
	heardRulesets(t, "mira", mira)

	f.at("2027-01-04T00:00:00Z")
	f.h.rulesetsDue(offered)
	heardRulesets(t, "mira", mira, beforeTheCup)
	if wait, ok := rulesetsWait(f.h.cfg(), f.h.now()); ok {
		t.Fatalf("a timer for %v after the last until", wait)
	}
}

// The hub's own timer, on the real clock: a reload adds a ruleset offered for
// a moment, a little later, and the loop tells the player when it comes and
// when it goes.
func TestRulesetsTimerFiresAtFromAndUntil(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(`{}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.h.Run(ctx)
	c := &Client{hub: f.h, send: make(chan []byte, 64), ip: "192.168.1.20"}
	hello(t, f.h, c, "mira")
	next := func() (string, time.Time) {
		t.Helper()
		for {
			select {
			case raw := <-c.send:
				var env protocol.Envelope
				if err := json.Unmarshal(raw, &env); err != nil {
					t.Fatal(err)
				}
				if env.Type == protocol.TypeGameRulesets {
					return string(env.Data), time.Now()
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no GAME_RULESETS")
			}
		}
	}
	if got, _ := next(); got != noRulesets {
		t.Fatalf("at login: %s", got)
	}
	f.waitRegistered(c)

	from := time.Now().Add(300 * time.Millisecond)
	until := from.Add(300 * time.Millisecond)
	reload(fmt.Sprintf(`{"rulesets": [{"id": "flash", "game": "g", "label": "Flash", "options": ["x"],
		"from": %q, "until": %q}]}`, from.Format(time.RFC3339Nano), until.Format(time.RFC3339Nano)))
	const flash = `{"rulesets":[{"id":"flash","game":"g","label":"Flash","options":["x"]}],"hidden":[]}`
	got, when := next()
	if got != flash || when.Before(from) {
		t.Fatalf("at %v (from %v): %s", when, from, got)
	}
	got, when = next()
	if got != noRulesets || when.Before(until) {
		t.Fatalf("at %v (until %v): %s", when, until, got)
	}
}

// A reload of something else that lands between a from and its timer firing
// sets the timer past it. The loop still tells everyone.
func TestRulesetStartSurvivesAReloadBeforeItsTimer(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(rulesetsWeek)
	var clock atomic.Int64
	clock.Store(mustTime("2026-12-27T23:00:00Z").UnixNano()) // an hour before
	f.h.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.h.Run(ctx)
	c := &Client{hub: f.h, send: make(chan []byte, 64), ip: "192.168.1.20"}
	hello(t, f.h, c, "mira")
	f.waitRegistered(c)
	heardRulesets(t, "mira", c, beforeTheCup)

	clock.Store(mustTime("2026-12-28T00:00:00Z").Add(10 * time.Millisecond).UnixNano())
	reload(strings.Replace(rulesetsWeek, "{", `{"roomJoinLimit": 20,`, 1))
	select {
	case raw := <-c.send:
		var env protocol.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		if env.Type != protocol.TypeGameRulesets || string(env.Data) != duringTheCup {
			t.Fatalf("got %s %s", env.Type, env.Data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the ruleset started, and nobody was told")
	}
}

// waitRegistered waits for the hub's loop to list c.
func (f *lateJoinFixture) waitRegistered(c *Client) {
	f.t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; {
		f.h.mu.Lock()
		listed := f.h.clients[c.user.ID] == c
		f.h.mu.Unlock()
		if listed {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatal("the hub never listed the connection")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestGameRulesetsReachAPlayerLoggingInDuringTheChange(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	reload := f.configured(`{}`)
	f.at("2026-12-30T12:00:00Z")
	c := &Client{hub: f.h, send: make(chan []byte, 64), ip: "192.168.1.20"}
	// GAME_RULESETS is out, but the hub's loop hasn't listed the connection
	// yet when the reload tells everyone.
	hello(t, f.h, c, "mira")
	reload(rulesetsWeek)
	heardRulesets(t, "mira", c, noRulesets)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.h.Run(ctx) // lists it, and catches it up
	select {
	case raw := <-c.send:
		var env protocol.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		if env.Type != protocol.TypeGameRulesets || string(env.Data) != duringTheCup {
			t.Fatalf("got %s %s", env.Type, env.Data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("not caught up after registration")
	}
	// Told once.
	f.h.tellSwitches()
	heardRulesets(t, "mira", c)
}

// A room picks a ruleset like any preset, and keeps its options and name
// when the ruleset goes.
func TestARoomKeepsARulesetThatGoes(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	reload := f.configured(rulesetsWeek)
	f.at("2026-12-30T12:00:00Z")
	f.gameOptionsUser("host")
	f.openRoom(2, "host")
	cup := protocol.RoomUpdateGameOptionsRequest{
		Options: []protocol.GameOption{
			{ID: "stage-list", Label: "Stage list", Param: competitiveCode},
			{ID: "skip-to-css", Label: "Skip to CSS"},
			{ID: "tournament-profile", Label: "Tournament profile"},
		},
		Preset: &protocol.GameOptionPreset{ID: "maafia-monthly", Label: "Maafia Monthly"},
	}
	f.setGameOptions("host", cup)
	if p := f.room.GameOptionsPresetInfo(); p == nil || p.ID != "maafia-monthly" || p.Label != "Maafia Monthly" {
		t.Fatalf("room preset = %+v", p)
	}
	f.drain("host")

	reload(`{}`)
	if p := f.room.GameOptionsPresetInfo(); p == nil || p.ID != "maafia-monthly" || len(f.room.GameOptionList()) != 3 {
		t.Fatalf("after the ruleset went: preset %+v, options %+v", p, f.room.GameOptionList())
	}
	if envs := f.drain("host"); hasType(envs, protocol.TypeRoomState) {
		t.Fatalf("the room was sent again: %v", types(envs))
	}
}

// A ruleset's name is filtered like any preset name a host sends, so one the
// filter blocks is logged when lobby.json gets it.
func TestRulesetNamesTheFilterBlocksAreLogged(t *testing.T) {
	f := newLateJoinFixture(t, 2)
	reload := f.configured(`{}`)
	f.at("2026-12-30T12:00:00Z")
	f.h.mod = moderation.NewManager(moderation.NewFilter([]string{"badword"}), &moderation.AdminStore{}, "")
	logs := captureLogs(t)
	reload(`{"rulesets": [{"id": "rude-cup", "game": "g", "label": "Rude Cup", "options": ["x"],
		"translations": {"ja": {"label": "badword cup"}}}]}`)
	if !hasLine(logs.lines("ruleset name is blocked by the chat filter; hosts can't pick it"), "id=rude-cup",
		"label=\"badword cup\"") {
		t.Fatal("no warning for a blocked ruleset name")
	}

	f.gameOptionsUser("host")
	f.openRoom(2, "host")
	f.setGameOptions("host", protocol.RoomUpdateGameOptionsRequest{
		Options: []protocol.GameOption{{ID: "x", Label: "X"}},
		Preset:  &protocol.GameOptionPreset{ID: "rude-cup", Label: "badword cup"},
	})
	if f.room.GameOptionsPresetInfo() != nil {
		t.Fatal("a ruleset's id let a blocked name through")
	}
}
