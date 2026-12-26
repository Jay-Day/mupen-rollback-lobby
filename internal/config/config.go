// Package config holds the lobby settings an operator can change while the
// server runs. They live in a JSON file (RMGK_CONFIG_PATH, default lobby.json)
// that the server re-reads whenever it changes, so raising the minimum client
// version or retuning live replays needs neither a rebuild nor a restart.
// Keys left out of the file keep their defaults.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/geo"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/ratelimit"
)

// Settings is one complete set of lobby options. Treat a *Settings as
// read-only: a reload swaps in a new value instead of changing the old one.
type Settings struct {
	// Oldest RMG-K release allowed to log in, e.g. "0.9.13b". Development
	// builds (vdev-*) are always allowed.
	MinClientVersion string `json:"minClientVersion"`
	// Shown to clients older than MinClientVersion. Empty uses a message that
	// names the required version.
	OutdatedClientMessage string `json:"outdatedClientMessage"`

	// How often a live replay broadcaster uploads a savestate keyframe. Late
	// viewers start from the latest one, so a shorter interval means less
	// fast-forward for them and more upload for the broadcaster. Clients get
	// it in MATCH_BEGIN, so a change applies from the next match.
	LiveReplayKeyframeSeconds int `json:"liveReplayKeyframeSeconds"`
	// Take keyframes when viewers join instead of on a timer. A viewer joining
	// when the cached keyframe is older than LiveReplayKeyframeSeconds waits
	// while the broadcaster takes a new one, and everyone joining in the next
	// LiveReplayKeyframeSeconds is served that one; in a match's first
	// interval, viewers replay from frame 0 instead. Saves the broadcaster's
	// upload while nobody joins. Clients get it in MATCH_BEGIN, so turning it
	// on or off applies from the next match; the age limit is read at each join.
	LiveReplayKeyframeOnDemand bool `json:"liveReplayKeyframeOnDemand"`

	// Time between a quick match pairing and its auto-start, for both
	// clients to measure ping and publish their rollback settings.
	QuickMatchWarmupSeconds int `json:"quickMatchWarmupSeconds"`

	// Whether room hosts may turn players away by connection type (wired
	// only: no Wi-Fi or cellular) and by ping (a maximum ping to the host).
	// While one is off, hosts can't set it, and rooms show it unset and take
	// everyone it would have turned away; a room that had it keeps it for
	// when it's back on, unless its host changes the room's limits meanwhile.
	// Clients hear the values in HELLO_OK and, when they change, in
	// JOIN_LIMITS_ALLOWED.
	AllowRoomWiredOnly bool `json:"allowRoomWiredOnly"`
	AllowRoomMaxPing   bool `json:"allowRoomMaxPing"`

	// Whether a match's players share its live replay's spectator chat:
	// they read what the viewers write and can answer. Off, the viewers chat
	// among themselves and a player's line to them goes nowhere, whatever
	// the clients say. Read for each line, so a reload applies mid-match.
	// Clients hear it in HELLO_OK (spectatorChat, left out while off) and,
	// when it changes, in SPECTATOR_CHAT_FOR_PLAYERS. Turning it on leaves out
	// connections that logged in while it was off and can't hear that.
	SpectatorChatForPlayers bool `json:"spectatorChatForPlayers"`

	// Game settings presets ("rulesets") the lobby offers on top of the
	// clients' game options packs, each from and until when it says, and the
	// packs' presets it takes out (rulesets.go). Clients hear the ones offered
	// right now in GAME_RULESETS, again whenever that changes.
	Rulesets       []Ruleset                    `json:"rulesets"`
	HiddenRulesets []protocol.HiddenGameRuleset `json:"hiddenRulesets"`

	// Idle rooms and matches (idle.go): a running match whose PCs have all
	// reported no controller input for MatchIdleMinutes closes with its room,
	// as long as every PC in it can report input; a room nobody is playing in
	// closes after RoomIdleMinutes with nothing done in it; and no match runs
	// longer than MatchMaxMinutes. 0, the default, turns a rule off. The room's members are
	// warned IdleWarningSeconds before (never more than half the shortest
	// limit that's on). Read at each check, so a reload applies to rooms that
	// are already waiting.
	MatchIdleMinutes   int `json:"matchIdleMinutes"`
	RoomIdleMinutes    int `json:"roomIdleMinutes"`
	MatchMaxMinutes    int `json:"matchMaxMinutes"`
	IdleWarningSeconds int `json:"idleWarningSeconds"`

	// Per-IP connect limits: more than ConnectAttempts within
	// ConnectWindowSeconds bans the IP for ConnectBanSeconds, and one IP may
	// hold at most MaxConnectionsPerIP connections at once.
	ConnectAttempts      int `json:"connectAttempts"`
	ConnectWindowSeconds int `json:"connectWindowSeconds"`
	ConnectBanSeconds    int `json:"connectBanSeconds"`
	MaxConnectionsPerIP  int `json:"maxConnectionsPerIP"`

	// Per-IP limits on the lobby requests that reach every connected player
	// (or cost the server bulk data): one IP may make each kind *Limit times
	// per *WindowSeconds; 0 lifts that limit. See README "Rate limits".
	RoomCreateLimit          int `json:"roomCreateLimit"`
	RoomCreateWindowSeconds  int `json:"roomCreateWindowSeconds"`
	MatchStartLimit          int `json:"matchStartLimit"`
	MatchStartWindowSeconds  int `json:"matchStartWindowSeconds"`
	RoomJoinLimit            int `json:"roomJoinLimit"`
	RoomJoinWindowSeconds    int `json:"roomJoinWindowSeconds"`
	SpectateLimit            int `json:"spectateLimit"`
	SpectateWindowSeconds    int `json:"spectateWindowSeconds"`
	RoomUpdateLimit          int `json:"roomUpdateLimit"`
	RoomUpdateWindowSeconds  int `json:"roomUpdateWindowSeconds"`
	LobbyUpdateLimit         int `json:"lobbyUpdateLimit"`
	LobbyUpdateWindowSeconds int `json:"lobbyUpdateWindowSeconds"`
	PingReportLimit          int `json:"pingReportLimit"`
	PingReportWindowSeconds  int `json:"pingReportWindowSeconds"`

	// Every refused request is a strike: AbuseBanStrikes of them within
	// AbuseBanWindowSeconds ban the IP for AbuseBanSeconds (0 strikes turns
	// the automatic ban off). The moderators' Rate limits report keeps an IP
	// for AbuseReportDays after its last refused request.
	AbuseBanStrikes       int `json:"abuseBanStrikes"`
	AbuseBanWindowSeconds int `json:"abuseBanWindowSeconds"`
	AbuseBanSeconds       int `json:"abuseBanSeconds"`
	AbuseReportDays       int `json:"abuseReportDays"`

	// The full room list goes to every player at most once per this many
	// milliseconds; changes in between go out together, once, at the end of
	// the interval. 0 sends a list for every change.
	RoomListMinIntervalMs int `json:"roomListMinIntervalMs"`

	// AdminLoginMaxFailures wrong moderator passwords in a row from one IP
	// (the desktop client's /login) ban it for
	// AdminLoginBanSeconds; 0 seconds is permanent. Loopback is locked out
	// for 15 minutes instead of banned.
	AdminLoginMaxFailures int `json:"adminLoginMaxFailures"`
	AdminLoginBanSeconds  int `json:"adminLoginBanSeconds"`

	// Refuse connections from AWS address space (Amazon's published
	// ip-ranges.json, refreshed by the server). Players don't connect from
	// cloud servers; scripted floods do.
	BlockAWS bool `json:"blockAWS"`

	// STUN endpoints ("host:port") that clients time to learn their own
	// access latency (their "last mile"), sent in HELLO_OK. Anycast endpoints
	// answer from the nearest site, so the round trip is about the player's
	// own line, wherever their opponent is. Empty turns the feature off.
	LastMileProbes []string `json:"lastMileProbes"`

	// Networks the IP database places in the wrong country, pinned to the
	// right one. Consulted before the database at login. Entries that don't
	// parse are logged and skipped.
	GeoOverrides []GeoOverride `json:"geoOverrides"`

	minClient    ReleaseVersion
	actionLimits ratelimit.ActionLimits // built from the keys above; read only
	geoOverrides geo.Overrides          // GeoOverrides, parsed; read only
}

// GeoOverride is one geoOverrides entry: addresses in CIDR (IPv4 or IPv6)
// count as being in Country (ISO 3166-1 alpha-2).
type GeoOverride struct {
	CIDR    string `json:"cidr"`
	Country string `json:"country"`
}

// Bounds for the request limits.
const (
	MaxActionLimit           = 1000 // the limiter keeps at most this many requests per window
	MaxActionWindowSeconds   = 3600
	MaxAbuseBanStrikes       = 1000
	MaxAbuseBanWindowSeconds = 24 * 3600
	MaxAbuseBanSeconds       = 30 * 24 * 3600
	MaxAbuseReportDays       = 365
	MaxRoomListMinIntervalMs = 5000
)

// Bounds for the keyframe interval. Clients clamp to the same range.
const (
	MinLiveReplayKeyframeSeconds = 10
	MaxLiveReplayKeyframeSeconds = 600
)

// Bounds for the moderator login guard.
const (
	MaxAdminLoginMaxFailures = 1000
	MaxAdminLoginBanSeconds  = 10 * 365 * 24 * 3600 // about 10 years; 0 is permanent
)

// Bounds for the ping estimate inputs.
const (
	MaxLastMileProbes      = 8
	MaxLastMileProbeLength = 253 + len(":65535") // a DNS name and a port
	MaxGeoOverrides        = 1000
)

// DefaultLastMileProbe is Cloudflare's anycast STUN service.
const DefaultLastMileProbe = "stun.cloudflare.com:3478"

// Defaults returns the settings used when the file is missing.
func Defaults() *Settings {
	limits := ratelimit.DefaultLimits()
	actions := ratelimit.DefaultActionLimits()
	count := func(k ratelimit.ActionKind) int { return actions.Rates[k].Count }
	window := func(k ratelimit.ActionKind) int { return int(actions.Rates[k].Window / time.Second) }
	s := &Settings{
		MinClientVersion:          "0.9.13b",
		LiveReplayKeyframeSeconds: 30,
		QuickMatchWarmupSeconds:   5,
		AllowRoomWiredOnly:        true,
		AllowRoomMaxPing:          true,
		SpectatorChatForPlayers:   true,
		MatchIdleMinutes:          0,
		RoomIdleMinutes:           0,
		MatchMaxMinutes:           0,
		IdleWarningSeconds:        120,
		ConnectAttempts:           limits.Attempts,
		ConnectWindowSeconds:      int(limits.Window / time.Second),
		ConnectBanSeconds:         int(limits.BanDuration / time.Second),
		MaxConnectionsPerIP:       limits.MaxConcurrent,
		RoomCreateLimit:           count(ratelimit.ActionRoomCreate),
		RoomCreateWindowSeconds:   window(ratelimit.ActionRoomCreate),
		MatchStartLimit:           count(ratelimit.ActionMatchStart),
		MatchStartWindowSeconds:   window(ratelimit.ActionMatchStart),
		RoomJoinLimit:             count(ratelimit.ActionRoomJoin),
		RoomJoinWindowSeconds:     window(ratelimit.ActionRoomJoin),
		SpectateLimit:             count(ratelimit.ActionSpectate),
		SpectateWindowSeconds:     window(ratelimit.ActionSpectate),
		RoomUpdateLimit:           count(ratelimit.ActionRoomUpdate),
		RoomUpdateWindowSeconds:   window(ratelimit.ActionRoomUpdate),
		LobbyUpdateLimit:          count(ratelimit.ActionLobbyUpdate),
		LobbyUpdateWindowSeconds:  window(ratelimit.ActionLobbyUpdate),
		PingReportLimit:           count(ratelimit.ActionPingReport),
		PingReportWindowSeconds:   window(ratelimit.ActionPingReport),
		AbuseBanStrikes:           actions.BanStrikes,
		AbuseBanWindowSeconds:     int(actions.BanWindow / time.Second),
		AbuseBanSeconds:           int(actions.BanDuration / time.Second),
		AbuseReportDays:           int(actions.ReportTTL / (24 * time.Hour)),
		RoomListMinIntervalMs:     250,
		AdminLoginMaxFailures:     5,
		AdminLoginBanSeconds:      0,
		BlockAWS:                  true,
		LastMileProbes:            []string{DefaultLastMileProbe},
		GeoOverrides:              []GeoOverride{},
	}
	s.minClient, _ = ParseReleaseVersion(s.MinClientVersion)
	s.actionLimits = s.buildActionLimits()
	return s
}

// buildActionLimits turns the request-limit keys into the limiter's form.
func (s *Settings) buildActionLimits() ratelimit.ActionLimits {
	rate := func(count, windowSeconds int) ratelimit.Rate {
		return ratelimit.Rate{Count: count, Window: time.Duration(windowSeconds) * time.Second}
	}
	return ratelimit.ActionLimits{
		Rates: map[ratelimit.ActionKind]ratelimit.Rate{
			ratelimit.ActionRoomCreate:  rate(s.RoomCreateLimit, s.RoomCreateWindowSeconds),
			ratelimit.ActionMatchStart:  rate(s.MatchStartLimit, s.MatchStartWindowSeconds),
			ratelimit.ActionRoomJoin:    rate(s.RoomJoinLimit, s.RoomJoinWindowSeconds),
			ratelimit.ActionSpectate:    rate(s.SpectateLimit, s.SpectateWindowSeconds),
			ratelimit.ActionRoomUpdate:  rate(s.RoomUpdateLimit, s.RoomUpdateWindowSeconds),
			ratelimit.ActionLobbyUpdate: rate(s.LobbyUpdateLimit, s.LobbyUpdateWindowSeconds),
			ratelimit.ActionPingReport:  rate(s.PingReportLimit, s.PingReportWindowSeconds),
		},
		BanStrikes:  s.AbuseBanStrikes,
		BanWindow:   time.Duration(s.AbuseBanWindowSeconds) * time.Second,
		BanDuration: time.Duration(s.AbuseBanSeconds) * time.Second,
		ReportTTL:   time.Duration(s.AbuseReportDays) * 24 * time.Hour,
		MaxIPs:      ratelimit.DefaultActionMaxIPs,
	}
}

var defaults = Defaults()

// Parse reads settings from JSON on top of the defaults. Unknown keys don't
// fail the load (an older server can read a newer file) but are returned so
// the caller can log them, since they're usually typos.
func Parse(data []byte) (*Settings, []string, error) {
	s := Defaults()
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, s); err != nil {
			return nil, nil, err
		}
	}
	if err := s.validate(); err != nil {
		return nil, nil, err
	}
	unknown, err := unknownKeys(data)
	if err != nil {
		return nil, nil, err
	}
	return s, unknown, nil
}

func (s *Settings) validate() error {
	v, ok := ParseReleaseVersion(s.MinClientVersion)
	if !ok {
		return fmt.Errorf("minClientVersion %q is not a release version like 0.9.13b", s.MinClientVersion)
	}
	s.minClient = v
	if s.LiveReplayKeyframeSeconds < MinLiveReplayKeyframeSeconds ||
		s.LiveReplayKeyframeSeconds > MaxLiveReplayKeyframeSeconds {
		return fmt.Errorf("liveReplayKeyframeSeconds must be %d-%d, got %d",
			MinLiveReplayKeyframeSeconds, MaxLiveReplayKeyframeSeconds, s.LiveReplayKeyframeSeconds)
	}
	if s.QuickMatchWarmupSeconds < 2 || s.QuickMatchWarmupSeconds > 60 {
		return fmt.Errorf("quickMatchWarmupSeconds must be 2-60, got %d", s.QuickMatchWarmupSeconds)
	}
	for _, f := range []struct {
		name  string
		value int
	}{
		{"connectAttempts", s.ConnectAttempts},
		{"connectWindowSeconds", s.ConnectWindowSeconds},
		{"connectBanSeconds", s.ConnectBanSeconds},
		{"maxConnectionsPerIP", s.MaxConnectionsPerIP},
	} {
		if f.value < 1 {
			return fmt.Errorf("%s must be at least 1, got %d", f.name, f.value)
		}
	}
	for _, f := range []struct {
		name     string
		value    int
		min, max int
		unit     string
	}{
		{"roomCreateLimit", s.RoomCreateLimit, 0, MaxActionLimit, " (0 lifts the limit)"},
		{"matchStartLimit", s.MatchStartLimit, 0, MaxActionLimit, " (0 lifts the limit)"},
		{"roomJoinLimit", s.RoomJoinLimit, 0, MaxActionLimit, " (0 lifts the limit)"},
		{"spectateLimit", s.SpectateLimit, 0, MaxActionLimit, " (0 lifts the limit)"},
		{"roomUpdateLimit", s.RoomUpdateLimit, 0, MaxActionLimit, " (0 lifts the limit)"},
		{"lobbyUpdateLimit", s.LobbyUpdateLimit, 0, MaxActionLimit, " (0 lifts the limit)"},
		{"pingReportLimit", s.PingReportLimit, 0, MaxActionLimit, " (0 lifts the limit)"},
		{"roomCreateWindowSeconds", s.RoomCreateWindowSeconds, 1, MaxActionWindowSeconds, ""},
		{"matchStartWindowSeconds", s.MatchStartWindowSeconds, 1, MaxActionWindowSeconds, ""},
		{"roomJoinWindowSeconds", s.RoomJoinWindowSeconds, 1, MaxActionWindowSeconds, ""},
		{"spectateWindowSeconds", s.SpectateWindowSeconds, 1, MaxActionWindowSeconds, ""},
		{"roomUpdateWindowSeconds", s.RoomUpdateWindowSeconds, 1, MaxActionWindowSeconds, ""},
		{"lobbyUpdateWindowSeconds", s.LobbyUpdateWindowSeconds, 1, MaxActionWindowSeconds, ""},
		{"pingReportWindowSeconds", s.PingReportWindowSeconds, 1, MaxActionWindowSeconds, ""},
		{"abuseBanStrikes", s.AbuseBanStrikes, 0, MaxAbuseBanStrikes, " (0 turns the automatic ban off)"},
		{"abuseBanWindowSeconds", s.AbuseBanWindowSeconds, 1, MaxAbuseBanWindowSeconds, ""},
		// at least 1: a ban without a duration would be permanent
		{"abuseBanSeconds", s.AbuseBanSeconds, 1, MaxAbuseBanSeconds, ""},
		{"abuseReportDays", s.AbuseReportDays, 1, MaxAbuseReportDays, ""},
		{"roomListMinIntervalMs", s.RoomListMinIntervalMs, 0, MaxRoomListMinIntervalMs, " (0 sends every change at once)"},
	} {
		if f.value < f.min || f.value > f.max {
			return fmt.Errorf("%s must be %d-%d%s, got %d", f.name, f.min, f.max, f.unit, f.value)
		}
	}
	s.actionLimits = s.buildActionLimits()
	for _, f := range []struct {
		name     string
		value    int
		min, max int
		unit     string
	}{
		{"adminLoginMaxFailures", s.AdminLoginMaxFailures, 1, MaxAdminLoginMaxFailures, ""},
		{"adminLoginBanSeconds", s.AdminLoginBanSeconds, 0, MaxAdminLoginBanSeconds, " (0 bans for good)"},
	} {
		if f.value < f.min || f.value > f.max {
			return fmt.Errorf("%s must be %d-%d%s, got %d", f.name, f.min, f.max, f.unit, f.value)
		}
	}
	if err := s.validateLastMileProbes(); err != nil {
		return err
	}
	if err := s.validateIdle(); err != nil {
		return err
	}
	if err := s.validateRulesets(); err != nil {
		return err
	}
	// Last: it logs the entries it skips, which only matters for a file that applies.
	s.parseGeoOverrides()
	return nil
}

// validateLastMileProbes checks each lastMileProbes entry is a host:port a
// client can send a STUN request to. null and [] both turn the feature off.
func (s *Settings) validateLastMileProbes() error {
	if s.LastMileProbes == nil {
		s.LastMileProbes = []string{}
	}
	if len(s.LastMileProbes) > MaxLastMileProbes {
		return fmt.Errorf("lastMileProbes takes at most %d entries, got %d", MaxLastMileProbes, len(s.LastMileProbes))
	}
	for i, raw := range s.LastMileProbes {
		probe := strings.TrimSpace(raw)
		if err := checkHostPort(probe); err != nil {
			return fmt.Errorf("lastMileProbes entry %q: %v", raw, err)
		}
		s.LastMileProbes[i] = probe
	}
	return nil
}

// checkHostPort accepts "name:port", "1.2.3.4:port" and "[v6]:port".
func checkHostPort(hp string) error {
	if len(hp) > MaxLastMileProbeLength {
		return errors.New("too long")
	}
	host, port, err := net.SplitHostPort(hp)
	if err != nil {
		return errors.New("not a host:port like stun.example.com:3478")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return errors.New("port must be 1-65535")
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	if host == "" || strings.HasPrefix(host, ".") || strings.HasPrefix(host, "-") || strings.Contains(host, "..") {
		return errors.New("not a host name")
	}
	for _, r := range host {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return errors.New("not a host name")
		}
	}
	return nil
}

// parseGeoOverrides parses geoOverrides. An entry that doesn't parse is
// logged and skipped rather than failing the file: the rest still apply.
func (s *Settings) parseGeoOverrides() {
	if s.GeoOverrides == nil {
		s.GeoOverrides = []GeoOverride{}
	}
	s.geoOverrides = nil
	for i, entry := range s.GeoOverrides {
		if i >= MaxGeoOverrides {
			slog.Warn("lobby config: geoOverrides has too many entries; ignoring the rest",
				"max", MaxGeoOverrides, "entries", len(s.GeoOverrides))
			break
		}
		ov, err := geo.ParseOverride(entry.CIDR, entry.Country)
		if err != nil {
			slog.Warn("lobby config: skipping a geoOverrides entry", "cidr", entry.CIDR, "country", entry.Country, "err", err)
			continue
		}
		s.geoOverrides = append(s.geoOverrides, ov)
	}
}

// AdminLoginPolicy is adminLoginMaxFailures and adminLoginBanSeconds: how
// many failures ban an IP, and for how long (0: permanent).
func (s *Settings) AdminLoginPolicy() (maxFailures int, ban time.Duration) {
	return s.AdminLoginMaxFailures, time.Duration(s.AdminLoginBanSeconds) * time.Second
}

// unknownKeys lists the top-level keys in data that Settings doesn't have.
func unknownKeys(data []byte) ([]string, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var given, known map[string]json.RawMessage
	if err := json.Unmarshal(data, &given); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(defaults)
	_ = json.Unmarshal(b, &known)
	var unknown []string
	for k := range given {
		if _, ok := known[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	return unknown, nil
}

// MinClient is MinClientVersion, parsed.
func (s *Settings) MinClient() ReleaseVersion { return s.minClient }

// OutdatedMessage is the HELLO_FAIL text for clients below MinClientVersion.
func (s *Settings) OutdatedMessage() string {
	if s.OutdatedClientMessage != "" {
		return s.OutdatedClientMessage
	}
	return fmt.Sprintf("Your RMG-K is out of date. Go to the Help menu and run Check For Updates or download version %s or newer.",
		s.MinClientVersion)
}

func (s *Settings) QuickMatchWarmup() time.Duration {
	return time.Duration(s.QuickMatchWarmupSeconds) * time.Second
}

func (s *Settings) ConnectLimits() ratelimit.Limits {
	return ratelimit.Limits{
		Attempts:      s.ConnectAttempts,
		Window:        time.Duration(s.ConnectWindowSeconds) * time.Second,
		BanDuration:   time.Duration(s.ConnectBanSeconds) * time.Second,
		MaxConcurrent: s.MaxConnectionsPerIP,
	}
}

// ActionLimits are the per-IP request limits, for ratelimit.ActionLimiter.
// The same value (and map) comes back on every call; treat it as read only.
func (s *Settings) ActionLimits() ratelimit.ActionLimits { return s.actionLimits }

// RoomListMinInterval is roomListMinIntervalMs (0: every change goes out).
func (s *Settings) RoomListMinInterval() time.Duration {
	return time.Duration(s.RoomListMinIntervalMs) * time.Millisecond
}

// CountryOverrides is geoOverrides, parsed, without the entries that didn't
// parse. The same value comes back on every call; treat it as read only.
func (s *Settings) CountryOverrides() geo.Overrides { return s.geoOverrides }

// Store holds the current settings and reloads them from their file.
type Store struct {
	path string
	cur  atomic.Pointer[Settings]

	hooksMu sync.Mutex
	hooks   []func(old, cur *Settings) // see OnChange
}

// Open loads the settings file. A missing file gives the defaults; an
// unreadable or invalid one is an error, so a bad edit stops the server at
// startup instead of running it on settings nobody chose.
func Open(path string) (*Store, error) {
	s, unknown, err := load(path)
	if err != nil {
		return nil, err
	}
	logUnknown(path, unknown)
	st := &Store{path: path}
	st.cur.Store(s)
	return st, nil
}

// Get returns the current settings. A nil Store returns the defaults, so code
// and tests that never configure one keep the built-in behaviour.
func (st *Store) Get() *Settings {
	if st == nil {
		return defaults
	}
	return st.cur.Load()
}

// Reload re-reads the file. An invalid file is logged and the previous
// settings stay in effect; a deleted one restores the defaults.
func (st *Store) Reload() {
	s, unknown, err := load(st.path)
	if err != nil {
		slog.Error("lobby config reload failed; keeping previous settings", "path", st.path, "err", err)
		return
	}
	logUnknown(st.path, unknown)
	old := st.cur.Swap(s)
	changes := diff(old, s)
	if len(changes) == 0 {
		slog.Info("lobby config reloaded; no changes", "path", st.path)
		return
	}
	slog.Info("lobby config reloaded", append([]any{"path", st.path}, changes...)...)
	st.hooksMu.Lock()
	hooks := slices.Clone(st.hooks)
	st.hooksMu.Unlock()
	for _, fn := range hooks {
		fn(old, s)
	}
}

// OnChange has fn called after each reload that changes any setting, with
// the settings before and after it. fn runs on the goroutine that reloaded
// (the file watcher's, one reload at a time), once Get returns the new
// settings. A nil Store never reloads, so it ignores fn.
func (st *Store) OnChange(fn func(old, cur *Settings)) {
	if st == nil {
		return
	}
	st.hooksMu.Lock()
	defer st.hooksMu.Unlock()
	st.hooks = append(st.hooks, fn)
}

func load(path string) (*Settings, []string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Defaults(), nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return Parse(data)
}

func logUnknown(path string, unknown []string) {
	if len(unknown) > 0 {
		slog.Warn("lobby config has unknown keys; ignoring them", "path", path, "keys", unknown)
	}
}

// diff returns slog key/value pairs, "key", "new (was old)", for each setting
// that differs between a and b.
func diff(a, b *Settings) []any {
	var am, bm map[string]any
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	_ = json.Unmarshal(ab, &am)
	_ = json.Unmarshal(bb, &bm)
	keys := make([]string, 0, len(bm))
	for k := range bm {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []any
	for _, k := range keys {
		if was, now := logValue(am[k]), logValue(bm[k]); was != now {
			// Rulesets by name only: all of them would fill pages.
			if k == "rulesets" {
				was, now = rulesetNames(a), rulesetNames(b)
				if was == now {
					now += " edited"
				}
			}
			out = append(out, k, now+" (was "+was+")")
		}
	}
	return out
}

// rulesetNames lists s's rulesets as game/id, for the reload log line.
func rulesetNames(s *Settings) string {
	names := make([]string, 0, len(s.Rulesets))
	for _, r := range s.Rulesets {
		names = append(names, r.Game+"/"+r.ID)
	}
	return "[" + strings.Join(names, " ") + "]"
}

// logValue renders one setting for the reload log line: lists as JSON
// (["203.0.113.7","10.0.0.0/8"], [] when empty), everything else as is.
func logValue(v any) string {
	switch v.(type) {
	case []any, map[string]any:
		b, _ := json.Marshal(v)
		return string(b)
	}
	return fmt.Sprint(v)
}
