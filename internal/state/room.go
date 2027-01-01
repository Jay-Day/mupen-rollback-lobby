package state

import (
	"slices"
	"strings"

	"github.com/jay-day/rmgk-lobby/internal/usernames"
	"sync"
	"time"
)

type Visibility string

const (
	VisibilityPublic     Visibility = "public"
	VisibilityInviteOnly Visibility = "invite_only"
)

type RoomState string

const (
	RoomStateWaiting  RoomState = "waiting"
	RoomStateStarting RoomState = "starting"
	RoomStateInGame   RoomState = "in_game"
	RoomStateFinished RoomState = "finished"
)

// Room is a Kaillera-style lobby room.
// Mutate via helper methods or hold mu directly.
type Room struct {
	mu sync.RWMutex

	ID   uint64
	Name string // the host can change it: read it with GetName once the room is listed
	Host *User

	RomName   string
	RomMD5    string
	RomRegion string

	MaxPlayers int
	Delay      int // legacy host delay; current values live on RoomSeat
	Prediction int // host-controlled, room-wide rollback prediction window
	// Pacing is the time-sync model (0 = aggressive/symmetric default,
	// 1 = smooth/asymmetric). Host-set; broadcast so every seat runs the same
	// model. No Auto concept — it's a discrete choice, not ping-derived.
	Pacing int
	// Legacy compatibility flags for clients that still render shared settings.
	DelayAuto         bool
	PredictionAuto    bool
	LiveReplayEnabled bool // host's room-wide choice for streaming the next match
	LateJoinEnabled   bool // host's choice: matches can take players mid-game
	Visibility        Visibility
	Password          string
	// QuickMatch rooms are paired by the matchmaker; nobody joins them mid-match.
	QuickMatch bool
	// Private rooms were made for a challenge and hold exactly its players.
	// ROOM_JOIN never gets into them, even into a seat someone left; only an invite
	// from someone inside can fill that seat.
	Private bool
	// SaveData describes the host's pick of starting save for the next match;
	// nil when the match starts blank. The save itself never passes through
	// the server.
	SaveData *SaveDataInfo
	// GameOptions are the per-game options the host turned on for the next
	// match, in the host's order; nil when none are. The server never sees
	// what they do to the game. Replaced whole, never changed in place.
	GameOptions []GameOption
	// GameOptionsPreset names the preset those options make up, when the host
	// picked one; nil otherwise, and always nil without options. Replaced
	// with them.
	GameOptionsPreset *GameOptionPreset
	// Join limits, set by the host: the highest ping to the host a joiner may
	// have (0 takes any), and whether a PC on Wi-Fi may join at all. Players
	// already seated stay when they change.
	MaxPing   int
	WiredOnly bool

	Players    []*RoomSeat
	Spectators []*User

	State     RoomState
	CreatedAt time.Time
	StartedAt time.Time // set when the match goes in-game; zero until then

	kickedUserIDs   map[uint64]struct{} // active connection identity
	kickedUsernames map[string]struct{} // survives reconnects with the same name

	closed bool // the room has dissolved, or is dissolving (MarkClosed)
}

type RoomSeat struct {
	User       *User
	Slot       int
	FrameDelay int
	DelayAuto  bool
}

func (r *Room) Snapshot() (id, hostID uint64, name string, players, max int, st RoomState) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id = r.ID
	if r.Host != nil {
		hostID = r.Host.ID
	}
	name = r.Name
	players = len(r.Players)
	max = r.MaxPlayers
	st = r.State
	return
}

func (r *Room) AddPlayer(u *User) error {
	return r.AddPlayers([]*User{u})
}

// AddPlayers seats users together or not at all, so a PC's local players never
// end up split across a room's last free seat.
func (r *Room) AddPlayers(users []*User) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	free := r.MaxPlayers - len(r.Players)
	if free <= 0 {
		return ErrRoomFull
	}
	if len(users) > free {
		return ErrNotEnoughSeats
	}
	// Pick the lowest free slot in [1..MaxPlayers] so leavers' slots get
	// reused without shifting the surviving players' slot numbers. Slot
	// stability matters because GekkoNet keys actors by slot at MATCH_BEGIN,
	// and clients render seat rows by slot.
	used := make(map[int]bool, len(r.Players)+len(users))
	for _, seat := range r.Players {
		used[seat.Slot] = true
	}
	for _, u := range users {
		slot := 0
		for s := 1; s <= r.MaxPlayers; s++ {
			if !used[s] {
				slot = s
				break
			}
		}
		used[slot] = true
		r.Players = append(r.Players, &RoomSeat{
			User:       u,
			Slot:       slot,
			FrameDelay: r.Delay,
			DelayAuto:  r.DelayAuto,
		})
	}
	return nil
}

// SetPlayerDelay updates one seated player's independently chosen input delay.
// Callers validate range and room state; false means the user was not seated or
// the published value was unchanged.
func (r *Room) SetPlayerDelay(userID uint64, delay int, delayAuto bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, seat := range r.Players {
		if seat.User == nil || seat.User.ID != userID {
			continue
		}
		if seat.FrameDelay == delay && seat.DelayAuto == delayAuto {
			return false
		}
		seat.FrameDelay = delay
		seat.DelayAuto = delayAuto
		return true
	}
	return false
}

func (r *Room) RemovePlayer(userID uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, seat := range r.Players {
		if seat.User != nil && seat.User.ID == userID {
			r.Players = append(r.Players[:i], r.Players[i+1:]...)
			return true
		}
	}
	return false
}

func (r *Room) SetState(s RoomState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.State = s
}

// SetPrediction updates the host-controlled room prediction window. Callers
// enforce host ownership, range, and waiting-room state.
func (r *Room) SetPrediction(prediction int, predictionAuto bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Prediction == prediction && r.PredictionAuto == predictionAuto {
		return false
	}
	r.Prediction = prediction
	r.PredictionAuto = predictionAuto
	return true
}

// SetRollbackSettings updates the legacy shared settings message. Delay is
// mirrored only for older clients; prediction and pacing remain room-wide.
func (r *Room) SetRollbackSettings(delay, prediction, pacing int, delayAuto, predictionAuto bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Delay = delay
	r.Prediction = prediction
	r.Pacing = pacing
	r.DelayAuto = delayAuto
	r.PredictionAuto = predictionAuto
}

// GetName returns the room's name, which SetName may be changing on another
// connection's goroutine.
func (r *Room) GetName() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.Name
}

// SetName renames the room and reports whether the name changed. The caller
// is responsible for host checks and for cleaning the name.
func (r *Room) SetName(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Name == name {
		return false
	}
	r.Name = name
	return true
}

// SetLiveReplayEnabled updates the host's room-wide streaming choice and
// reports whether it changed. The caller is responsible for host/state checks.
func (r *Room) SetLiveReplayEnabled(enabled bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.LiveReplayEnabled == enabled {
		return false
	}
	r.LiveReplayEnabled = enabled
	return true
}

// SetLateJoinEnabled updates the host's late join choice and reports whether
// it changed. The caller is responsible for host/state checks.
func (r *Room) SetLateJoinEnabled(enabled bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.LateJoinEnabled == enabled {
		return false
	}
	r.LateJoinEnabled = enabled
	return true
}

// LateJoinOn reports the host's late join choice, which can change while a
// match runs.
func (r *Room) LateJoinOn() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.LateJoinEnabled
}

// JoinLimits returns the room's maximum ping (0 for any) and whether it's
// wired only.
func (r *Room) JoinLimits() (maxPing int, wiredOnly bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.MaxPing, r.WiredOnly
}

// SetJoinLimits updates who may join and reports whether it changed. The
// caller is responsible for host checks and for clamping maxPing.
func (r *Room) SetJoinLimits(maxPing int, wiredOnly bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.MaxPing == maxPing && r.WiredOnly == wiredOnly {
		return false
	}
	r.MaxPing = maxPing
	r.WiredOnly = wiredOnly
	return true
}

// SaveDataInfo is what the room is told about the host's starting save.
type SaveDataInfo struct {
	Label string
	Kinds []string
	Bytes int
	Hash  string
}

// SetSaveData updates the host's save data choice (nil turns it off) and
// reports whether it changed. The caller is responsible for host/state checks.
func (r *Room) SetSaveData(info *SaveDataInfo) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if saveDataEqual(r.SaveData, info) {
		return false
	}
	r.SaveData = info
	return true
}

func saveDataEqual(a, b *SaveDataInfo) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Label != b.Label || a.Bytes != b.Bytes || a.Hash != b.Hash || len(a.Kinds) != len(b.Kinds) {
		return false
	}
	for i := range a.Kinds {
		if a.Kinds[i] != b.Kinds[i] {
			return false
		}
	}
	return true
}

// GameOption is one of the host's game options: an opaque id and the label
// players are shown.
type GameOption struct {
	ID    string
	Label string
	// Param is the host's choice for an option that takes one (a custom
	// stage list's share code), or empty.
	Param string
	// ParamPresetID and ParamPresetLabel name Param when the host's pick
	// has a name (a ready-made or saved stage list), else both are empty.
	ParamPresetID    string
	ParamPresetLabel string
}

// GameOptionPreset is the preset the host's game options make up: an opaque
// id and the label players are shown.
type GameOptionPreset struct {
	ID    string
	Label string
}

// GameOptionList returns the room's game options (nil when none are on). The
// slice is never changed in place, so callers may keep it.
func (r *Room) GameOptionList() []GameOption {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.GameOptions
}

// GameOptionsPresetInfo returns the preset the room's game options make up,
// or nil. The value is never changed in place, so callers may keep it.
func (r *Room) GameOptionsPresetInfo() *GameOptionPreset {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.GameOptionsPreset
}

// SetGameOptions replaces the room's game options (empty turns them all off)
// and the preset they make up (nil for none, and always none without
// options), and reports whether either changed. The caller is responsible for
// host/state checks and validation.
func (r *Room) SetGameOptions(opts []GameOption, preset *GameOptionPreset) bool {
	if len(opts) == 0 {
		opts = nil
		preset = nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	samePreset := (r.GameOptionsPreset == nil && preset == nil) ||
		(r.GameOptionsPreset != nil && preset != nil && *r.GameOptionsPreset == *preset)
	if gameOptionsEqual(r.GameOptions, opts) && samePreset {
		return false
	}
	r.GameOptions = opts
	r.GameOptionsPreset = preset
	return true
}

func gameOptionsEqual(a, b []GameOption) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// SwapSlots exchanges the slot numbers of whoever occupies slotA and slotB. If
// only one slot is occupied, that player simply moves to the other slot.
// Callers should validate host/state/range first; this only mutates under the
// lock. Returns true if a seat actually changed.
func (r *Room) SwapSlots(slotA, slotB int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slotA == slotB {
		return false
	}
	var seatA, seatB *RoomSeat
	for _, seat := range r.Players {
		switch seat.Slot {
		case slotA:
			seatA = seat
		case slotB:
			seatB = seat
		}
	}
	if seatA == nil && seatB == nil {
		return false
	}
	if seatA != nil {
		seatA.Slot = slotB
	}
	if seatB != nil {
		seatB.Slot = slotA
	}
	return true
}

// SetMaxPlayers changes the number of seats and reports whether it changed.
// It refuses fewer seats than players seated, and taking away the seat of
// someone in the running match, whose port the game is using. Anyone else in a
// seat that goes away moves to the lowest free one. The caller checks host,
// state and range.
func (r *Room) SetMaxPlayers(max int) (changed bool, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if max < len(r.Players) {
		return false, false
	}
	if max == r.MaxPlayers {
		return false, true
	}
	used := make(map[int]bool, len(r.Players))
	for _, seat := range r.Players {
		if seat.Slot <= max {
			used[seat.Slot] = true
		} else if seat.User != nil && seat.User.CurrentMatch != nil {
			return false, false
		}
	}
	for _, seat := range r.Players {
		if seat.Slot <= max {
			continue
		}
		for s := 1; s <= max; s++ {
			if !used[s] {
				seat.Slot = s
				used[s] = true
				break
			}
		}
	}
	r.MaxPlayers = max
	return true, true
}

// FreePorts counts the empty seats among the first ports ones: where someone
// new could sit in a match that emulates that many controller ports.
func (r *Room) FreePorts(ports int) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ports = min(ports, r.MaxPlayers)
	free := ports
	for _, seat := range r.Players {
		if seat.Slot <= ports {
			free--
		}
	}
	return free
}

// PlayedIn reports whether someone in a match sits in one of these slots.
func (r *Room) PlayedIn(slots ...int) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, seat := range r.Players {
		if slices.Contains(slots, seat.Slot) && seat.User != nil && seat.User.CurrentMatch != nil {
			return true
		}
	}
	return false
}

// MarkKicked bars a user from rejoining this room. The set belongs to the Room,
// so it disappears automatically only when the room itself is destroyed.
func (r *Room) MarkKicked(userID uint64, username string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kickedUserIDs == nil {
		r.kickedUserIDs = make(map[uint64]struct{})
	}
	if r.kickedUsernames == nil {
		r.kickedUsernames = make(map[string]struct{})
	}
	r.kickedUserIDs[userID] = struct{}{}
	r.kickedUsernames[usernames.Key(strings.TrimSpace(username))] = struct{}{}
}

// WasKicked reports whether a user is barred from this room. Username matching
// keeps the ban effective if the kicked client disconnects and receives a new
// transient user ID before trying to rejoin.
func (r *Room) WasKicked(userID uint64, username string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, kicked := r.kickedUserIDs[userID]; kicked {
		return true
	}
	_, kicked := r.kickedUsernames[usernames.Key(strings.TrimSpace(username))]
	return kicked
}

// MarkStarted stamps the match start time (used for the Ongoing Matches duration).
func (r *Room) MarkStarted() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.StartedAt = time.Now()
}

// StartedAtUnixMs returns the match start time in unix milliseconds, or 0 if the
// match hasn't started.
func (r *Room) StartedAtUnixMs() int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.StartedAt.IsZero() {
		return 0
	}
	return r.StartedAt.UnixMilli()
}

// SeatedUsers returns everyone seated, in seat order, as a copy taken under
// the lock: for goroutines other than the members' own (the hub's checks).
func (r *Room) SeatedUsers() []*User {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*User, 0, len(r.Players))
	for _, seat := range r.Players {
		if seat.User != nil {
			out = append(out, seat.User)
		}
	}
	return out
}

// MarkClosed claims the room's dissolving: true the first time only, so two
// paths that end the room at once (the host leaving, an idle close) can't
// both tell its members.
func (r *Room) MarkClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.closed = true
	return true
}

// PlayerUsernames returns the seated players' usernames in slot order.
func (r *Room) PlayerUsernames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.Players))
	for _, seat := range r.Players {
		if seat.User != nil {
			names = append(names, seat.User.Username)
		}
	}
	return names
}
