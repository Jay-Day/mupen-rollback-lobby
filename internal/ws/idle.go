package ws

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/config"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// Idle rooms and matches. Matches are peer to peer, so the lobby never sees a
// controller: a client that sends HELLO inputActivity reports that its PC had
// real input in the running match (MATCH_ACTIVITY), about once a minute while
// someone plays and once when the match begins on it. Three lobby.json rules
// (config.IdleLimits) close a room for everyone, the way its host leaving
// does (removeUserFromRoom, with ROOM_LEFT reason "idle"):
//
//   - matchIdle: no PC playing the running match has reported input for
//     matchIdleMinutes (joining the match counts as input). Only when every
//     PC in the match can report: one that can't would look idle all along.
//   - matchMax: the running match began matchMaxMinutes ago, input or not.
//     The one rule that reaches matches with PCs that can't report.
//   - roomIdle: nobody has done anything in a room that isn't playing for
//     roomIdleMinutes (noteRoomActivity's callers say what counts).
//
// The room's members are warned first (IDLE_WARNING, or a room chat line for
// clients that can't show it), whoever joins the room or its match later hears
// a warning that still holds (repeatIdleWarning), and the room never closes
// sooner than the warning said. Input clears a matchIdle warning, anything done in the room a
// roomIdle one (IDLE_WARNING_CLEARED); only the match ending clears matchMax.
// A reload that turns a rule off or lengthens it clears its warning too.
//
// Run checks every room (sweepIdle) when the next warning or close is due, at
// least every idleSweepSeconds and right after a reload. The clocks live here,
// under idleTracker.mu: a room's own handlers run on its members' goroutines,
// so a close decided here is checked again, and claimed, under the lock before
// it happens. Input or a match ending that gets there first wins.

const (
	// Who clients that can't show IDLE_WARNING see its room chat line from.
	idleSender = "Lobby"
	// The longest Run waits between checks, and the shortest, in seconds of
	// the hub's idle minute (idleMinute).
	idleSweepSeconds    = 15
	idleSweepMinSeconds = 0.25
	// MATCH_ACTIVITY from one connection counts at most this often.
	matchActivityEvery = time.Second
)

// idleTracker holds every room's idle clocks.
type idleTracker struct {
	mu    sync.Mutex
	rooms map[uint64]*roomIdle
}

func newIdleTracker() *idleTracker { return &idleTracker{rooms: make(map[uint64]*roomIdle)} }

// roomIdle is one room's idle clocks.
type roomIdle struct {
	room *state.Room
	// The last thing done in the room (roomIdle).
	active time.Time
	// The running match the clocks below are for (0: none), when it began
	// (matchMax), and when each PC playing it, by its owner's user id, last
	// reported input or joined it (matchIdle).
	matchID uint64
	began   time.Time
	played  map[uint64]time.Time
	// The warning the members were given ("" for none): its rule, the match
	// it's about, and when the room closes under it.
	warned      string
	warnedMatch uint64
	closeAt     time.Time
	// The room is closing: nothing changes its clocks any more.
	closing bool
}

// idleWarning is a warning the members were given.
type idleWarning struct {
	rule    string
	matchID uint64
}

func (w idleWarning) scope() string {
	if w.rule == protocol.IdleRuleRoomIdle {
		return protocol.IdleScopeRoom
	}
	return protocol.IdleScopeMatch
}

// track returns room's clocks, started at now for a room it hasn't seen.
// Callers hold mu.
func (t *idleTracker) track(room *state.Room, now time.Time) *roomIdle {
	ri := t.rooms[room.ID]
	if ri == nil || ri.room != room {
		ri = &roomIdle{room: room, active: now}
		t.rooms[room.ID] = ri
	}
	return ri
}

// forget drops room's clocks; the room is gone.
func (t *idleTracker) forget(room *state.Room) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if ri := t.rooms[room.ID]; ri != nil && ri.room == room {
		delete(t.rooms, room.ID)
	}
}

func (ri *roomIdle) beginMatch(matchID uint64, now time.Time) {
	ri.matchID, ri.began, ri.played = matchID, now, make(map[uint64]time.Time)
}

// take clears the members' warning and returns it, when its rule is one of
// rules.
func (ri *roomIdle) take(rules ...string) *idleWarning {
	if ri.warned == "" || !slices.Contains(rules, ri.warned) {
		return nil
	}
	w := &idleWarning{rule: ri.warned, matchID: ri.warnedMatch}
	ri.warned, ri.warnedMatch, ri.closeAt = "", 0, time.Time{}
	return w
}

// lastPlayed is the latest input (or join) of the PCs in pcs.
func (ri *roomIdle) lastPlayed(pcs []*state.User) time.Time {
	var last time.Time
	for _, pc := range pcs {
		if t := ri.played[pc.ID]; t.After(last) {
			last = t
		}
	}
	return last
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// matchPCs is the PCs playing match in room: each one's owner, once.
func matchPCs(room *state.Room, match *state.Match) []*state.User {
	var out []*state.User
	for _, u := range room.SeatedUsers() {
		if u.CurrentMatch == match && !slices.Contains(out, u.Primary()) {
			out = append(out, u.Primary())
		}
	}
	return out
}

// idleMembers is room's PCs, each one's owner once: those that show
// IDLE_WARNING, and the rest.
func idleMembers(room *state.Room) (current, old []*state.User) {
	seen := make(map[uint64]bool)
	for _, u := range room.SeatedUsers() {
		pc := u.Primary()
		if seen[pc.ID] {
			continue
		}
		seen[pc.ID] = true
		if pc.InputActivity {
			current = append(current, pc)
		} else {
			old = append(old, pc)
		}
	}
	return current, old
}

// sendIdle queues a message for pc, or drops it when its queue is full.
func sendIdle(pc *state.User, msgType string, data any) {
	if pc == nil || pc.Send == nil {
		return
	}
	env, err := json.Marshal(protocol.Envelope{Type: msgType, Data: mustMarshal(data)})
	if err != nil {
		return
	}
	select {
	case pc.Send <- env:
	default:
	}
}

// noteRoomActivity records that someone did something in room: joined,
// left, moved seats, chatted, changed a room setting by hand, said they're
// still here. A roomIdle warning no longer holds. The note* hooks do nothing
// on a hub that isn't tracking (tests that build one bare).
func (h *Hub) noteRoomActivity(room *state.Room) {
	if room == nil || h.idle == nil {
		return
	}
	now := h.now()
	h.idle.mu.Lock()
	defer h.idle.mu.Unlock()
	ri := h.idle.track(room, now)
	if ri.closing {
		return
	}
	ri.active = later(ri.active, now)
	if w := ri.take(protocol.IdleRuleRoomIdle); w != nil {
		h.sendIdleCleared(room, *w)
	}
}

// noteMatchBegan starts match's clocks: starting it counts as input from
// every PC in it, and as something done in the room.
func (h *Hub) noteMatchBegan(room *state.Room, match *state.Match) {
	if h.idle == nil {
		return
	}
	now := h.now()
	h.idle.mu.Lock()
	defer h.idle.mu.Unlock()
	ri := h.idle.track(room, now)
	if ri.closing {
		return
	}
	ri.beginMatch(match.ID, now)
	for _, pc := range matchPCs(room, match) {
		ri.played[pc.ID] = now
	}
	ri.active = later(ri.active, now)
	if w := ri.take(protocol.IdleRuleRoomIdle); w != nil {
		h.sendIdleCleared(room, *w)
	}
}

// noteMatchInput records input from pc in match. A late join is input from
// the joiner's PC.
func (h *Hub) noteMatchInput(room *state.Room, match *state.Match, pc *state.User) {
	if h.idle == nil {
		return
	}
	now := h.now()
	h.idle.mu.Lock()
	defer h.idle.mu.Unlock()
	ri := h.idle.track(room, now)
	if ri.closing {
		return
	}
	if ri.matchID != match.ID {
		ri.beginMatch(match.ID, now)
	}
	ri.played[pc.ID] = now
	if w := ri.take(protocol.IdleRuleMatchIdle); w != nil {
		h.sendIdleCleared(room, *w)
	}
}

// noteMatchEnded records that room's match is over: the room waits again,
// and that counts as something done in it. Its match warnings no longer hold.
func (h *Hub) noteMatchEnded(room *state.Room) {
	if h.idle == nil {
		return
	}
	now := h.now()
	h.idle.mu.Lock()
	defer h.idle.mu.Unlock()
	ri := h.idle.track(room, now)
	if ri.closing {
		return
	}
	ri.matchID, ri.played = 0, nil
	ri.active = later(ri.active, now)
	if w := ri.take(protocol.IdleRuleMatchIdle, protocol.IdleRuleMatchMax); w != nil {
		h.sendIdleCleared(room, *w)
	}
}

// delayByHand reports whether a delay update for u's seat in room is a
// person's doing: a delay picked by hand, or Auto turned on. Auto's own
// updates follow the measured ping, so they say nothing about anyone being
// there. Call before the update.
func delayByHand(room *state.Room, u *state.User, delayAuto bool) bool {
	if !delayAuto {
		return true
	}
	for _, seat := range room.Players {
		if seat.User == u {
			return !seat.DelayAuto
		}
	}
	return true
}

// sweepIdle checks every room against the idle rules: it warns the members
// of the rooms due a warning, takes back the warnings that no longer hold,
// and closes the rooms whose warning ran out. It returns when the next warning
// or close is due (zero for none). Run calls it; tests call it with their own
// clock.
func (h *Hub) sweepIdle() time.Time {
	cfg := h.cfg()
	lim := cfg.IdleLimits(h.idleMinute)
	now := h.now()
	rooms := h.state.ListRooms()

	var next time.Time
	var due []*state.Room
	h.idle.mu.Lock()
	seen := make(map[uint64]bool, len(rooms))
	for _, room := range rooms {
		seen[room.ID] = true
		ri := h.idle.track(room, now)
		if ri.closing {
			continue
		}
		at, closeNow := h.checkIdle(cfg, lim, room, ri, now)
		if closeNow {
			due = append(due, room)
		} else if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	for id := range h.idle.rooms {
		if !seen[id] {
			delete(h.idle.rooms, id)
		}
	}
	h.idle.mu.Unlock()

	for _, room := range due {
		h.closeIdleRoom(room)
	}
	return next
}

// idleDeadline is when one rule closes a room.
type idleDeadline struct {
	rule    string
	at      time.Time
	minutes int // the rule's lobby.json value
}

// checkIdle brings room's clocks up to date and acts on them: it takes back
// a warning that no longer holds, and warns when a rule's close is near. It
// returns when room next needs a look (zero for not before a change), or that
// its warning ran out. Callers hold idle.mu.
func (h *Hub) checkIdle(cfg *config.Settings, lim config.IdleLimits, room *state.Room, ri *roomIdle, now time.Time) (time.Time, bool) {
	var match *state.Match
	if _, _, _, _, _, st := room.Snapshot(); st == state.RoomStateInGame {
		match = roomMatch(room)
	}
	var rules []idleDeadline
	if match != nil {
		if ri.matchID != match.ID {
			ri.beginMatch(match.ID, now)
		}
		// Whoever joined the match since the last look joined it now;
		// whoever left it no longer counts.
		pcs := matchPCs(room, match)
		for _, pc := range pcs {
			if _, ok := ri.played[pc.ID]; !ok {
				ri.played[pc.ID] = now
			}
		}
		for id := range ri.played {
			if !slices.ContainsFunc(pcs, func(pc *state.User) bool { return pc.ID == id }) {
				delete(ri.played, id)
			}
		}
		reporting := len(pcs) > 0
		for _, pc := range pcs {
			reporting = reporting && pc.InputActivity
		}
		if lim.MatchIdle > 0 && reporting {
			rules = append(rules, idleDeadline{protocol.IdleRuleMatchIdle,
				ri.lastPlayed(pcs).Add(lim.MatchIdle), cfg.MatchIdleMinutes})
		}
		if lim.MatchMax > 0 {
			rules = append(rules, idleDeadline{protocol.IdleRuleMatchMax, ri.began.Add(lim.MatchMax), cfg.MatchMaxMinutes})
		}
	} else {
		if ri.matchID != 0 {
			// The match ended without noteMatchEnded hearing of it; that
			// counts as something done in the room too.
			ri.matchID, ri.played = 0, nil
			ri.active = later(ri.active, now)
		}
		if lim.RoomIdle > 0 {
			rules = append(rules, idleDeadline{protocol.IdleRuleRoomIdle, ri.active.Add(lim.RoomIdle), cfg.RoomIdleMinutes})
		}
	}

	// A warning holds while its rule still applies (to the same match) and
	// would still close the room within the warning's time.
	if ri.warned != "" {
		holds := false
		for _, r := range rules {
			if r.rule == ri.warned && (match == nil || match.ID == ri.warnedMatch) &&
				!r.at.After(now.Add(lim.Warning)) {
				holds = true
			}
		}
		if holds {
			if !now.Before(ri.closeAt) {
				return time.Time{}, true
			}
			return ri.closeAt, false
		}
		h.sendIdleCleared(room, *ri.take(ri.warned))
	}

	if len(rules) == 0 {
		return time.Time{}, false
	}
	first := rules[0]
	for _, r := range rules[1:] {
		if r.at.Before(first.at) {
			first = r
		}
	}
	warnAt := first.at.Add(-lim.Warning)
	if now.Before(warnAt) {
		return warnAt, false
	}
	// However late this look is, the members get the whole warning.
	ri.warned, ri.closeAt = first.rule, later(first.at, now.Add(lim.Warning))
	ri.warnedMatch = 0
	if match != nil {
		ri.warnedMatch = match.ID
	}
	h.sendIdleWarning(room, idleWarning{rule: ri.warned, matchID: ri.warnedMatch}, ri.closeAt.Sub(now), first.minutes)
	return ri.closeAt, false
}

// sendIdleWarning tells room's members it closes in left under w's rule:
// IDLE_WARNING to the clients that show it, a room chat line to the rest.
// Callers hold idle.mu, so a clear can't overtake it.
func (h *Hub) sendIdleWarning(room *state.Room, w idleWarning, left time.Duration, minutes int) {
	current, old := idleMembers(room)
	seconds := sendIdleWarningTo(current, old, room, w, left, minutes)
	slog.Info("idle warning", "room", room.ID, "match", w.matchID, "rule", w.rule, "seconds_left", seconds,
		"told", len(current), "told_in_chat", len(old))
}

// repeatIdleWarning tells pc, which just joined room or its match, the
// warning the members were given before, with the time that's left. Call it
// after the message that puts pc in the room: clients ignore a warning about
// a room they aren't in.
func (h *Hub) repeatIdleWarning(room *state.Room, pc *state.User) {
	if h.idle == nil {
		return
	}
	pc = pc.Primary()
	h.idle.mu.Lock()
	defer h.idle.mu.Unlock()
	ri := h.idle.rooms[room.ID]
	if ri == nil || ri.room != room || ri.closing || ri.warned == "" {
		return
	}
	minutes := idleRuleMinutes(h.cfg(), ri.warned)
	if minutes == 0 {
		return // a reload just turned the rule off; the next check clears it
	}
	var current, old []*state.User
	if pc.InputActivity {
		current = []*state.User{pc}
	} else {
		old = []*state.User{pc}
	}
	left := max(ri.closeAt.Sub(h.now()), time.Second)
	seconds := sendIdleWarningTo(current, old, room, idleWarning{rule: ri.warned, matchID: ri.warnedMatch}, left, minutes)
	slog.Info("idle warning repeated", "room", room.ID, "match", ri.warnedMatch, "rule", ri.warned,
		"seconds_left", seconds, "user", pc.Username)
}

// sendIdleWarningTo sends warning w to the PCs in current (IDLE_WARNING) and
// old (a room chat line), and returns the seconds left it gave them.
func sendIdleWarningTo(current, old []*state.User, room *state.Room, w idleWarning, left time.Duration, minutes int) int {
	seconds := int((left + time.Second - 1) / time.Second)
	payload := protocol.IdleWarningPayload{
		Scope: w.scope(), RoomID: room.ID, MatchID: w.matchID,
		SecondsLeft: seconds, Rule: w.rule, LimitMinutes: minutes,
	}
	for _, pc := range current {
		sendIdle(pc, protocol.TypeIdleWarning, payload)
	}
	if len(old) > 0 {
		line := protocol.ChatMsgPayload{
			Channel:      channelRoom,
			FromUsername: idleSender,
			Message:      idleWarningLine(w.rule, minutes, seconds),
			ServerTime:   nowMs(),
		}
		for _, pc := range old {
			sendIdle(pc, protocol.TypeChatMsg, line)
		}
	}
	return seconds
}

// sendIdleCleared tells room's members that its warning w no longer holds.
// Clients that can't show IDLE_WARNING saw what cleared it. Callers hold
// idle.mu.
func (h *Hub) sendIdleCleared(room *state.Room, w idleWarning) {
	current, _ := idleMembers(room)
	payload := protocol.IdleWarningClearedPayload{Scope: w.scope(), RoomID: room.ID, MatchID: w.matchID}
	for _, pc := range current {
		sendIdle(pc, protocol.TypeIdleWarningCleared, payload)
	}
	slog.Info("idle warning cleared", "room", room.ID, "match", w.matchID, "rule", w.rule)
}

// closeIdleRoom closes room for the rule its members were warned about. It
// checks again, and claims the close, under idle.mu first, so input or a
// match ending since sweepIdle looked wins, and nothing closes it twice.
func (h *Hub) closeIdleRoom(room *state.Room) {
	now := h.now()
	h.idle.mu.Lock()
	ri := h.idle.rooms[room.ID]
	if ri == nil || ri.room != room || ri.closing || ri.warned == "" || now.Before(ri.closeAt) {
		h.idle.mu.Unlock()
		return
	}
	ri.closing = true
	rule, matchID := ri.warned, ri.warnedMatch
	var since time.Time // what the rule measured from
	switch rule {
	case protocol.IdleRuleMatchIdle:
		if match := roomMatch(room); match != nil {
			since = ri.lastPlayed(matchPCs(room, match))
		}
	case protocol.IdleRuleMatchMax:
		since = ri.began
	default:
		since = ri.active
	}
	h.idle.mu.Unlock()

	host := room.Host
	if h.state.GetRoom(room.ID) != room || host == nil || host.CurrentRoom != room {
		// Gone, or a ghost the orphan reaper takes.
		return
	}
	minutes := idleRuleMinutes(h.cfg(), rule)
	_, _, name, _, _, _ := room.Snapshot()
	slog.Info("idle room closed", "room", room.ID, "room_name", name, "match", matchID, "rule", rule,
		"limit_minutes", minutes, "for", now.Sub(since).Round(time.Second).String(),
		"members", room.PlayerUsernames())
	// Clients that can't show IDLE_WARNING show nothing for ROOM_LEFT's
	// reason, so they're told why first. The notice lands in their lobby chat.
	_, old := idleMembers(room)
	for _, pc := range old {
		sendIdle(pc, protocol.TypeModNotice, protocol.ModNoticePayload{
			Text: idleClosedNotice(rule, minutes), Severity: "info",
		})
	}
	// A late join on its way in ends first, so the joiner hears why.
	if match := roomMatch(room); match != nil {
		if admit := match.CurrentAdmission(); admit != nil {
			h.abortAdmission(room, match, admit.ID, "match_over", 0)
		}
	}
	h.removeUserFromRoom(host, room, protocol.ReasonIdle)
}

// idleRuleMinutes is rule's lobby.json value.
func idleRuleMinutes(cfg *config.Settings, rule string) int {
	switch rule {
	case protocol.IdleRuleMatchIdle:
		return cfg.MatchIdleMinutes
	case protocol.IdleRuleMatchMax:
		return cfg.MatchMaxMinutes
	}
	return cfg.RoomIdleMinutes
}

// idleWait is how long Run waits for the next check, given when the next
// warning or close is due (zero for none).
func (h *Hub) idleWait(next time.Time) time.Duration {
	second := h.idleMinute / 60
	longest := idleSweepSeconds * second
	shortest := time.Duration(idleSweepMinSeconds * float64(second))
	if next.IsZero() {
		return longest
	}
	// A moment past it, so the check doesn't come just too early.
	wait := next.Sub(h.now()) + second/20
	return min(max(wait, shortest), longest)
}

// idleChanged follows a lobby.json reload: Run checks the rooms against the
// new limits at once.
func (h *Hub) idleChanged(old, cur *config.Settings) {
	if old.MatchIdleMinutes == cur.MatchIdleMinutes && old.RoomIdleMinutes == cur.RoomIdleMinutes &&
		old.MatchMaxMinutes == cur.MatchMaxMinutes && old.IdleWarningSeconds == cur.IdleWarningSeconds {
		return
	}
	select {
	case h.idleKick <- struct{}{}:
	default:
	}
}

// handleMatchActivity records MATCH_ACTIVITY: input on the sender's PC in the
// match it names, which it must be playing. One connection's reports count
// at most once per matchActivityEvery; the rest are dropped unread.
func (h *Hub) handleMatchActivity(c *Client, env protocol.Envelope) {
	now := h.now()
	if now.Sub(c.matchActivityAt) < matchActivityEvery {
		return
	}
	var req protocol.MatchActivityRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	pc := c.user.Primary()
	room, match := pc.CurrentRoom, pc.CurrentMatch
	if room == nil || match == nil || match.ID != req.MatchID || match.RoomID != room.ID {
		return
	}
	c.matchActivityAt = now
	h.noteMatchInput(room, match, pc)
}

// handleRoomStillHere records ROOM_STILL_HERE: a member's answer to a room's
// IDLE_WARNING, which counts as something done in the room.
func (h *Hub) handleRoomStillHere(c *Client, env protocol.Envelope) {
	var req protocol.RoomStillHereRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil || room.ID != req.RoomID {
		return
	}
	h.noteRoomActivity(room)
}

// idleWarningLine is IDLE_WARNING as a room chat line, for clients that can't
// show it.
func idleWarningLine(rule string, minutes, seconds int) string {
	left := secondsText(seconds)
	switch rule {
	case protocol.IdleRuleMatchIdle:
		return fmt.Sprintf("Nobody in the game has pressed anything for %s. This room closes in %s unless someone plays.",
			minutesText(minutes), left)
	case protocol.IdleRuleMatchMax:
		return fmt.Sprintf("This game has run for %s, as long as a game can run here. This room closes in %s.",
			minutesText(minutes), left)
	}
	return fmt.Sprintf("Nothing has happened in this room for %s. It closes in %s unless someone chats or changes a setting.",
		minutesText(minutes), left)
}

// idleClosedNotice tells a client that can't show IDLE_WARNING why its room
// closed.
func idleClosedNotice(rule string, minutes int) string {
	switch rule {
	case protocol.IdleRuleMatchIdle:
		return fmt.Sprintf("Your room was closed: nobody in the game pressed anything for %s.", minutesText(minutes))
	case protocol.IdleRuleMatchMax:
		return fmt.Sprintf("Your room was closed: its game ran for %s, as long as a game can run here.",
			minutesText(minutes))
	}
	return fmt.Sprintf("Your room was closed: nothing happened in it for %s.", minutesText(minutes))
}

// minutesText is n minutes as people say it: "20 minutes", "2 hours",
// "1 hour 30 minutes", "7 days".
func minutesText(n int) string {
	switch {
	case n >= 24*60 && n%(24*60) == 0:
		return countText(n/(24*60), "day")
	case n >= 60 && n%60 == 0:
		return countText(n/60, "hour")
	case n > 60:
		return countText(n/60, "hour") + " " + countText(n%60, "minute")
	}
	return countText(n, "minute")
}

// secondsText is a warning's time left: whole minutes as minutes, about a
// minute or more rounded to minutes, less as seconds.
func secondsText(n int) string {
	switch {
	case n%60 == 0 && n > 0:
		return countText(n/60, "minute")
	case n >= 90:
		return "about " + countText((n+30)/60, "minute")
	}
	return countText(n, "second")
}

func countText(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}
