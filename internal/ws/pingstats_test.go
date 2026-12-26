package ws

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jay-day/rmgk-lobby/internal/config"
	"github.com/jay-day/rmgk-lobby/internal/pingstats"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/ratelimit"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// placedUser is a connected ping check client behind its own public address
// in a known place.
func (f *lateJoinFixture) placedUser(name, ip, country, region string) *state.User {
	u := f.pingCheckUser(name)
	u.PublicIP, u.Country, u.Region = ip, country, region
	return u
}

func (f *lateJoinFixture) report(name string, peer uint64, rtt int) {
	f.t.Helper()
	f.send(name, protocol.TypePingReport, protocol.PingReportRequest{PeerUserID: peer, RTTMs: rtt})
}

// drainAll empties every connection's inbox.
func (f *lateJoinFixture) drainAll() {
	for name := range f.inbox {
		f.drain(name)
	}
}

func (f *lateJoinFixture) samples() int {
	_, n := f.h.pingStats.Counts()
	return n
}

// filed checks how many samples the store holds, and that the reporter heard
// nothing back: reports are never answered.
func (f *lateJoinFixture) filed(want int, reporters ...string) {
	f.t.Helper()
	if got := f.samples(); got != want {
		f.t.Fatalf("%d samples filed, want %d", got, want)
	}
	for _, name := range reporters {
		if envs := f.drain(name); len(envs) != 0 {
			f.t.Fatalf("%s was answered: %v", name, types(envs))
		}
	}
}

func TestPingReportBetweenRoommates(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	host := f.placedUser("host", "198.51.100.1", "US", "us-east")
	guest := f.placedUser("guest", "203.0.113.2", "BR", "sa")
	stranger := f.placedUser("stranger", "192.0.2.3", "DE", "eu-west")
	room := f.createRoom("host", 4)
	f.drainAll()

	// Not in the room yet, and no grant: dropped.
	f.report("guest", host.ID, 140)
	f.filed(0, "guest")

	f.send("guest", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	if guest.CurrentRoom != room {
		t.Fatal("guest didn't join")
	}
	f.drainAll()

	// Out of range, unknown, malformed or about oneself: dropped.
	for _, rtt := range []int{0, -3, pingstats.MaxRTT + 1} {
		f.report("guest", host.ID, rtt)
	}
	f.report("guest", 99999, 140)
	f.report("guest", guest.ID, 140)
	f.send("guest", protocol.TypePingReport, map[string]any{"peerUserId": host.ID, "rttMs": "140"})
	f.send("guest", protocol.TypePingReport, map[string]any{"peerUserId": host.ID, "rttMs": 140.5})
	// Someone outside the room: dropped.
	f.report("guest", stranger.ID, 140)
	f.filed(0, "guest")

	f.report("guest", host.ID, 140)
	f.filed(1, "guest")
	// The host reporting the same link is the same pair of addresses.
	f.report("host", guest.ID, 150)
	f.filed(1, "host")

	if cells, _ := f.h.pingStats.Counts(); cells != 1 {
		t.Fatalf("%d cells", cells)
	}
}

func TestPingReportAndLastMileWireNames(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	host := f.placedUser("host", "198.51.100.1", "US", "us-east")
	f.placedUser("guest", "203.0.113.2", "BR", "sa")
	room := f.createRoom("host", 4)
	f.send("guest", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	f.drainAll()
	raw := func(name, msgType, data string) {
		f.h.dispatch(f.client(name), protocol.Envelope{Type: msgType, Data: json.RawMessage(data)})
	}
	raw("guest", "PING_REPORT", fmt.Sprintf(`{"peerUserId": %d, "rttMs": 140}`, host.ID))
	f.filed(1, "guest")

	raw("host", "HEARTBEAT", `{"pingToServer": 30, "lastMile": 12}`)
	want := fmt.Sprintf(`{"id":%d,`, host.ID)
	found := false
	for _, env := range f.drain("guest") {
		if env.Type == protocol.TypePresenceDelta && strings.Contains(string(env.Data), want) {
			found = strings.Contains(string(env.Data), `"pingToServer":30,"lastMile":12,`)
		}
	}
	if !found {
		t.Fatal("no presence update with \"lastMile\":12 for the host")
	}
}

func TestPingReportNeedsTwoPCsOnTwoAddresses(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	mira := f.placedUser("mira", "198.51.100.1", "US", "us-west")
	sam := f.addLocal("mira", "sam")
	// a second PC behind mira's address
	sibling := f.placedUser("sibling", "198.51.100.1", "US", "us-west")
	f.createRoom("mira", 4)
	f.send("sibling", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: f.room.ID})
	if sibling.CurrentRoom != f.room || sam.CurrentRoom != f.room {
		t.Fatal("not all seated")
	}
	f.drainAll()

	f.report("mira", sam.ID, 5)
	f.report("sibling", sam.ID, 5)
	f.report("sibling", mira.ID, 5)
	f.filed(0, "mira", "sibling")
}

func TestPingReportOverAPingCheckGrant(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	host := f.placedUser("host", "198.51.100.1", "GB", "eu-west")
	sam := f.addLocal("host", "sam")
	joiner := f.placedUser("joiner", "203.0.113.2", "FR", "eu-west")
	other := f.placedUser("other", "192.0.2.3", "ES", "eu-west")
	room := f.createRoom("host", 4)

	reply := f.requestPingCheck("joiner", room, "")
	if !reply.OK {
		t.Fatalf("ping check %+v", reply)
	}
	f.drainAll()
	if !f.h.pingChecks.linked(joiner, host) || f.h.pingChecks.linked(joiner, other) {
		t.Fatal("linked disagrees with the grants")
	}
	// No grant with someone else.
	f.report("joiner", other.ID, 20)
	f.filed(0, "joiner")
	// Named by its local player, the host's PC is the grant's.
	f.report("joiner", sam.ID, 20)
	f.filed(1, "joiner")
	// Checking changed nothing about the grant.
	f.probe("joiner", host.ID)
	f.heardOneProbeFrom("host", joiner.ID)
}

func TestPingReportFromAnonymousPCsIsDropped(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.placedUser("host", "198.51.100.1", "US", "us-east")
	shy := f.placedUser("shy", "203.0.113.2", "CA", "us-east")
	shy.Anonymous = true
	f.placedUser("plain", "192.0.2.3", "MX", "us-central")
	room := f.createRoom("host", 4)
	for _, name := range []string{"shy", "plain"} {
		f.send(name, protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	}
	f.drainAll()
	f.report("shy", f.users["host"].ID, 40)
	f.report("plain", shy.ID, 40)
	f.filed(0, "shy", "plain")
	f.report("plain", f.users["host"].ID, 40)
	f.filed(1, "plain")
}

func TestPingReportWithoutACountryIsDropped(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	host := f.placedUser("host", "198.51.100.1", "", "")
	f.placedUser("guest", "203.0.113.2", "BR", "sa")
	room := f.createRoom("host", 4)
	f.send("guest", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	f.drainAll()
	f.report("guest", host.ID, 140)
	f.filed(0, "guest")
}

func TestPingReportIsRateLimited(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	l := ratelimit.NewActionLimiter()
	l.SetLimits(func() ratelimit.ActionLimits { return only(once(ratelimit.ActionPingReport)) })
	f.h.SetActionLimiter(l)

	f.placedUser("host", "198.51.100.1", "US", "us-east")
	f.placedUser("a", "203.0.113.2", "BR", "sa")
	f.placedUser("b", "192.0.2.3", "AR", "sa")
	f.placedUser("stranger", "192.0.2.4", "CL", "sa")
	room := f.createRoom("host", 4)
	for _, name := range []string{"a", "b"} {
		f.send(name, protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	}
	f.drainAll()
	c := f.client("host")
	c.ip = "198.51.100.1"
	send := func(peer string) {
		raw, _ := json.Marshal(protocol.PingReportRequest{PeerUserID: f.users[peer].ID, RTTMs: 150})
		f.h.dispatch(c, protocol.Envelope{Type: protocol.TypePingReport, Data: raw})
	}
	// A report that is dropped anyway spends nothing.
	send("stranger")
	f.filed(0, "host")
	send("a")
	f.filed(1, "host")
	send("b")
	f.filed(1, "host") // over the budget: refused, silently
	if rec := l.Snapshot(); len(rec) != 1 || rec[0].Refused[ratelimit.ActionPingReport] != 1 || rec[0].TotalRefused != 1 {
		t.Fatalf("limiter report %+v", rec)
	}
}

func TestPingReportTreatsAnIPv6HomeAsOneAddress(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	host := f.placedUser("host", "2001:db8:1:2::10", "US", "us-east")
	f.placedUser("sibling", "2001:db8:1:2:aaaa:bbbb:cccc:dddd", "US", "us-east")
	guest := f.placedUser("guest", "2001:db8:9:9::1", "BR", "sa")
	room := f.createRoom("host", 4)
	for _, name := range []string{"sibling", "guest"} {
		f.send(name, protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	}
	f.drainAll()
	f.report("sibling", host.ID, 2)
	f.filed(0, "sibling")
	f.report("guest", host.ID, 140)
	f.filed(1, "guest")
	// The host's home again, through its other PC and a new privacy address.
	f.report("sibling", guest.ID, 140)
	host.PublicIP = "2001:db8:1:2:1234::1"
	f.report("host", guest.ID, 140)
	f.filed(1, "sibling", "host")
}

func TestDroppedPingReportsSpendNoBudget(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	l := ratelimit.NewActionLimiter()
	l.SetLimits(func() ratelimit.ActionLimits { return only(once(ratelimit.ActionPingReport)) })
	f.h.SetActionLimiter(l)

	f.placedUser("host", "198.51.100.1", "US", "us-east")
	f.placedUser("a", "203.0.113.2", "BR", "sa")
	f.placedUser("nowhere", "192.0.2.5", "", "")
	f.placedUser("shy", "192.0.2.6", "PE", "sa").Anonymous = true
	room := f.createRoom("host", 4)
	for _, name := range []string{"a", "nowhere", "shy"} {
		f.send(name, protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
		if f.users[name].CurrentRoom != room {
			t.Fatalf("%s not seated", name)
		}
	}
	f.drainAll()
	reportTimes := func(n int, from, to string) {
		raw, _ := json.Marshal(protocol.PingReportRequest{PeerUserID: f.users[to].ID, RTTMs: 150})
		c := f.client(from)
		c.ip = f.users[from].PublicIP // each has its own budget
		for i := 0; i < n; i++ {
			f.h.dispatch(c, protocol.Envelope{Type: protocol.TypePingReport, Data: raw})
		}
	}
	refused := func(want int) {
		t.Helper()
		got := 0
		for _, rec := range l.Snapshot() {
			got += rec.TotalRefused
		}
		if got != want {
			t.Fatalf("%d refusals (strikes), want %d", got, want)
		}
	}

	reportTimes(5, "host", "nowhere")
	reportTimes(5, "host", "shy")
	reportTimes(5, "shy", "host")
	f.filed(0, "host", "shy")
	reportTimes(1, "a", "host")
	reportTimes(5, "host", "a") // the same link from its other end
	f.filed(1, "host", "a")
	refused(0)

	// The host's budget is whole: a report that counts is filed, and with it
	// spent the routine ones still aren't strikes.
	f.users["nowhere"].Country = "PE"
	reportTimes(5, "host", "nowhere")
	f.filed(2, "host")
	reportTimes(5, "host", "a")
	reportTimes(5, "host", "shy")
	refused(0)

	// The next one that would be filed is over the limit.
	f.users["shy"].Anonymous = false
	reportTimes(1, "host", "shy")
	f.filed(2, "host")
	refused(1)
}

func TestRoomJoinMeasuredPingIsFiled(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	f.placedUser("host", "198.51.100.1", "US", "us-east")
	f.placedUser("estimated", "203.0.113.2", "BR", "sa")
	f.placedUser("measured", "192.0.2.3", "AR", "sa")
	old := f.placedUser("oldclient", "192.0.2.4", "CL", "sa")
	old.PingCheck = false
	room := f.createRoom("host", 4)

	f.joinMeasured("estimated", room, 140, false)
	f.joinMeasured("oldclient", room, 140, true)
	f.filed(0)
	f.joinMeasured("measured", room, 160, true)
	f.filed(1)
	if f.users["measured"].CurrentRoom != room {
		t.Fatal("not seated")
	}
	// The PING_REPORT of the same measurement adds nothing.
	f.report("measured", f.users["host"].ID, 160)
	f.filed(1)
}

// helloWith runs HELLO on a new connection from ip and returns its replies.
func helloWith(t *testing.T, h *Hub, ip string, fields map[string]any) (*Client, []protocol.Envelope) {
	t.Helper()
	c := &Client{hub: h, send: make(chan []byte, 64), ip: ip}
	req := map[string]any{"username": fmt.Sprintf("user%d", h.state.UserCount()+1), "clientVersion": "vdev-test"}
	for k, v := range fields {
		req[k] = v
	}
	raw, _ := json.Marshal(req)
	if err := h.handleHello(c, protocol.Envelope{Type: protocol.TypeHello, Data: raw}); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	return c, drainClient(t, c)
}

func TestPingTableIsSentToClientsThatAsk(t *testing.T) {
	h := NewHub(state.New(), "", protocol.ICEConfiguration{}, nil, nil)
	for i := 1; i <= 5; i++ {
		// BR-US:us-east with both last miles known, BR-DE without
		smp := pingstats.Sample{
			AddrA: fmt.Sprintf("198.51.100.%d", i), AddrB: fmt.Sprintf("203.0.113.%d", i),
			BucketA: "US:us-east", BucketB: "BR", RTTMs: 140, LastMileA: 10, LastMileB: 12,
		}
		h.pingStats.Add(smp)
		smp.AddrA, smp.BucketA, smp.LastMileA = fmt.Sprintf("192.0.2.%d", i), "DE", 0
		h.pingStats.Add(smp)
	}

	_, envs := helloWith(t, h, "192.168.1.20", map[string]any{"pingTable": true})
	got := types(envs)
	// Other messages may come in between (GAME_RULESETS does).
	hello, table, presence := slices.Index(got, protocol.TypeHelloOK), slices.Index(got, protocol.TypePingTable),
		slices.Index(got, protocol.TypePresenceFull)
	if hello != 0 || table < hello || presence < table {
		t.Fatalf("sent %v, want HELLO_OK first, then PING_TABLE before PRESENCE_FULL", got)
	}
	ok := payloadOf[protocol.HelloOKResponse](t, envs, protocol.TypeHelloOK)
	if !ok.PingReports || len(ok.LastMileProbes) != 1 || ok.LastMileProbes[0] != config.DefaultLastMileProbe {
		t.Fatalf("HELLO_OK %+v", ok)
	}
	// the wire form, as the contract spells it
	env, _ := findEnvelope(envs, protocol.TypePingTable)
	const wantTable = `{"cells":[{"a":"BR","b":"DE","ms":140,"n":5},{"a":"BR","b":"US:us-east","ms":140,"backboneMs":118,"n":5}]}`
	if string(env.Data) != wantTable {
		t.Fatalf("PING_TABLE %s, want %s", env.Data, wantTable)
	}
	env, _ = findEnvelope(envs, protocol.TypeHelloOK)
	if !strings.Contains(string(env.Data), `"pingReports":true,"lastMileProbes":["stun.cloudflare.com:3478"]`) {
		t.Fatalf("HELLO_OK %s", env.Data)
	}
	payload := payloadOf[protocol.PingTablePayload](t, envs, protocol.TypePingTable)
	if len(payload.Cells) != 2 {
		t.Fatalf("cells %+v", payload.Cells)
	}
	// sorted by a, then b
	de, us := payload.Cells[0], payload.Cells[1]
	if de.A != "BR" || de.B != "DE" || de.Ms != 140 || de.N != 5 || de.BackboneMs != nil {
		t.Fatalf("BR-DE cell %+v", de)
	}
	if us.A != "BR" || us.B != "US:us-east" || us.Ms != 140 || us.N != 5 || us.BackboneMs == nil || *us.BackboneMs != 118 {
		t.Fatalf("BR-US cell %+v", us)
	}

	// Without pingTable there's no table.
	_, envs = helloWith(t, h, "192.168.1.21", nil)
	if hasType(envs, protocol.TypePingTable) {
		t.Fatalf("PING_TABLE sent unasked: %v", types(envs))
	}

	// An empty table is a list, not null.
	empty := NewHub(state.New(), "", protocol.ICEConfiguration{}, nil, nil)
	_, envs = helloWith(t, empty, "192.168.1.22", map[string]any{"pingTable": true})
	env, found := findEnvelope(envs, protocol.TypePingTable)
	if !found || string(env.Data) != `{"cells":[]}` {
		t.Fatalf("empty table %s (%v)", env.Data, found)
	}
}

// hubWithConfig is a hub reading lobby.json with body.
func hubWithConfig(t *testing.T, body string) *Hub {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lobby.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := config.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return NewHub(state.New(), "", protocol.ICEConfiguration{}, nil, settings)
}

func TestHelloOKLastMileProbesFollowTheConfig(t *testing.T) {
	h := hubWithConfig(t, `{"lastMileProbes": ["stun.example.com:3478", "198.51.100.9:19302"]}`)
	_, envs := helloWith(t, h, "192.168.1.20", nil)
	ok := payloadOf[protocol.HelloOKResponse](t, envs, protocol.TypeHelloOK)
	if strings.Join(ok.LastMileProbes, ",") != "stun.example.com:3478,198.51.100.9:19302" {
		t.Fatalf("probes %v", ok.LastMileProbes)
	}

	off := hubWithConfig(t, `{"lastMileProbes": []}`)
	_, envs = helloWith(t, off, "192.168.1.20", nil)
	env, _ := findEnvelope(envs, protocol.TypeHelloOK)
	if strings.Contains(string(env.Data), "lastMileProbes") || !strings.Contains(string(env.Data), `"pingReports":true`) {
		t.Fatalf("HELLO_OK with the probes off: %s", env.Data)
	}
}

func TestGeoOverridesApplyAtHello(t *testing.T) {
	h := hubWithConfig(t, `{"geoOverrides": [
		{"cidr": "192.168.1.0/24", "country": "DO"},
		{"cidr": "192.168.2.0/24", "country": "US"},
		{"cidr": "bogus", "country": "US"}
	]}`)
	c, envs := helloWith(t, h, "192.168.1.20", nil)
	if c.user.Country != "DO" || c.user.Region != "us-east" {
		t.Fatalf("overridden user is %q/%q, want DO/us-east", c.user.Country, c.user.Region)
	}
	if pu := h.presenceUserFromState(c.user); pu.Country != "DO" {
		t.Fatalf("presence says %q, want DO", pu.Country)
	}
	if ok := payloadOf[protocol.HelloOKResponse](t, envs, protocol.TypeHelloOK); ok.Region != "us-east" {
		t.Fatalf("HELLO_OK region %q", ok.Region)
	}
	// still split by time zone like any North American address
	c, _ = helloWith(t, h, "192.168.2.20", map[string]any{"tzOffset": -8 * 3600})
	if c.user.Country != "US" || c.user.Region != "us-west" {
		t.Fatalf("overridden US user is %q/%q, want US/us-west", c.user.Country, c.user.Region)
	}
	// outside every override: as before
	c, _ = helloWith(t, h, "192.168.3.20", nil)
	if c.user.Country != "" || c.user.Region != "" {
		t.Fatalf("private address got %q/%q", c.user.Country, c.user.Region)
	}
}

// presenceOf returns the presence entries for id in name's queued PRESENCE_DELTAs.
func (f *lateJoinFixture) presenceUpdates(name string, id uint64) []protocol.PresenceUser {
	f.t.Helper()
	var out []protocol.PresenceUser
	for _, env := range f.drain(name) {
		if env.Type != protocol.TypePresenceDelta {
			continue
		}
		var d protocol.PresenceDeltaPayload
		if err := json.Unmarshal(env.Data, &d); err != nil {
			f.t.Fatal(err)
		}
		for _, u := range append(d.Added, d.Updated...) {
			if u.ID == id {
				out = append(out, u)
			}
		}
	}
	return out
}

func TestLastMileFromHeartbeatReachesPresence(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	mira := f.placedUser("mira", "198.51.100.1", "US", "us-east")
	sam := f.addLocal("mira", "sam")
	f.placedUser("kart", "203.0.113.2", "BR", "sa")
	f.drain("mira")
	f.drain("kart")

	// Not yet known: left out of presence.
	raw, _ := json.Marshal(f.h.presenceUserFromState(mira))
	if strings.Contains(string(raw), "lastMile") {
		t.Fatalf("presence before any report: %s", raw)
	}

	// A heartbeat without it changes nothing and sends nothing.
	f.send("mira", protocol.TypeHeartbeat, protocol.HeartbeatRequest{PingToServer: 40})
	if got := f.presenceUpdates("kart", mira.ID); len(got) != 0 {
		t.Fatalf("presence sent for a heartbeat without a last mile: %+v", got)
	}

	// The first one known reaches the lobby at once, for every player on the PC.
	f.send("mira", protocol.TypeHeartbeat, protocol.HeartbeatRequest{PingToServer: 40, LastMile: 23})
	kartSaw := f.drain("kart")
	for _, u := range []*state.User{mira, sam} {
		if u.GetLastMile() != 23 {
			t.Fatalf("%s's last mile %d", u.Username, u.GetLastMile())
		}
	}
	updates := 0
	for _, env := range kartSaw {
		var d protocol.PresenceDeltaPayload
		if env.Type != protocol.TypePresenceDelta || json.Unmarshal(env.Data, &d) != nil {
			continue
		}
		for _, u := range d.Updated {
			if (u.ID == mira.ID || u.ID == sam.ID) && u.LastMile == 23 && u.PingToServer == 40 {
				updates++
			}
		}
	}
	if updates != 2 {
		t.Fatalf("kart got %d presence updates carrying the last mile, want 2: %v", updates, types(kartSaw))
	}
	if ack := payloadOf[protocol.HeartbeatAckResponse](t, f.drain("mira"), protocol.TypeHeartbeatAck); ack.ServerTime == 0 {
		t.Fatal("no heartbeat ack")
	}

	// Later changes are stored without a broadcast; 0 keeps the last one.
	f.send("mira", protocol.TypeHeartbeat, protocol.HeartbeatRequest{LastMile: 31})
	f.send("mira", protocol.TypeHeartbeat, protocol.HeartbeatRequest{})
	if got := f.presenceUpdates("kart", mira.ID); len(got) != 0 {
		t.Fatalf("presence sent for a changed last mile: %+v", got)
	}
	if mira.GetLastMile() != 31 || sam.GetLastMile() != 31 {
		t.Fatalf("last miles %d/%d, want 31", mira.GetLastMile(), sam.GetLastMile())
	}
	if pu := f.h.presenceUserFromState(sam); pu.LastMile != 31 {
		t.Fatalf("local player's presence %+v", pu)
	}

	// A local player added later starts with the PC's.
	lee := f.addLocal("mira", "lee")
	if lee.GetLastMile() != 31 {
		t.Fatalf("new local player's last mile %d", lee.GetLastMile())
	}
	if got := f.presenceUpdates("kart", lee.ID); len(got) != 1 || got[0].LastMile != 31 {
		t.Fatalf("new local player's presence %+v", got)
	}

	// An away flip and the first last mile in one heartbeat: one update each.
	f.placedUser("zed", "192.0.2.9", "DE", "eu-west").SetState(state.UserStateIdle)
	f.drain("kart")
	f.send("zed", protocol.TypeHeartbeat, protocol.HeartbeatRequest{Away: true, LastMile: 9})
	if got := f.presenceUpdates("kart", f.users["zed"].ID); len(got) != 1 || got[0].LastMile != 9 ||
		got[0].State != string(state.UserStateAway) {
		t.Fatalf("zed's updates %+v", got)
	}
}

func TestPingStatsWithTheLastMilesKnown(t *testing.T) {
	f := newLateJoinFixture(t, 4)
	host := f.placedUser("host", "198.51.100.1", "US", "us-east")
	guest := f.placedUser("guest", "203.0.113.2", "BR", "sa")
	room := f.createRoom("host", 4)
	f.send("guest", protocol.TypeRoomJoin, protocol.RoomJoinRequest{RoomID: room.ID})
	host.SetLastMile(10)
	guest.SetLastMile(15)
	f.report("guest", host.ID, 140)
	f.filed(1)

	// Four more pairs, filed past the link check, make the cell public; its
	// backbone is 140-10-15.
	for i := 3; i <= 6; i++ {
		a := f.placedUser(fmt.Sprintf("h%d", i), fmt.Sprintf("198.51.100.%d", i), "US", "us-east")
		b := f.placedUser(fmt.Sprintf("g%d", i), fmt.Sprintf("203.0.113.%d", i), "BR", "sa")
		a.SetLastMile(10)
		b.SetLastMile(15)
		if f.h.pingLinked(a, b) {
			t.Fatal("two strangers are linked")
		}
		if !f.h.filePingSample(a, b, 140) {
			t.Fatalf("pair %d refused", i)
		}
	}
	cells := f.h.pingStats.Table()
	if len(cells) != 1 || cells[0].A != "BR" || cells[0].B != "US:us-east" || cells[0].N != 5 ||
		!cells[0].HasBackbone || cells[0].BackboneMs != 115 {
		t.Fatalf("table %+v", cells)
	}
}
