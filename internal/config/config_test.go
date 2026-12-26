package config

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/ratelimit"
)

func TestParseKeepsDefaultsForMissingKeys(t *testing.T) {
	s, unknown, err := Parse([]byte(`{"minClientVersion": "0.9.15"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 0 {
		t.Fatalf("unexpected unknown keys %v", unknown)
	}
	if got := s.MinClient().String(); got != "0.9.15" {
		t.Fatalf("MinClient = %s, want 0.9.15", got)
	}
	d := Defaults()
	if s.LiveReplayKeyframeSeconds != d.LiveReplayKeyframeSeconds || s.ConnectAttempts != d.ConnectAttempts {
		t.Fatalf("omitted keys lost their defaults: %+v", s)
	}
	const want = "Your RMG-K is out of date. Go to the Help menu and run Check For Updates or download version 0.9.15 or newer."
	if got := s.OutdatedMessage(); got != want {
		t.Fatalf("OutdatedMessage = %q, want %q", got, want)
	}
}

func TestParseEmptyIsDefaults(t *testing.T) {
	s, _, err := Parse([]byte("  \n"))
	if err != nil {
		t.Fatal(err)
	}
	if s.MinClientVersion != Defaults().MinClientVersion {
		t.Fatalf("empty file changed minClientVersion to %q", s.MinClientVersion)
	}
}

func TestParseReportsUnknownKeys(t *testing.T) {
	_, unknown, err := Parse([]byte(`{"minClientVerison": "0.9.15", "liveReplayKeyframeSeconds": 20}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 1 || unknown[0] != "minClientVerison" {
		t.Fatalf("unknown = %v, want [minClientVerison]", unknown)
	}
}

func TestParseRejectsInvalid(t *testing.T) {
	for _, data := range []string{
		`{"minClientVersion": "0.9.15-beta"}`,
		`{"minClientVersion": ""}`,
		`{"liveReplayKeyframeSeconds": 2}`,
		`{"liveReplayKeyframeSeconds": 3600}`,
		`{"quickMatchWarmupSeconds": 0}`,
		`{"maxConnectionsPerIP": 0}`,
		`{"connectAttempts": "5"}`,
		`{"minClientVersion": "0.9.15",}`,
		`[]`,
	} {
		if _, _, err := Parse([]byte(data)); err == nil {
			t.Errorf("Parse(%s) succeeded, want error", data)
		}
	}
}

func TestKeyframeOnDemandSetting(t *testing.T) {
	if Defaults().LiveReplayKeyframeOnDemand {
		t.Fatal("keyframes on demand should be off by default")
	}
	s, unknown, err := Parse([]byte(`{"liveReplayKeyframeOnDemand": true, "liveReplayKeyframeSeconds": 45}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 0 {
		t.Fatalf("unexpected unknown keys %v", unknown)
	}
	if !s.LiveReplayKeyframeOnDemand || s.LiveReplayKeyframeSeconds != 45 {
		t.Fatalf("parsed %+v", s)
	}
	if _, _, err := Parse([]byte(`{"liveReplayKeyframeOnDemand": "yes"}`)); err == nil {
		t.Fatal("a non-boolean liveReplayKeyframeOnDemand was accepted")
	}
	changes := diff(Defaults(), s)
	found := false
	for i := 0; i+1 < len(changes); i += 2 {
		if changes[i] == "liveReplayKeyframeOnDemand" {
			found = changes[i+1] == "true (was false)"
		}
	}
	if !found {
		t.Fatalf("reload diff doesn't report the change: %v", changes)
	}
}

func TestReloadLogsChanges(t *testing.T) {
	a, _, _ := Parse([]byte(`{}`))
	b, _, _ := Parse([]byte(`{"roomCreateLimit": 3, "spectateLimit": 4}`))
	changes := diff(a, b)
	got := map[string]string{}
	for i := 0; i+1 < len(changes); i += 2 {
		got[changes[i].(string)] = changes[i+1].(string)
	}
	if got["roomCreateLimit"] != "3 (was 5)" || got["spectateLimit"] != "4 (was 10)" {
		t.Fatalf("changes logged as %v", got)
	}
	if len(got) != 2 {
		t.Fatalf("changes = %v", changes)
	}
}

func TestJoinLimitSwitches(t *testing.T) {
	if d := Defaults(); !d.AllowRoomWiredOnly || !d.AllowRoomMaxPing {
		t.Fatalf("defaults: allowRoomWiredOnly %v, allowRoomMaxPing %v; want both on", d.AllowRoomWiredOnly, d.AllowRoomMaxPing)
	}
	for _, tc := range []struct {
		data               string
		wiredOnly, maxPing bool
	}{
		{``, true, true},
		{`{}`, true, true},
		{`{"minClientVersion": "0.9.15"}`, true, true},
		{`{"allowRoomWiredOnly": false}`, false, true},
		{`{"allowRoomMaxPing": false}`, true, false},
		{`{"allowRoomWiredOnly": false, "allowRoomMaxPing": false}`, false, false},
		{`{"allowRoomWiredOnly": true, "allowRoomMaxPing": true}`, true, true},
	} {
		s, unknown, err := Parse([]byte(tc.data))
		if err != nil || len(unknown) != 0 {
			t.Fatalf("Parse(%s): %v, unknown %v", tc.data, err, unknown)
		}
		if s.AllowRoomWiredOnly != tc.wiredOnly || s.AllowRoomMaxPing != tc.maxPing {
			t.Fatalf("Parse(%s): allowRoomWiredOnly %v, allowRoomMaxPing %v; want %v, %v",
				tc.data, s.AllowRoomWiredOnly, s.AllowRoomMaxPing, tc.wiredOnly, tc.maxPing)
		}
	}
	for _, data := range []string{`{"allowRoomWiredOnly": "no"}`, `{"allowRoomMaxPing": 0}`} {
		if _, _, err := Parse([]byte(data)); err == nil {
			t.Errorf("Parse(%s) accepted it", data)
		}
	}
	s, _, _ := Parse([]byte(`{"allowRoomMaxPing": false}`))
	changes := diff(Defaults(), s)
	if len(changes) != 2 || changes[0] != "allowRoomMaxPing" || changes[1] != "false (was true)" {
		t.Fatalf("reload diff = %v", changes)
	}
}

func TestSpectatorChatForPlayersSwitch(t *testing.T) {
	if !Defaults().SpectatorChatForPlayers {
		t.Fatal("players should share their spectators' chat by default")
	}
	for data, want := range map[string]bool{
		``:                                   true,
		`{}`:                                 true,
		`{"allowRoomWiredOnly": false}`:      true,
		`{"spectatorChatForPlayers": false}`: false,
		`{"spectatorChatForPlayers": true}`:  true,
	} {
		s, unknown, err := Parse([]byte(data))
		if err != nil || len(unknown) != 0 {
			t.Fatalf("Parse(%s): %v, unknown %v", data, err, unknown)
		}
		if s.SpectatorChatForPlayers != want {
			t.Fatalf("Parse(%s): spectatorChatForPlayers %v, want %v", data, s.SpectatorChatForPlayers, want)
		}
	}
	if _, _, err := Parse([]byte(`{"spectatorChatForPlayers": "off"}`)); err == nil {
		t.Error("a non-boolean spectatorChatForPlayers was accepted")
	}
	s, _, _ := Parse([]byte(`{"spectatorChatForPlayers": false}`))
	changes := diff(Defaults(), s)
	if len(changes) != 2 || changes[0] != "spectatorChatForPlayers" || changes[1] != "false (was true)" {
		t.Fatalf("reload diff = %v", changes)
	}
}

func TestStoreOnChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lobby.json")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	type call struct{ old, cur *Settings }
	var calls []call
	st.OnChange(func(old, cur *Settings) {
		if st.Get() != cur {
			t.Error("the hook ran before Get returned the new settings")
		}
		calls = append(calls, call{old, cur})
	})

	write(t, path, `{"allowRoomWiredOnly": false}`)
	st.Reload()
	if len(calls) != 1 || !calls[0].old.AllowRoomWiredOnly || calls[0].cur.AllowRoomWiredOnly || !calls[0].cur.AllowRoomMaxPing {
		t.Fatalf("after turning wired only off: %d calls %+v", len(calls), calls)
	}
	// Nothing changed, or the edit is broken: no call.
	st.Reload()
	write(t, path, `{"allowRoomWiredOnly": `)
	st.Reload()
	if len(calls) != 1 {
		t.Fatalf("%d calls, want still 1", len(calls))
	}
	// Deleting the file brings the defaults back, which is a change.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	st.Reload()
	if len(calls) != 2 || calls[1].old.AllowRoomWiredOnly || !calls[1].cur.AllowRoomWiredOnly {
		t.Fatalf("after delete: %d calls %+v", len(calls), calls)
	}

	var none *Store
	none.OnChange(func(old, cur *Settings) { t.Error("a nil store called its hook") })
}

func TestOutdatedMessageOverride(t *testing.T) {
	s, _, err := Parse([]byte(`{"outdatedClientMessage": "Update at example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.OutdatedMessage() != "Update at example.com" {
		t.Fatalf("OutdatedMessage = %q", s.OutdatedMessage())
	}
}

func TestNilStoreGivesDefaults(t *testing.T) {
	var st *Store
	if st.Get().MinClientVersion != Defaults().MinClientVersion {
		t.Fatal("nil store didn't return defaults")
	}
}

func TestStoreReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lobby.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("missing file should load defaults: %v", err)
	}
	if st.Get().MinClientVersion != "0.9.13b" {
		t.Fatalf("defaults: minClientVersion = %q", st.Get().MinClientVersion)
	}

	write(t, path, `{"minClientVersion": "0.9.15", "liveReplayKeyframeSeconds": 20}`)
	st.Reload()
	if got := st.Get(); got.MinClientVersion != "0.9.15" || got.LiveReplayKeyframeSeconds != 20 {
		t.Fatalf("after reload: %+v", got)
	}

	// A broken edit keeps the last good settings.
	write(t, path, `{"minClientVersion": `)
	st.Reload()
	if st.Get().MinClientVersion != "0.9.15" {
		t.Fatalf("invalid file replaced settings: %+v", st.Get())
	}

	// Deleting the file restores the defaults.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	st.Reload()
	if st.Get().MinClientVersion != "0.9.13b" {
		t.Fatalf("after delete: minClientVersion = %q", st.Get().MinClientVersion)
	}
}

func TestOpenRejectsInvalidFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lobby.json")
	write(t, path, `{"minClientVersion": "latest"}`)
	if _, err := Open(path); err == nil {
		t.Fatal("Open accepted an invalid file")
	}
}

func TestWatchFileSeesCreateEditAndDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lobby.json")
	changed := make(chan struct{}, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go WatchFile(ctx, path, 10*time.Millisecond, func() { changed <- struct{}{} })

	expect := func(what string) {
		t.Helper()
		select {
		case <-changed:
		case <-time.After(2 * time.Second):
			t.Fatalf("no change reported after %s", what)
		}
	}
	time.Sleep(30 * time.Millisecond) // let the watcher take its first stamp
	write(t, path, `{}`)
	expect("create")
	write(t, path, `{"minClientVersion": "0.9.15"}`)
	expect("edit")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	expect("delete")
}

func TestReleaseVersionOrder(t *testing.T) {
	order := []string{"0.9", "0.9.13", "0.9.13a", "0.9.13b", "v0.9.14", "0.10.0", "1.0.0"}
	for i := 1; i < len(order); i++ {
		a, okA := ParseReleaseVersion(order[i-1])
		b, okB := ParseReleaseVersion(order[i])
		if !okA || !okB {
			t.Fatalf("parse failed for %s or %s", order[i-1], order[i])
		}
		if !a.Less(b) || b.Less(a) {
			t.Fatalf("expected %s < %s", order[i-1], order[i])
		}
	}
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRateLimitDefaults(t *testing.T) {
	want := ratelimit.DefaultActionLimits()
	for _, s := range []*Settings{Defaults(), (*Store)(nil).Get()} {
		got := s.ActionLimits()
		if !reflect.DeepEqual(got.Rates, want.Rates) || got.BanStrikes != 40 || got.BanWindow != 10*time.Minute ||
			got.BanDuration != time.Hour || got.ReportTTL != 7*24*time.Hour || got.MaxIPs != ratelimit.DefaultActionMaxIPs {
			t.Fatalf("default limits = %+v, want %+v", got, want)
		}
		if s.RoomListMinInterval() != 250*time.Millisecond {
			t.Fatalf("room list interval = %v", s.RoomListMinInterval())
		}
	}
	// Parse builds the same from an empty file
	s, _, err := Parse(nil)
	if err != nil || !reflect.DeepEqual(s.ActionLimits(), Defaults().ActionLimits()) {
		t.Fatalf("parsed defaults differ: %+v (%v)", s.ActionLimits(), err)
	}
}

func TestRateLimitSettings(t *testing.T) {
	s, unknown, err := Parse([]byte(`{"roomCreateLimit": 2, "roomCreateWindowSeconds": 30, "spectateLimit": 0,
		"lobbyUpdateWindowSeconds": 10, "abuseBanStrikes": 0, "abuseBanWindowSeconds": 120, "abuseBanSeconds": 600,
		"abuseReportDays": 3, "roomListMinIntervalMs": 0}`))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("parse: %v %v", err, unknown)
	}
	l := s.ActionLimits()
	if r := l.Rates[ratelimit.ActionRoomCreate]; r.Count != 2 || r.Window != 30*time.Second {
		t.Fatalf("room_create = %+v", r)
	}
	if r := l.Rates[ratelimit.ActionSpectate]; r.Count != 0 {
		t.Fatalf("spectate 0 should lift the limit, got %+v", r)
	}
	if r := l.Rates[ratelimit.ActionLobbyUpdate]; r.Count != 30 || r.Window != 10*time.Second {
		t.Fatalf("lobby_update = %+v", r)
	}
	if l.BanStrikes != 0 || l.BanWindow != 2*time.Minute || l.BanDuration != 10*time.Minute || l.ReportTTL != 3*24*time.Hour {
		t.Fatalf("ban settings = %+v", l)
	}
	if s.RoomListMinInterval() != 0 {
		t.Fatal("roomListMinIntervalMs 0 should turn coalescing off")
	}
	// a reload logs each change with its old value
	changes := diff(Defaults(), s)
	got := map[string]string{}
	for i := 0; i+1 < len(changes); i += 2 {
		got[changes[i].(string)] = changes[i+1].(string)
	}
	if got["roomCreateLimit"] != "2 (was 5)" || got["roomListMinIntervalMs"] != "0 (was 250)" || got["abuseBanStrikes"] != "0 (was 40)" {
		t.Fatalf("changes logged as %v", got)
	}
}

func TestRateLimitSettingsRejected(t *testing.T) {
	for _, data := range []string{
		`{"roomCreateLimit": -1}`,
		`{"roomJoinLimit": 1001}`,
		`{"matchStartWindowSeconds": 0}`,
		`{"spectateWindowSeconds": 3601}`,
		`{"abuseBanStrikes": -1}`,
		`{"abuseBanStrikes": 1001}`,
		`{"abuseBanWindowSeconds": 0}`,
		`{"abuseBanSeconds": 0}`,
		`{"abuseBanSeconds": 2592001}`,
		`{"abuseReportDays": 0}`,
		`{"abuseReportDays": 366}`,
		`{"roomListMinIntervalMs": -1}`,
		`{"roomListMinIntervalMs": 5001}`,
	} {
		if _, _, err := Parse([]byte(data)); err == nil {
			t.Errorf("Parse(%s) accepted it", data)
		}
	}
}

func TestPingReportLimitSettings(t *testing.T) {
	if r := Defaults().ActionLimits().Rates[ratelimit.ActionPingReport]; r.Count != 30 || r.Window != time.Minute {
		t.Fatalf("default ping_report = %+v", r)
	}
	s, unknown, err := Parse([]byte(`{"pingReportLimit": 0, "pingReportWindowSeconds": 120}`))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("parse: %v %v", err, unknown)
	}
	if r := s.ActionLimits().Rates[ratelimit.ActionPingReport]; r.Count != 0 || r.Window != 2*time.Minute {
		t.Fatalf("ping_report = %+v", r)
	}
	for _, data := range []string{`{"pingReportLimit": -1}`, `{"pingReportLimit": 1001}`, `{"pingReportWindowSeconds": 0}`} {
		if _, _, err := Parse([]byte(data)); err == nil {
			t.Errorf("Parse(%s) accepted it", data)
		}
	}
}

func TestLastMileProbes(t *testing.T) {
	d := Defaults()
	if len(d.LastMileProbes) != 1 || d.LastMileProbes[0] != "stun.cloudflare.com:3478" {
		t.Fatalf("default probes %v", d.LastMileProbes)
	}
	if s, _, _ := Parse([]byte(`{}`)); len(s.LastMileProbes) != 1 {
		t.Fatalf("a file without the key lost the default: %v", s.LastMileProbes)
	}
	s, unknown, err := Parse([]byte(`{"lastMileProbes": [" stun.example.com:3478", "198.51.100.7:19302", "[2001:db8::1]:3478"]}`))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("parse: %v %v", err, unknown)
	}
	want := []string{"stun.example.com:3478", "198.51.100.7:19302", "[2001:db8::1]:3478"}
	if !reflect.DeepEqual(s.LastMileProbes, want) {
		t.Fatalf("probes %v, want %v", s.LastMileProbes, want)
	}
	// an empty list or null turns the feature off
	for _, data := range []string{`{"lastMileProbes": []}`, `{"lastMileProbes": null}`} {
		s, _, err := Parse([]byte(data))
		if err != nil || s.LastMileProbes == nil || len(s.LastMileProbes) != 0 {
			t.Fatalf("Parse(%s) = %#v, %v", data, s.LastMileProbes, err)
		}
	}
	for _, data := range []string{
		`{"lastMileProbes": ["stun.example.com"]}`,
		`{"lastMileProbes": ["stun.example.com:0"]}`,
		`{"lastMileProbes": ["stun.example.com:65536"]}`,
		`{"lastMileProbes": [":3478"]}`,
		`{"lastMileProbes": ["stun example.com:3478"]}`,
		`{"lastMileProbes": ["-bad.example.com:3478"]}`,
		`{"lastMileProbes": "stun.example.com:3478"}`,
		`{"lastMileProbes": ["a:1","a:1","a:1","a:1","a:1","a:1","a:1","a:1","a:1"]}`,
	} {
		if _, _, err := Parse([]byte(data)); err == nil {
			t.Errorf("Parse(%s) accepted it", data)
		}
	}
	// a reload logs the change as a list
	off, _, _ := Parse([]byte(`{"lastMileProbes": []}`))
	changes := diff(Defaults(), off)
	if len(changes) != 2 || changes[0] != "lastMileProbes" || changes[1] != `[] (was ["stun.cloudflare.com:3478"])` {
		t.Fatalf("changes logged as %v", changes)
	}
}

func TestGeoOverrides(t *testing.T) {
	if d := Defaults(); len(d.GeoOverrides) != 0 || len(d.CountryOverrides()) != 0 {
		t.Fatal("geoOverrides should ship empty")
	}
	s, unknown, err := Parse([]byte(`{"geoOverrides": [
		{"cidr": "203.0.113.0/24", "country": "do"},
		{"cidr": "not a network", "country": "PR"},
		{"cidr": "2001:db8::/32", "country": "JM"},
		{"cidr": "198.51.100.0/24", "country": "Jamaica"}
	]}`))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("a bad entry failed the file: %v %v", err, unknown)
	}
	ov := s.CountryOverrides()
	if len(ov) != 2 || ov[0].Country != "DO" || ov[1].Country != "JM" {
		t.Fatalf("parsed overrides %+v, want DO and JM", ov)
	}
	if cc, ok := ov.Lookup("203.0.113.9"); !ok || cc != "DO" {
		t.Fatalf("lookup = %q %v", cc, ok)
	}
	if s, _, err := Parse([]byte(`{"geoOverrides": null}`)); err != nil || s.GeoOverrides == nil || len(s.CountryOverrides()) != 0 {
		t.Fatalf("null: %+v %v", s, err)
	}
	if _, _, err := Parse([]byte(`{"geoOverrides": {"cidr": "203.0.113.0/24"}}`)); err == nil {
		t.Fatal("an object instead of a list was accepted")
	}
}

func TestStoreReloadsPingSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lobby.json")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, `{"lastMileProbes": ["stun.example.com:3478"], "geoOverrides": [{"cidr": "203.0.113.0/24", "country": "DO"}]}`)
	st.Reload()
	if got := st.Get(); len(got.LastMileProbes) != 1 || got.LastMileProbes[0] != "stun.example.com:3478" ||
		len(got.CountryOverrides()) != 1 {
		t.Fatalf("after reload: %+v", got)
	}
	// a bad probe keeps the previous settings, overrides included
	write(t, path, `{"lastMileProbes": ["nope"], "geoOverrides": []}`)
	st.Reload()
	if len(st.Get().CountryOverrides()) != 1 {
		t.Fatal("an invalid file replaced the overrides")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	st.Reload()
	if got := st.Get(); len(got.CountryOverrides()) != 0 || got.LastMileProbes[0] != DefaultLastMileProbe {
		t.Fatalf("after delete: %+v", got)
	}
}

func TestAdminLoginSettings(t *testing.T) {
	d := Defaults()
	if n, ban := d.AdminLoginPolicy(); n != 5 || ban != 0 {
		t.Fatalf("default login policy = %d, %v", n, ban)
	}
	s, unknown, err := Parse([]byte(`{"adminLoginMaxFailures": 10, "adminLoginBanSeconds": 3600}`))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("Parse: %v %v", err, unknown)
	}
	if n, ban := s.AdminLoginPolicy(); n != 10 || ban != time.Hour {
		t.Fatalf("parsed = %d %v", n, ban)
	}
	for _, data := range []string{
		`{"adminLoginMaxFailures": 0}`,
		`{"adminLoginMaxFailures": 1001}`,
		`{"adminLoginBanSeconds": -1}`,
	} {
		if _, _, err := Parse([]byte(data)); err == nil {
			t.Errorf("Parse(%s) succeeded, want error", data)
		}
	}
}
