package ws

import (
	"encoding/json"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jay-day/rmgk-lobby/internal/modlog"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/ratelimit"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

const (
	roomNameMaxLen = 48
	minDelay       = 0
	maxDelay       = 9
	minPrediction  = 1
	maxPrediction  = 9
	minPacing      = 0 // 0 = aggressive/symmetric (engine default)
	maxPacing      = 1 // 1 = smooth/asymmetric
	minRoomPlayers = 2
	maxRoomPlayers = 4
	// The highest a room's join limit can be set to, in ms.
	maxJoinPing = 1000
)

// clampJoinPing keeps a requested join limit in range; 0 takes any ping.
func clampJoinPing(ms int) int {
	if ms < 0 {
		return 0
	}
	if ms > maxJoinPing {
		return maxJoinPing
	}
	return ms
}

// onWiFi reports whether u says it plays over a wireless link.
func onWiFi(u *state.User) bool {
	return u.Connection == "wifi" || u.Connection == "cellular"
}

// joinLimitsRefusal says why u's PC may not join room, or "" when it may.
// pingMs is the joiner's own report (0 when unknown, which passes): the
// server can't measure the path between two players. From a client with ping
// checks, only a measured ping is held to the limit: an estimate alone never
// turns anyone away, and the in-room measurement gates Start anyway. Older
// clients don't say which theirs is, so theirs is held to it as sent. A
// limit lobby.json doesn't allow turns nobody away (joinLimits).
func (h *Hub) joinLimitsRefusal(u *state.User, room *state.Room, pingMs int, measured bool) string {
	maxPing, wiredOnly := h.joinLimits(room)
	if wiredOnly {
		for _, member := range u.Group() {
			if onWiFi(member) {
				return protocol.ReasonWiredOnly
			}
		}
	}
	if maxPing > 0 && pingMs > maxPing && (measured || !u.Primary().PingCheck) {
		return protocol.ReasonPingTooHigh
	}
	return ""
}

// joinRefusal says why u's PC may not join room, or "" when it may, as far as
// who they are goes: the room's limits, password and free seats are checked
// apart. ROOM_JOIN and PING_CHECK_REQUEST share it, so a ping check reaches
// only a host the requester could join.
func joinRefusal(u *state.User, room *state.Room) string {
	if room.Private {
		return protocol.ReasonPrivateRoom
	}
	// A kick is permanent for this room object. Destroying the room destroys the
	// ban list, so the same user may join a newly created room normally.
	for _, member := range u.Group() {
		if room.WasKicked(member.ID, member.Username) {
			return protocol.ReasonKickedFromRoom
		}
	}
	if reason := localPlayersRefusal(u, room); reason != "" {
		return reason
	}
	// A running match takes new members only when it can add them later: the
	// host then decides when they join (MATCH_ADMIT). Until then they sit in a
	// free seat outside the match.
	if room.State != state.RoomStateWaiting &&
		!(roomAcceptsLateJoin(room) && canLateJoin(u)) {
		return protocol.ReasonAlreadyStarted
	}
	// Seats past the match's ports are for the next match. Too few seats at all
	// is the callers' to say.
	_, _, _, players, maxPlayers, st := room.Snapshot()
	if n := len(u.Group()); st == state.RoomStateInGame && maxPlayers-players >= n && !matchHasPortsFor(room, n) {
		return protocol.ReasonAlreadyStarted
	}
	return ""
}

// cleanRoomName is a requested room name as rooms keep it: cleaned like chat,
// trimmed and clipped to roomNameMaxLen. "" when nothing is left of it.
func cleanRoomName(s string) string {
	return clipRunes(strings.TrimSpace(cleanText(s)), roomNameMaxLen)
}

// roomNameBlocked reports whether the moderation filter refuses a room name.
// Room names show up in every client's room list — filter them like chat.
func (h *Hub) roomNameBlocked(c *Client, name string) bool {
	if h.mod == nil {
		return false
	}
	term, hit := h.mod.FilterMessage(name)
	if hit {
		slog.Info("room name blocked by filter", "user", c.user.Username, "ip", c.ip, "term", term)
	}
	return hit
}

func (h *Hub) handleRoomCreate(c *Client, env protocol.Envelope) {
	var req protocol.RoomCreateRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		c.sendRoomCreateFail(env.ID, protocol.ReasonInvalidPayload)
		return
	}

	name := cleanRoomName(req.Name)
	rom := strings.TrimSpace(req.Rom.Name)
	if name == "" || rom == "" {
		c.sendRoomCreateFail(env.ID, protocol.ReasonInvalidPayload)
		return
	}
	if h.roomNameBlocked(c, name) {
		c.sendRoomCreateFail(env.ID, protocol.ReasonInvalidPayload)
		return
	}
	if req.MaxPlayers < minRoomPlayers {
		req.MaxPlayers = minRoomPlayers
	} else if req.MaxPlayers > maxRoomPlayers {
		req.MaxPlayers = maxRoomPlayers
	}
	if req.Delay < minDelay {
		req.Delay = minDelay
	} else if req.Delay > maxDelay {
		req.Delay = maxDelay
	}
	if req.Prediction < minPrediction {
		req.Prediction = minPrediction
	} else if req.Prediction > maxPrediction {
		req.Prediction = maxPrediction
	}
	if req.Pacing < minPacing {
		req.Pacing = minPacing
	} else if req.Pacing > maxPacing {
		req.Pacing = maxPacing
	}

	// User cannot create a second room while already in one.
	if c.user.CurrentRoom != nil {
		c.sendRoomCreateFail(env.ID, protocol.ReasonAlreadyInRoom)
		return
	}
	// A new room reaches every player (room list and presence). Today's
	// clients show the reason as it is, so it is the whole sentence.
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomCreate); !ok {
		c.sendRoomCreateFail(env.ID, tooFast("You're creating rooms too fast.", retry))
		return
	}

	visibility := state.VisibilityPublic
	if req.Visibility == "invite_only" {
		visibility = state.VisibilityInviteOnly
	}
	// Clients that don't know lobby.json can turn a limit off still send it.
	maxPing, wiredOnly := allowedJoinLimits(h.cfg(), clampJoinPing(req.MaxPing), req.WiredOnly)

	room := &state.Room{
		ID:         h.state.NextRoomID(),
		Name:       name,
		Host:       c.user,
		RomName:    rom,
		RomMD5:     req.Rom.MD5,
		RomRegion:  req.Rom.Region,
		MaxPlayers: req.MaxPlayers,
		Delay:      req.Delay,
		Prediction: req.Prediction,
		Pacing:     req.Pacing,
		// New rooms open on Auto — the in-room combos default to it and Create
		// Room no longer surfaces these, so this matches what the host sees.
		DelayAuto:      true,
		PredictionAuto: true,
		Visibility:     visibility,
		Password:       req.Password,
		MaxPing:        maxPing,
		WiredOnly:      wiredOnly,
		Players:        nil,
		State:          state.RoomStateWaiting,
		CreatedAt:      time.Now(),
	}
	if err := h.seatUser(c.user, room, state.UserStateHosting); err != nil {
		if err == state.ErrNotEnoughSeats {
			c.sendRoomCreateFail(env.ID, protocol.ReasonNotEnoughSeats)
		} else {
			c.sendRoomCreateFail(env.ID, protocol.ReasonAlreadyInRoom)
		}
		return
	}

	h.state.AddRoom(room)
	h.noteRoomActivity(room)
	h.dequeueQuickMatch(c)

	slog.Info("room created",
		"id", room.ID, "host", c.user.Username, "rom", room.RomName,
		"max", room.MaxPlayers, "delay", room.Delay, "pred", room.Prediction)
	h.logRoomCreated(room, "")

	// 1) Tell the host
	c.sendEnvelope(protocol.TypeRoomCreated, env.ID, protocol.RoomCreatedResponse{RoomID: room.ID})
	c.sendEnvelope(protocol.TypeRoomState, "", h.roomState(room))

	// 2) Broadcast the new room list and the state change of everyone seated
	h.broadcastRoomList()
	for _, u := range c.user.Group() {
		h.broadcastPresenceUpdated(u)
	}
}

func (h *Hub) handleRoomLeave(c *Client, env protocol.Envelope) {
	_ = env
	room := c.user.CurrentRoom
	if room == nil {
		// Client thinks it's in a room but server already cleared the state
		// (likely because the host disconnected and the room dissolved before
		// the ROOM_LEFT push reached this client). Send ROOM_LEFT anyway so
		// the UI un-sticks.
		// Leaving is never limited, so this line is throttled per IP.
		if log, more := roomLeaveLog.Allow(c.ip); log {
			slog.Info("ROOM_LEAVE with no current room — sending fallback ROOM_LEFT",
				"user", c.user.Username, "more_since_last_line", more)
		}
		sendRoomLeft(c.user, "left")
		return
	}
	h.removeUserFromRoom(c.user, room, "left")
}

func (h *Hub) handleRoomJoin(c *Client, env protocol.Envelope) {
	var req protocol.RoomJoinRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		c.sendRoomJoinFail(env.ID, protocol.ReasonInvalidPayload)
		return
	}

	if c.user.CurrentRoom != nil {
		c.sendRoomJoinFail(env.ID, protocol.ReasonAlreadyInRoom)
		return
	}
	// Every attempt counts, wrong passwords included. Clients show an
	// unknown reason as it is.
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomJoin); !ok {
		c.sendRoomJoinFail(env.ID, tooFast("You're joining rooms too fast.", retry))
		return
	}

	room := h.state.GetRoom(req.RoomID)
	if room == nil {
		c.sendRoomJoinFail(env.ID, protocol.ReasonRoomNotFound)
		return
	}
	if reason := joinRefusal(c.user, room); reason != "" {
		c.sendRoomJoinFail(env.ID, reason)
		return
	}
	// Before the password: the limits are public, so there's no point asking.
	if reason := h.joinLimitsRefusal(c.user, room, req.PingMs, req.PingMeasured); reason != "" {
		c.sendRoomJoinFail(env.ID, reason)
		return
	}
	if room.Password != "" && req.Password != room.Password {
		c.sendRoomJoinFail(env.ID, protocol.ReasonWrongPassword)
		return
	}
	if err := h.seatUser(c.user, room, state.UserStateInRoom); err != nil {
		switch err {
		case state.ErrAlreadyInRoom:
			c.sendRoomJoinFail(env.ID, protocol.ReasonAlreadyInRoom)
		case state.ErrNotEnoughSeats:
			c.sendRoomJoinFail(env.ID, protocol.ReasonNotEnoughSeats)
		default:
			c.sendRoomJoinFail(env.ID, protocol.ReasonRoomFull)
		}
		return
	}
	h.recordJoinPing(c.user, room, req)
	h.announceRoomJoin(c, room, env.ID)
}

// announceRoomJoin tells everyone that c's PC just sat down in room.
func (h *Hub) announceRoomJoin(c *Client, room *state.Room, id string) {
	group := c.user.Group()
	h.dequeueQuickMatch(c)

	slog.Info("room joined",
		"id", room.ID, "user", c.user.Username,
		"slot", len(room.Players), "of", room.MaxPlayers)
	h.logRoomJoined(room, c.user, c.ip)
	h.noteRoomActivity(room)

	// Tell the joiner first so their UI flips into the room view.
	c.sendEnvelope(protocol.TypeRoomJoinOK, id, h.roomState(room))
	h.repeatIdleWarning(room, c.user)

	// Broadcast updated room state to everyone seated (including the joiner —
	// keeps the joiner's view consistent with what other members see).
	h.broadcastRoomState(room)

	// Update the rooms list seen by everyone else (player count changed).
	h.broadcastRoomList()

	// And the presence state of everyone who just sat down.
	for _, u := range group {
		h.broadcastPresenceUpdated(u)
	}

	// Punch the joiner against everyone already seated, both directions at
	// once. Start gating waits on these measurements, so leaving it to the
	// client's 3s probe loop means the host stares at "Measuring ping…" until
	// two one-sided probes happen to cross.
	h.introduceRoomPeers(room, c.user)
}

// introduceRoomPeers keeps the legacy UDP-anchor introduction available when
// either side is an older client. Two ICE-capable clients negotiate through
// ICE_SIGNAL instead and must not activate the custom punch path.
func (h *Hub) introduceRoomPeers(room *state.Room, joiner *state.User) {
	if room == nil || joiner == nil {
		return
	}
	for _, seat := range room.Players {
		peer := seat.User
		if peer == nil || peer.ID == joiner.ID {
			continue
		}
		if peer.ICESupported && joiner.ICESupported {
			continue
		}
		h.introduceTo(peer, joiner)
		h.introduceTo(joiner, peer)
	}
}

func (c *Client) sendRoomJoinFail(id, reason string) {
	c.sendEnvelope(protocol.TypeRoomJoinFail, id, protocol.RoomJoinFailPayload{Reason: reason})
}

// handleRoomStart is invoked by the host to begin the match.
// Validates: caller is host, room is waiting, ≥2 players seated (or just the
// host, when others can join the running match later).
func (h *Hub) handleRoomStart(c *Client, env protocol.Envelope) {
	_ = env
	room := c.user.CurrentRoom
	if room == nil {
		slog.Debug("ROOM_START ignored: not in a room", "user", c.user.Username)
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_START rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if room.State != state.RoomStateWaiting {
		slog.Debug("ROOM_START rejected: state not waiting", "state", room.State, "room", room.ID)
		return
	}
	if len(room.Players) < 2 && !roomCanStartAlone(room) {
		slog.Debug("ROOM_START rejected: need at least 2 players", "room", room.ID, "count", len(room.Players))
		return
	}
	if !roomPlayersTakeSaveData(room) {
		slog.Debug("ROOM_START rejected: a player can't play with save data", "room", room.ID)
		return
	}
	if !roomPlayersTakeGameOptions(room) {
		slog.Debug("ROOM_START rejected: a player can't play with game options", "room", room.ID)
		return
	}
	// ROOM_START has no failure reply; clients show a notice in the room chat.
	if ok, retry := h.allowAction(c, ratelimit.ActionMatchStart); !ok {
		h.refusalNotice(c, ratelimit.ActionMatchStart, tooFast("You're starting games too fast.", retry))
		return
	}

	h.startMatchInRoom(room, c.user.Username)
}

// handleRoomUpdateSettings remains for older host-controlled clients. The
// host's delay is mirrored into its own seat; prediction and pacing are shared.
func (h *Hub) handleRoomUpdateSettings(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdateSettingsRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_UPDATE_SETTINGS rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if room.State != state.RoomStateWaiting {
		slog.Debug("ROOM_UPDATE_SETTINGS rejected: not waiting", "room", room.ID, "state", room.State)
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomUpdate); !ok {
		h.refuseRoomUpdate(c, room, retry)
		return
	}

	if req.Delay < minDelay {
		req.Delay = minDelay
	} else if req.Delay > maxDelay {
		req.Delay = maxDelay
	}
	if req.Prediction < minPrediction {
		req.Prediction = minPrediction
	} else if req.Prediction > maxPrediction {
		req.Prediction = maxPrediction
	}
	if req.Pacing < minPacing {
		req.Pacing = minPacing
	} else if req.Pacing > maxPacing {
		req.Pacing = maxPacing
	}

	byHand := delayByHand(room, c.user, req.DelayAuto)
	seatChanged := setGroupDelay(room, c.user, req.Delay, req.DelayAuto)
	sharedUnchanged := room.Delay == req.Delay && room.Prediction == req.Prediction &&
		room.Pacing == req.Pacing &&
		room.DelayAuto == req.DelayAuto && room.PredictionAuto == req.PredictionAuto
	if sharedUnchanged && !seatChanged {
		return // no change — skip the rebroadcast
	}
	if !sharedUnchanged {
		room.SetRollbackSettings(req.Delay, req.Prediction, req.Pacing, req.DelayAuto, req.PredictionAuto)
	}
	slog.Info("room settings updated", "room", room.ID,
		"delay", req.Delay, "pred", req.Prediction, "pacing", req.Pacing,
		"delayAuto", req.DelayAuto, "predAuto", req.PredictionAuto, "by", c.user.Username)

	h.broadcastRoomState(room)
	if !sharedUnchanged || byHand {
		h.noteRoomActivity(room)
	}
}

// acceptsRollbackSettings reports whether a room takes delay and prediction
// changes: while waiting and while the match runs. Clients switch a running
// rollback session to the new value without desyncing, and every seat learns
// it from the ROOM_STATE broadcast (see RoomStatePayload.InGameSettings).
func acceptsRollbackSettings(room *state.Room) bool {
	return room.State == state.RoomStateWaiting || room.State == state.RoomStateInGame
}

// handleRoomUpdateDelay stores the caller's independently selected input delay.
// Unlike shared legacy settings, this is available to every seated player.
func (h *Hub) handleRoomUpdateDelay(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdateDelayRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil || !acceptsRollbackSettings(room) {
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomUpdate); !ok {
		h.refuseRoomUpdate(c, room, retry)
		return
	}
	if req.Delay < minDelay {
		req.Delay = minDelay
	} else if req.Delay > maxDelay {
		req.Delay = maxDelay
	}
	byHand := delayByHand(room, c.user, req.DelayAuto)
	if !setGroupDelay(room, c.user, req.Delay, req.DelayAuto) {
		return
	}
	slog.Info("player frame delay updated", "room", room.ID, "delay", req.Delay,
		"delayAuto", req.DelayAuto, "by", c.user.Username)
	h.broadcastRoomState(room)
	if byHand {
		h.noteRoomActivity(room)
	}
}

// handleRoomUpdatePlayerSettings is retained for compatibility with clients
// that sent delay and prediction together. Delay remains per-player; prediction
// is accepted only from the host and becomes the room-wide value.
func (h *Hub) handleRoomUpdatePlayerSettings(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdatePlayerSettingsRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil || room.State != state.RoomStateWaiting {
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomUpdate); !ok {
		h.refuseRoomUpdate(c, room, retry)
		return
	}
	if req.Delay < minDelay {
		req.Delay = minDelay
	} else if req.Delay > maxDelay {
		req.Delay = maxDelay
	}
	byHand := delayByHand(room, c.user, req.DelayAuto)
	delayChanged := setGroupDelay(room, c.user, req.Delay, req.DelayAuto)
	predictionChanged := false
	if room.Host != nil && room.Host.ID == c.user.ID {
		if req.Prediction < minPrediction {
			req.Prediction = minPrediction
		} else if req.Prediction > maxPrediction {
			req.Prediction = maxPrediction
		}
		predictionChanged = room.SetPrediction(req.Prediction, req.PredictionAuto)
	}
	if !delayChanged && !predictionChanged {
		return
	}
	slog.Info("player frame delay updated via compatibility message", "room", room.ID,
		"delay", req.Delay, "delayAuto", req.DelayAuto,
		"roomPredictionChanged", predictionChanged, "by", c.user.Username)
	h.broadcastRoomState(room)
	if predictionChanged || byHand {
		h.noteRoomActivity(room)
	}
}

// handleRoomUpdatePrediction stores the room-wide prediction window. The
// authorization check lives here so a modified non-host client cannot change it.
func (h *Hub) handleRoomUpdatePrediction(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdatePredictionRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_UPDATE_PREDICTION rejected: not host",
			"user", c.user.Username, "room", room.ID)
		return
	}
	if !acceptsRollbackSettings(room) {
		slog.Debug("ROOM_UPDATE_PREDICTION rejected: not waiting or in game",
			"room", room.ID, "state", room.State)
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomUpdate); !ok {
		h.refuseRoomUpdate(c, room, retry)
		return
	}
	if req.Prediction < minPrediction {
		req.Prediction = minPrediction
	} else if req.Prediction > maxPrediction {
		req.Prediction = maxPrediction
	}
	if !room.SetPrediction(req.Prediction, req.PredictionAuto) {
		return
	}
	slog.Info("room prediction updated", "room", room.ID,
		"prediction", req.Prediction, "predictionAuto", req.PredictionAuto,
		"by", c.user.Username)
	h.broadcastRoomState(room)
	h.noteRoomActivity(room)
}

// handleRoomUpdateLiveReplay publishes the host's pre-match streaming choice
// to every seated player. The actual BROADCAST_BEGIN remains separately
// host-validated when the match starts.
func (h *Hub) handleRoomUpdateLiveReplay(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdateLiveReplayRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_UPDATE_LIVE_REPLAY rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if room.State != state.RoomStateWaiting {
		slog.Debug("ROOM_UPDATE_LIVE_REPLAY rejected: not waiting", "room", room.ID, "state", room.State)
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomUpdate); !ok {
		h.refuseRoomUpdate(c, room, retry)
		return
	}
	if !room.SetLiveReplayEnabled(req.Enabled) {
		return
	}
	slog.Info("room live replay updated", "room", room.ID, "enabled", req.Enabled, "by", c.user.Username)
	h.broadcastRoomState(room)
	h.noteRoomActivity(room)
}

// handleRoomUpdateLateJoin turns late join on or off for the room's matches,
// the running one included if it has ports to offer (Match.Seats). Host-only.
// Turned off mid-match, whoever waits outside the match keeps their seat for
// the next one. Nothing changes during a hand-off, which may be adding someone.
func (h *Hub) handleRoomUpdateLateJoin(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdateLateJoinRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_UPDATE_LATE_JOIN rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if room.QuickMatch {
		slog.Debug("ROOM_UPDATE_LATE_JOIN rejected: quick match", "room", room.ID)
		return
	}
	match := roomMatch(room)
	if match != nil {
		h.endStaleAdmission(room, match)
	}
	if room.State != state.RoomStateWaiting &&
		(room.State != state.RoomStateInGame || match == nil || match.Seats == 0 || match.AdmissionRunning()) {
		slog.Debug("ROOM_UPDATE_LATE_JOIN rejected: the match can't change it now",
			"room", room.ID, "state", room.State)
		h.resendRoomState(c, room)
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomUpdate); !ok {
		h.refuseRoomUpdate(c, room, retry)
		return
	}
	if !room.SetLateJoinEnabled(req.Enabled) {
		return
	}
	slog.Info("room late join updated", "room", room.ID, "enabled", req.Enabled, "by", c.user.Username)
	h.broadcastRoomState(room)
	if match != nil {
		// The list says whether a running match takes people.
		h.broadcastRoomList()
	}
	h.noteRoomActivity(room)
}

// handleRoomUpdateJoinLimits changes who may join the room from now on.
// Host-only, in any state: it only affects joins, so a running match is no
// reason to wait. Players already seated stay. A limit lobby.json doesn't
// allow is left unset (clients that don't know that still send it); when that
// leaves nothing to change, the host alone is sent the room as it stands, so
// its controls go back to it.
func (h *Hub) handleRoomUpdateJoinLimits(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdateJoinLimitsRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_UPDATE_JOIN_LIMITS rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if room.QuickMatch || room.Private {
		return
	}
	askedPing := clampJoinPing(req.MaxPing)
	maxPing, wiredOnly := allowedJoinLimits(h.cfg(), askedPing, req.WiredOnly)
	if !room.SetJoinLimits(maxPing, wiredOnly) {
		if maxPing != askedPing || wiredOnly != req.WiredOnly {
			c.sendEnvelope(protocol.TypeRoomState, "", h.roomState(room))
		}
		return
	}
	slog.Info("room join limits updated", "room", room.ID, "maxPing", maxPing, "wiredOnly", wiredOnly,
		"by", c.user.Username)
	h.broadcastRoomState(room)
	h.broadcastRoomList()
	h.noteRoomActivity(room)
}

// roomResizable reports whether the host may change the room's seat count:
// quick match and challenge rooms are sized for the players they were made for.
func roomResizable(r *state.Room) bool {
	return !r.QuickMatch && !r.Private
}

// handleRoomUpdateMaxPlayers changes how many seats the room has. Host-only. It
// can't drop below the players already seated. A running match keeps the ports
// it started with (matchSeatsFor): a seat past them is for the next match, and
// a seat someone plays in stays. Nothing changes during a hand-off, which adds
// its joiner on the port they sat in when it began.
func (h *Hub) handleRoomUpdateMaxPlayers(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdateMaxPlayersRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_UPDATE_MAX_PLAYERS rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if !roomResizable(room) {
		return
	}
	match := roomMatch(room)
	if match != nil {
		h.endStaleAdmission(room, match)
	}
	if room.State != state.RoomStateWaiting &&
		(room.State != state.RoomStateInGame || match == nil || match.AdmissionRunning()) {
		h.resendRoomState(c, room)
		return
	}
	if req.MaxPlayers < minRoomPlayers || req.MaxPlayers > maxRoomPlayers {
		return
	}
	changed, ok := room.SetMaxPlayers(req.MaxPlayers)
	if !ok {
		slog.Debug("ROOM_UPDATE_MAX_PLAYERS rejected: a seat in use would go", "room", room.ID,
			"max", req.MaxPlayers)
		h.resendRoomState(c, room)
		return
	}
	if !changed {
		return
	}
	slog.Info("room size updated", "room", room.ID, "max", req.MaxPlayers, "by", c.user.Username)
	h.broadcastRoomState(room)
	h.broadcastRoomList()
	h.noteRoomActivity(room)
}

// resendRoomState shows the host the room as it is, after a change their client
// already drew was refused.
func (h *Hub) resendRoomState(c *Client, room *state.Room) {
	c.sendEnvelope(protocol.TypeRoomState, "", h.roomState(room))
}

// roomRenamable reports whether the host may rename the room: a quick match
// room's host is only whoever queued first.
func roomRenamable(r *state.Room) bool {
	return !r.QuickMatch
}

// handleRoomUpdateName renames the room. Host-only, in any state, like the
// join limits: the name is no part of a match. It's cleaned and filtered as
// at ROOM_CREATE, and like lobby chat a muted host can't send one; a name
// that's refused leaves the room as it was, and the host is sent the room
// again so its field goes back to the name. The whole lobby sees the name, so
// a change spends lobby_update, not room_update.
func (h *Hub) handleRoomUpdateName(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdateNameRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_UPDATE_NAME rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if !roomRenamable(room) {
		return
	}
	name, old := cleanRoomName(req.Name), room.GetName()
	if name == old {
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionLobbyUpdate); !ok {
		h.refuseRoomRename(c, room, retry)
		return
	}
	if h.mod != nil && !h.activeModerator(c) {
		if s, muted := h.mod.IsMuted(c.ip); muted {
			c.sendEnvelope(protocol.TypeRoomState, "", h.roomState(room))
			c.notice("warn", "You are muted"+untilSuffix(s.Until)+".")
			return
		}
	}
	if name == "" || h.roomNameBlocked(c, name) {
		c.sendEnvelope(protocol.TypeRoomState, "", h.roomState(room))
		if name != "" {
			c.notice("warn", "That room name was blocked by the chat filter.")
		}
		return
	}
	if !room.SetName(name) {
		return
	}
	slog.Info("room renamed", "room", room.ID, "name", name, "by", c.user.Username)
	h.logRoomRenamed(room, c.user, old, name)
	h.broadcastRoomState(room)
	h.broadcastRoomList()
	// Everyone in it is shown in the room by its name.
	users := make([]*state.User, 0, len(room.Players))
	for _, seat := range room.Players {
		if seat.User != nil {
			users = append(users, seat.User)
		}
	}
	h.broadcastPresenceUpdated(users...)
	h.noteRoomActivity(room)
}

// Save data limits, matching the client's: the cartridge saves a match can
// start from, and the most they hold together (EEPROM, SRAM, FlashRAM).
const (
	saveDataLabelMax = 64
	saveDataBytesMax = 0x800 + 0x8000 + 0x20000
)

var saveDataKinds = map[string]bool{"EEPROM": true, "SRAM": true, "FlashRAM": true}

// handleRoomUpdateSaveData turns save data on or off for the room's next
// match, with the host's description of the save. Host-only and
// waiting-only: a running match keeps the save it started from.
func (h *Hub) handleRoomUpdateSaveData(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdateSaveDataRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_UPDATE_SAVE_DATA rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if room.State != state.RoomStateWaiting || room.QuickMatch {
		slog.Debug("ROOM_UPDATE_SAVE_DATA rejected: not waiting, or quick match",
			"room", room.ID, "state", room.State, "quick", room.QuickMatch)
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomUpdate); !ok {
		h.refuseRoomUpdate(c, room, retry)
		return
	}

	var info *state.SaveDataInfo
	if req.Enabled {
		info = &state.SaveDataInfo{
			Label: clampRunes(strings.TrimSpace(req.Label), saveDataLabelMax),
			Bytes: req.Bytes,
			Hash:  req.Hash,
		}
		// The label shows in every member's room chat: filter it like a room
		// name, but keep the save, since the label is only a description.
		if h.mod != nil {
			if term, hit := h.mod.FilterMessage(info.Label); hit {
				slog.Info("save data label blocked by filter", "user", c.user.Username, "term", term)
				info.Label = "Save data"
			}
		}
		seen := map[string]bool{}
		for _, kind := range req.Kinds {
			if saveDataKinds[kind] && !seen[kind] {
				seen[kind] = true
				info.Kinds = append(info.Kinds, kind)
			}
		}
		// A blank save (a new cartridge) holds no kinds and no bytes; any
		// other save holds both.
		if (len(info.Kinds) == 0) != (info.Bytes == 0) || info.Bytes < 0 || info.Bytes > saveDataBytesMax ||
			!isHex(info.Hash, 16) {
			slog.Debug("ROOM_UPDATE_SAVE_DATA rejected: bad description", "room", room.ID)
			return
		}
	}
	if !room.SetSaveData(info) {
		return
	}
	slog.Info("room save data updated", "room", room.ID, "enabled", req.Enabled, "by", c.user.Username)
	h.broadcastRoomState(room)
	h.noteRoomActivity(room)
}

// roomPlayersTakeSaveData reports whether every seated player can play the
// room's next match: with save data on, a client without it would refuse the
// pre-match manifest and fail the start for everyone.
func roomPlayersTakeSaveData(room *state.Room) bool {
	if room.SaveData == nil {
		return true
	}
	for _, seat := range room.Players {
		if seat.User != nil && !seat.User.SaveData {
			return false
		}
	}
	return true
}

// Game option limits. Ids are the client's own names for what an option
// changes; labels show in every member's room and in the room list. Clients
// that don't send HELLO gameOptionsMax take gameOptionsLegacyMax: a match
// with more options would fail their pre-match manifest.
const (
	gameOptionsMax       = 16
	gameOptionsLegacyMax = 8
	gameOptionIDMax      = 32
	gameOptionLabelMax   = 48
	// A stage list's code is at most 223 characters (85 stages).
	gameOptionParamMax = 256
)

// clampGameOptionsMax holds HELLO gameOptionsMax to what this server takes;
// 0 (left out) stays 0, meaning the legacy limit.
func clampGameOptionsMax(n int) int {
	if n <= 0 {
		return 0
	}
	return min(n, gameOptionsMax)
}

// gameOptionsLimit is how many game options u's client can play a match with:
// none without the capability, gameOptionsLegacyMax unless it said more.
func gameOptionsLimit(u *state.User) int {
	if !u.GameOptions {
		return 0
	}
	return max(gameOptionsLegacyMax, clampGameOptionsMax(u.GameOptionsMax))
}

// userTakesGameOptions reports whether u's client can play a match with n
// game options on.
func userTakesGameOptions(u *state.User, n int) bool {
	return n == 0 || n <= gameOptionsLimit(u)
}

// handleRoomUpdateGameOptions replaces the game options of the room's next
// match; an empty list turns them all off. Host-only and waiting-only: a
// running match keeps the options it started with. A list that breaks any rule
// is refused whole.
func (h *Hub) handleRoomUpdateGameOptions(c *Client, env protocol.Envelope) {
	var req protocol.RoomUpdateGameOptionsRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_UPDATE_GAME_OPTIONS rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if room.State != state.RoomStateWaiting || room.QuickMatch {
		slog.Debug("ROOM_UPDATE_GAME_OPTIONS rejected: not waiting, or quick match",
			"room", room.ID, "state", room.State, "quick", room.QuickMatch)
		return
	}
	opts, ok := parseGameOptions(req.Options)
	if !ok {
		slog.Debug("ROOM_UPDATE_GAME_OPTIONS rejected: bad options", "room", room.ID)
		return
	}
	preset, ok := parseGameOptionPreset(req.Preset, len(opts))
	if !ok {
		slog.Debug("ROOM_UPDATE_GAME_OPTIONS rejected: bad preset", "room", room.ID)
		return
	}
	// The labels show in every member's room and in the room list: filter
	// them like a room name.
	if h.mod != nil {
		labels := make([]string, 0, len(opts)+1)
		for _, opt := range opts {
			labels = append(labels, opt.Label)
			// Params show in the room too (a stage list's code), and so
			// does a param's name.
			if opt.Param != "" {
				labels = append(labels, opt.Param)
			}
			if opt.ParamPresetLabel != "" {
				labels = append(labels, opt.ParamPresetLabel)
			}
		}
		if preset != nil {
			labels = append(labels, preset.Label)
		}
		for _, label := range labels {
			if term, hit := h.mod.FilterMessage(label); hit {
				slog.Info("game option label blocked by filter", "user", c.user.Username, "ip", c.ip, "term", term)
				return
			}
		}
	}
	if !room.SetGameOptions(opts, preset) {
		return
	}
	ids := make([]string, 0, len(opts))
	for _, opt := range opts {
		ids = append(ids, opt.ID)
	}
	presetID := ""
	if preset != nil {
		presetID = preset.ID
	}
	slog.Info("room game options updated", "room", room.ID, "options", ids, "preset", presetID, "by", c.user.Username)
	h.broadcastRoomState(room)
	h.broadcastRoomList()
	h.noteRoomActivity(room)
}

// parseGameOptions checks the host's list and returns it as the room keeps it.
// Anything structurally wrong refuses the list instead of being fixed, so the
// room never shows options other than the ones the host's client sent.
func parseGameOptions(in []protocol.GameOption) ([]state.GameOption, bool) {
	if len(in) > gameOptionsMax {
		return nil, false
	}
	out := make([]state.GameOption, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, opt := range in {
		if !validGameOptionID(opt.ID) || seen[opt.ID] {
			return nil, false
		}
		seen[opt.ID] = true
		label := strings.TrimSpace(opt.Label)
		if !validGameOptionLabel(label) {
			return nil, false
		}
		if opt.Param != "" && !validGameOptionParam(opt.Param) {
			return nil, false
		}
		kept := state.GameOption{ID: opt.ID, Label: label, Param: opt.Param}
		// A param's name only goes with a param.
		if opt.ParamPreset != nil {
			name, ok := parseGameOptionPreset(opt.ParamPreset, len(opt.Param))
			if !ok {
				return nil, false
			}
			kept.ParamPresetID, kept.ParamPresetLabel = name.ID, name.Label
		}
		out = append(out, kept)
	}
	return out, true
}

// validGameOptionParam reports whether param matches ^[0-9A-Z-]{1,256}$: a
// short code, the shape a stage list's share code has. What it means
// is the clients' business.
func validGameOptionParam(param string) bool {
	if len(param) == 0 || len(param) > gameOptionParamMax {
		return false
	}
	for i := 0; i < len(param); i++ {
		c := param[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || c == '-') {
			return false
		}
	}
	return true
}

// parseGameOptionPreset checks the preset the host says its options make up,
// under the same rules as an option. None is fine; one naming no options isn't.
func parseGameOptionPreset(in *protocol.GameOptionPreset, options int) (*state.GameOptionPreset, bool) {
	if in == nil {
		return nil, true
	}
	label := strings.TrimSpace(in.Label)
	if options == 0 || !validGameOptionID(in.ID) || !validGameOptionLabel(label) {
		return nil, false
	}
	return &state.GameOptionPreset{ID: in.ID, Label: label}, true
}

// validGameOptionID reports whether id matches ^[a-z0-9-]{1,32}$.
func validGameOptionID(id string) bool {
	if len(id) == 0 || len(id) > gameOptionIDMax {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

// validGameOptionLabel reports whether a trimmed label can be shown as it is:
// 1-48 characters on one line, with nothing cleanText would change. U+FFFD
// is refused too, since the JSON decoder puts it where the client sent bytes
// that aren't UTF-8.
func validGameOptionLabel(label string) bool {
	n := utf8.RuneCountInString(label)
	if n == 0 || n > gameOptionLabelMax || cleanText(label) != label {
		return false
	}
	for _, r := range label {
		if unicode.IsControl(r) || r == ' ' || r == ' ' || r == utf8.RuneError {
			return false
		}
	}
	return true
}

// roomPlayersTakeGameOptions reports whether every seated player can play the
// room's next match: with game options on, a client without them, or one that
// takes fewer than are on, would refuse the pre-match manifest and fail the
// start for everyone.
func roomPlayersTakeGameOptions(room *state.Room) bool {
	n := len(room.GameOptionList())
	for _, seat := range room.Players {
		if seat.User != nil && !userTakesGameOptions(seat.User, n) {
			return false
		}
	}
	return true
}

// gameOptionsPayload is the wire form of a room's game options; nil when none
// are on, so the field is left out.
func gameOptionsPayload(opts []state.GameOption) []protocol.GameOption {
	if len(opts) == 0 {
		return nil
	}
	out := make([]protocol.GameOption, len(opts))
	for i, opt := range opts {
		out[i] = protocol.GameOption{ID: opt.ID, Label: opt.Label, Param: opt.Param}
		if opt.ParamPresetID != "" {
			out[i].ParamPreset = &protocol.GameOptionPreset{ID: opt.ParamPresetID, Label: opt.ParamPresetLabel}
		}
	}
	return out
}

// gameOptionsPresetPayload is the wire form of a room's preset; nil for none.
func gameOptionsPresetPayload(preset *state.GameOptionPreset) *protocol.GameOptionPreset {
	if preset == nil {
		return nil
	}
	return &protocol.GameOptionPreset{ID: preset.ID, Label: preset.Label}
}

// clampRunes caps s at n characters without splitting one.
func clampRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) > n {
		return string(runes[:n])
	}
	return s
}

func isHex(s string, length int) bool {
	if len(s) != length {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// handleRoomSwapSlots lets the host re-order players by exchanging two seats
// (P1-P4). Host-only. Either slot may be empty (the occupied player just moves
// to it). While a match runs, only seats nobody in it sits in: a player's port
// moves with MATCH_RESEAT. Rebroadcasts ROOM_STATE.
func (h *Hub) handleRoomSwapSlots(c *Client, env protocol.Envelope) {
	var req protocol.RoomSwapSlotsRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_SWAP_SLOTS rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	if match := roomMatch(room); match != nil {
		h.endStaleAdmission(room, match)
	}
	if room.State != state.RoomStateWaiting && !waitingSeatsMovable(room, req.SlotA, req.SlotB) {
		slog.Debug("ROOM_SWAP_SLOTS rejected: players of the match, or a hand-off running",
			"room", room.ID, "state", room.State, "a", req.SlotA, "b", req.SlotB)
		h.resendRoomState(c, room)
		return
	}
	if req.SlotA < 1 || req.SlotA > room.MaxPlayers ||
		req.SlotB < 1 || req.SlotB > room.MaxPlayers || req.SlotA == req.SlotB {
		slog.Debug("ROOM_SWAP_SLOTS rejected: invalid slots", "room", room.ID, "a", req.SlotA, "b", req.SlotB)
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomUpdate); !ok {
		h.refuseRoomUpdate(c, room, retry)
		return
	}
	hadPort := matchHasPortsFor(room, 1)
	if !room.SwapSlots(req.SlotA, req.SlotB) {
		return // both slots empty — nothing changed, skip the rebroadcast
	}
	slog.Info("room slots swapped", "room", room.ID, "a", req.SlotA, "b", req.SlotB, "by", c.user.Username)
	h.broadcastRoomState(room)
	if matchHasPortsFor(room, 1) != hadPort {
		h.broadcastRoomList() // someone new can join the match now, or no longer
	}
	h.noteRoomActivity(room)
}

// waitingSeatsMovable reports whether the host may exchange two seats of a room
// whose match is running: nobody in the match sits in either, and no hand-off
// is running, which adds its joiner on the port they sat in when it began.
func waitingSeatsMovable(room *state.Room, slotA, slotB int) bool {
	match := roomMatch(room)
	if room.QuickMatch || room.State != state.RoomStateInGame || match == nil || match.AdmissionRunning() {
		return false
	}
	return !room.PlayedIn(slotA, slotB)
}

// handleRoomKick lets the host remove another player from the room (and the
// in-progress match, if any). Reuses removeUserFromRoom, so the target gets a
// ROOM_LEFT{reason:"kicked"} and remaining players get MATCH_PEER_LEFT. Kicking
// one player on a PC kicks all of them.
func (h *Hub) handleRoomKick(c *Client, env protocol.Envelope) {
	var req protocol.RoomKickRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	if room.Host == nil || room.Host.ID != c.user.ID {
		slog.Debug("ROOM_KICK rejected: not host", "user", c.user.Username, "room", room.ID)
		return
	}
	target := h.state.GetUser(req.UserID)
	if target == nil {
		return
	}
	owner := target.Primary()
	if recipient := h.getClient(owner.ID); recipient != nil {
		recipient.roomInviteMu.Lock()
		defer recipient.roomInviteMu.Unlock()
	}
	if target.CurrentRoom != room {
		slog.Debug("ROOM_KICK rejected: target not in this room",
			"host", c.user.Username, "target", req.UserID, "room", room.ID)
		return
	}
	if owner.ID == c.user.ID {
		return // host can't kick themselves, or anyone on their own PC
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionLobbyUpdate); !ok {
		h.refusalNotice(c, ratelimit.ActionLobbyUpdate, tooFast("You're removing players too fast.", retry))
		return
	}
	slog.Info("room kick", "host", c.user.Username, "target", target.Username, "room", room.ID)
	h.modlog.Event(modlog.Event{Type: modlog.EventRoomKick, RoomID: room.ID, Name: target.Username,
		IP: target.PublicIP, Text: c.user.Username + " (host) kicked " + target.Username})
	for _, u := range target.Group() {
		room.MarkKicked(u.ID, u.Username)
	}
	for _, ch := range h.challenges.takeWhere(func(ch *challenge) bool {
		return ch.roomID == room.ID && ch.to.Primary() == owner
	}) {
		h.finishChallenge(ch, protocol.ChallengeCancelled)
	}
	h.removeUserFromRoom(target, room, "kicked")
}

// startMatchInRoom is the shared match-creation path used by both the
// host-driven ROOM_START flow and the auto-started Quick Match flow.
// Callers are responsible for any validation that should happen first.
func (h *Hub) startMatchInRoom(room *state.Room, initiator string) {
	// Playing takes everyone seated out of any challenge they were part of.
	for _, seat := range room.Players {
		if seat.User != nil && seat.User.Owner == nil {
			h.endChallengesFor(seat.User, protocol.ChallengeBusy)
		}
	}

	match := &state.Match{
		ID:        h.state.NextMatchID(),
		RoomID:    room.ID,
		StartedAt: time.Now(),
		State:     state.MatchStateConnecting,
		Seats:     matchSeatsFor(room),
	}

	peers := make([]protocol.MatchPeer, 0, len(room.Players))
	sparePorts := sparePortsFor(room)
	match.Ports = max(match.Seats, sparePorts)
	for _, seat := range room.Players {
		if seat.User == nil {
			continue
		}
		// Clients emulate up to the highest occupied seat when the match
		// has no spare ports.
		match.Ports = max(match.Ports, seat.Slot)
		match.Players = append(match.Players, seat.User)
		seat.User.CurrentMatch = match
		seat.User.SetState(state.UserStatePlaying)

		peers = append(peers, matchPeerFor(seat.User, seat.Slot))
	}

	h.state.AddMatch(match)
	room.MarkStarted()
	room.SetState(state.RoomStateInGame)
	h.logGameStarted(room, match)
	h.noteMatchBegan(room, match)

	// Push the new room state first so clients know we've left "waiting".
	h.broadcastRoomState(room)

	settings := h.cfg()
	payload := protocol.MatchBeginPayload{
		MatchID:             match.ID,
		Peers:               peers,
		KeyframeIntervalSec: settings.LiveReplayKeyframeSeconds,
		KeyframeOnDemand:    settings.LiveReplayKeyframeOnDemand,
		Seats:               match.Seats,
	}
	if sparePorts > 0 {
		payload.Seats = match.Ports
		payload.UnplugsPorts = true
	}
	h.broadcastToRoom(room, protocol.TypeMatchBegin, payload)

	// Update the rooms list — room is no longer joinable.
	h.broadcastRoomList()

	// Presence updates so other users see "playing" instead of "in_room".
	for _, u := range match.Players {
		h.broadcastPresenceUpdated(u)
	}

	slog.Info("match started",
		"id", match.ID, "room", room.ID, "players", len(peers),
		"initiator", initiator)
}

// seatUser and unseatUser are the ONLY code allowed to change room
// membership. "Who is in what room" is double-booked — the room's seat list
// and the user's CurrentRoom pointer — and every ghost-room bug so far has
// been those two diverging because some handler updated one without the
// other. Funneling every change through this pair makes the divergence
// unrepresentable: seatUser refuses (loudly) to seat a user whose pointer is
// already set elsewhere, and unseatUser always clears both sides together.
//
// seatUser seats u's local players with u, all of them or none, in the lowest
// free slots. Only u takes state st; hosting is the owner's.
func (h *Hub) seatUser(u *state.User, room *state.Room, st state.UserState) error {
	if u.CurrentRoom == room {
		return nil // already seated here; never double-seat
	}
	group := u.Group()
	for _, member := range group {
		if member.CurrentRoom != nil {
			slog.Warn("seatUser refused: user already in a room",
				"user", member.Username, "in_room", member.CurrentRoom.ID, "target_room", room.ID)
			return state.ErrAlreadyInRoom
		}
	}
	if err := room.AddPlayers(group); err != nil {
		return err
	}
	for _, member := range group {
		member.CurrentRoom = room
		if member == u {
			member.SetState(st)
		} else {
			member.SetState(state.UserStateInRoom)
		}
	}
	return nil
}

func (h *Hub) unseatUser(u *state.User, room *state.Room) {
	room.RemovePlayer(u.ID)
	u.CurrentRoom = nil
	u.CurrentMatch = nil
	h.broadcasts.settleLobbyState(u)
}

// removeUserFromRoom handles the bookkeeping for a user leaving a room
// (by ROOM_LEAVE, by disconnect, or by host dissolving). reason is informational
// for log lines and propagated when notifying peers of in-game departures.
// Everyone on a PC leaves together, whichever of them u names.
func (h *Hub) removeUserFromRoom(u *state.User, room *state.Room, reason string) {
	u = u.Primary()
	group := u.Group()

	// A member leaving while the host adds them to the match cancels it.
	h.abortAdmissionFor(room, u, protocol.ReasonJoinerLeft)

	// If the room is mid-match, also notify peers via MATCH_PEER_LEFT so they
	// can drop emulation. Do this BEFORE we remove the player from the seat list.
	var matchID uint64
	if room.State == state.RoomStateInGame && u.CurrentMatch != nil {
		matchID = u.CurrentMatch.ID
		if room.Host != nil && room.Host.ID == u.ID {
			// the host takes the match with them (logged before their own leave)
			h.modlog.GameEnded(matchID, gameEndReason(room, reason))
		}
		for _, member := range group {
			h.broadcastMatchPeerLeft(room, member, matchID, reason)
		}
	}

	for _, member := range group {
		h.unseatUser(member, room)
	}

	// Dissolve only when the host leaves — the host owns the room. Any
	// non-host drop leaves the room intact regardless of remaining seat count;
	// the surviving players (even just the host alone) keep playing and the
	// host can end the room themselves when they're done. GekkoNet feeds zero
	// input for the dropped actor(s) so the abandoned slots simply go idle.
	dissolve := room.Host != nil && room.Host.ID == u.ID
	// Two paths can end a room at once (its host leaving as an idle close
	// runs, say): only the first tells its members and removes it.
	alreadyClosed := dissolve && !room.MarkClosed()
	if dissolve && !alreadyClosed {
		slog.Info("dissolving room",
			"id", room.ID, "trigger", u.Username, "reason", reason,
			"remaining_seats", len(room.Players))
		// Members normally see "host_left"; a moderator or idle close is
		// surfaced as its own reason so clients can attribute it correctly.
		memberReason := "host_left"
		if reason == "admin_closed" || reason == protocol.ReasonIdle {
			memberReason = reason
		}
		// Snapshot first: unseatUser mutates room.Players while we iterate.
		seats := append([]*state.RoomSeat(nil), room.Players...)
		for _, seat := range seats {
			if seat.User == nil {
				continue
			}
			member := seat.User
			h.unseatUser(member, room)
			h.broadcastPresenceUpdated(member)
			sendRoomLeft(member, memberReason)
		}
		h.state.RemoveRoom(room.ID)
		if matchID != 0 {
			h.state.RemoveMatch(matchID)
		}
		h.idle.forget(room)
		h.logRoomLeft(room, u, reason)
		name := room.GetName()
		h.modlog.RoomClosed(room.ID, name, gameEndReason(room, reason),
			"Room \""+name+"\" closed: "+roomClosedText(reason))
	} else if !dissolve {
		h.logRoomLeft(room, u, reason)
		// Otherwise the room still exists; push updated state to remaining members.
		h.broadcastRoomState(room)
		h.noteRoomActivity(room)
	}

	// End any broadcast tied to the match this user just left. A host-dissolve
	// ends it for everyone; otherwise it only ends if this user was the one
	// broadcasting (the stream dies with them).
	if matchID != 0 {
		if dissolve {
			h.broadcasts.endByMatch(matchID)
		} else {
			h.broadcasts.endIfBroadcaster(matchID, u.ID)
		}
	}

	h.broadcastRoomList()
	for _, member := range group {
		h.broadcastPresenceUpdated(member)
	}

	// Always tell the leaving user so their client can dismiss the room UI.
	// In the dissolve loop above we explicitly skipped u; in the non-dissolve
	// branch nobody sent to u. Either way, u needs the ROOM_LEFT envelope.
	// For host-disconnect cleanup, u.Send may be on a dying queue — the
	// non-blocking select inside sendRoomLeft makes that harmless.
	sendRoomLeft(u, reason)
}

// sendRoomLeft pushes a ROOM_LEFT envelope to one user. reason lets the client
// distinguish a self-leave from being kicked or the host dissolving the room.
// A local player has no client to tell; its owner's ROOM_LEFT covers it.
func sendRoomLeft(u *state.User, reason string) {
	if u == nil || u.Owner != nil {
		return
	}
	if u.Send == nil {
		slog.Warn("sendRoomLeft: user has no send channel", "user", u.Username, "id", u.ID)
		return
	}
	env, err := json.Marshal(protocol.Envelope{
		Type: protocol.TypeRoomLeft,
		Data: mustMarshal(protocol.RoomLeftPayload{Reason: reason}),
	})
	if err != nil {
		return
	}
	select {
	case u.Send <- env:
		slog.Debug("sendRoomLeft delivered", "user", u.Username, "id", u.ID)
	default:
		// a client that sends ROOM_LEAVE without reading would log this at will
		if log, more := roomLeaveLog.Allow("dropped " + u.Username); log {
			slog.Warn("sendRoomLeft dropped (channel full)", "user", u.Username, "id", u.ID, "more_since_last_line", more)
		}
	}
}

// broadcastMatchPeerLeft notifies every player in the room EXCEPT departing
// that the named user has left their active match.
func (h *Hub) broadcastMatchPeerLeft(room *state.Room, departing *state.User, matchID uint64, reason string) {
	// Look up the departing user's seat before the caller removes them.
	// Slot is informational for clients ("P3 dropped — controller goes idle").
	departingSlot := 0
	for _, seat := range room.Players {
		if seat.User != nil && seat.User.ID == departing.ID {
			departingSlot = seat.Slot
			break
		}
	}
	payload := protocol.MatchPeerLeftPayload{
		MatchID:  matchID,
		UserID:   departing.ID,
		Username: departing.Username,
		Reason:   reason,
		Slot:     departingSlot,
	}
	envBytes, err := json.Marshal(protocol.Envelope{
		Type: protocol.TypeMatchPeerLeft,
		Data: mustMarshal(payload),
	})
	if err != nil {
		return
	}
	for _, seat := range room.Players {
		if seat.User == nil || seat.User.Primary() == departing.Primary() || seat.User.Send == nil {
			continue
		}
		select {
		case seat.User.Send <- envBytes:
		default:
		}
	}

	// Also announce the drop as a chat line attributed to the departing player so
	// the whole room (and the in-game overlay) sees who left, in their own voice.
	// Skip kicks — those carry their own host-removal notice, and a kicked player
	// didn't choose to drop. This is the single chokepoint every drop funnels
	// through (Drop Game, Leave mid-match, window-close, disconnect), so it fires
	// once per drop regardless of how the player left. Nor when the lobby
	// closed an idle room: nobody dropped.
	if reason != "kicked" && reason != protocol.ReasonIdle {
		h.sendRoomChatAs(room, departing, "I dropped from the game.")
	}
	h.modlog.GamePlayerLeft(matchID, departing.ID, reason)
}

// sendRoomChatAs pushes a chat line to a room attributed to a specific user, so
// it renders exactly like a message that user typed.
func (h *Hub) sendRoomChatAs(room *state.Room, u *state.User, message string) {
	h.broadcastToRoom(room, protocol.TypeChatMsg, protocol.ChatMsgPayload{
		Channel:      channelRoom,
		FromUserID:   u.ID,
		FromUsername: u.Username,
		Message:      message,
		ServerTime:   nowMs(),
	})
}

// handleMatchFinished is the client's "drop" report — user stops playing but
// stays seated in the room. Behavior depends on who dropped:
//
//   - Non-host drop: just clear their match association and tell the other
//     seats via MATCH_PEER_LEFT. The match continues for everyone else.
//   - Host drop: end the match for everyone. Room reverts to waiting, every
//     seat's CurrentMatch is cleared. Surviving clients see the ROOM_STATE
//     flip and tear down their own emulation locally. Nobody leaves the room.
//
// A PC's local players drop with it.
//
// Dropping the room itself happens via ROOM_LEAVE, not MATCH_FINISHED.
func (h *Hub) handleMatchFinished(c *Client, env protocol.Envelope) {
	_ = env
	room := c.user.CurrentRoom
	match := c.user.CurrentMatch
	if room == nil || match == nil {
		// Second-call idempotency (notifyEmulationFinished follows the
		// click-side reportMatchFinished and re-fires once emu actually stops).
		return
	}

	isHost := room.Host != nil && room.Host.ID == c.user.ID
	slog.Info("match drop", "match", match.ID, "user", c.user.Username, "room", room.ID, "host", isHost)
	if isHost {
		h.modlog.GameEnded(match.ID, modlog.EndFinished)
	}

	group := c.user.Group()

	// Tell the other room members the dropper is out. Informational only —
	// the dropper's seat row stays in the player list.
	for _, u := range group {
		h.broadcastMatchPeerLeft(room, u, match.ID, "dropped")
	}

	// Dropper exits the match but stays seated.
	for _, u := range group {
		u.CurrentMatch = nil
		u.SetState(state.UserStateInRoom)
		h.broadcastPresenceUpdated(u)
	}

	// If the dropper was the one broadcasting, the stream dies with them.
	if h.broadcasts.endIfBroadcaster(match.ID, c.user.ID) {
		h.broadcastRoomList()
	}

	if !isHost {
		// Non-host drop: match keeps running for the rest of the seats. The
		// room shows the dropper as out of it, so the host can move them, take
		// their seat's place away, or add them back with late join on. A quick
		// match room's host can do none of that, so it isn't told.
		if !room.QuickMatch {
			h.broadcastRoomState(room)
		}
		return
	}

	// Host drop ends the match. Room reverts to waiting; everyone stays
	// seated. Each surviving client's onRoomStateChanged detects the
	// in_game → waiting transition and tears down their own emulation.
	if admit := match.CurrentAdmission(); admit != nil {
		h.abortAdmission(room, match, admit.ID, "match_over", 0)
	}
	match.SetState(state.MatchStateFinished)
	h.state.RemoveMatch(match.ID)
	h.broadcasts.endByMatch(match.ID) // host ended the match → stop any broadcast
	room.SetState(state.RoomStateWaiting)
	h.noteMatchEnded(room)
	for _, seat := range room.Players {
		if seat.User == nil || seat.User.Primary() == c.user {
			continue
		}
		seat.User.CurrentMatch = nil
		seat.User.SetState(state.UserStateInRoom)
		h.broadcastPresenceUpdated(seat.User)
	}
	h.broadcastRoomState(room)
	h.broadcastRoomList()
}

// handleMatchConnected transitions the match from "connecting" to "active".
// Idempotent — multiple clients reporting it is fine; only the first wins.
func (h *Hub) handleMatchConnected(c *Client, env protocol.Envelope) {
	_ = env
	match := c.user.CurrentMatch
	if match == nil {
		return
	}
	if match.GetState() == state.MatchStateConnecting {
		match.SetState(state.MatchStateActive)
		slog.Info("match active", "id", match.ID, "by", c.user.Username)
	}
	h.modlog.GameConnected(match.ID)
}

// handleMatchPunchFailed lets a client report that its punch attempt to a peer
// timed out. For now we just log it; the user-facing "Close Game" path will
// fire MATCH_FINISHED separately to tear down the room.
func (h *Hub) handleMatchPunchFailed(c *Client, env protocol.Envelope) {
	var req protocol.MatchPeerEventRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	// A client can send this at will, so its log line is throttled per IP.
	if log, more := punchFailLog.Allow(c.ip); log {
		slog.Warn("match punch failed", "match", req.MatchID, "peer", req.PeerUserID,
			"reporter", c.user.Username, "more_since_last_line", more)
	}
	if m := c.user.CurrentMatch; m != nil && m.ID == req.MatchID {
		peer := ""
		if u := h.state.GetUser(req.PeerUserID); u != nil {
			peer = u.Username
		}
		h.modlog.GamePunchFailed(req.MatchID, c.user.Username, peer)
	}
}

func (h *Hub) buildRoomListPayload() protocol.RoomListPayload {
	rooms := h.state.ListRooms()
	payload := protocol.RoomListPayload{
		Rooms: make([]protocol.RoomSummary, 0, len(rooms)),
	}
	for _, r := range rooms {
		id, hostID, name, players, max, st := r.Snapshot()
		hostName := ""
		if r.Host != nil {
			hostName = r.Host.Username
		}
		matchID, broadcasting, viewerIDs := h.broadcasts.roomBroadcastViewers(id)
		maxPing, wiredOnly := h.joinLimits(r)
		payload.Rooms = append(payload.Rooms, protocol.RoomSummary{
			ID:       id,
			Name:     name,
			HostID:   hostID,
			HostName: hostName,
			Rom: protocol.RomInfo{
				Name:   r.RomName,
				MD5:    r.RomMD5,
				Region: r.RomRegion,
			},
			Players:           players,
			MaxPlayers:        max,
			State:             string(st),
			HasPasswd:         r.Password != "",
			PlayerNames:       r.PlayerUsernames(),
			StartedAt:         r.StartedAtUnixMs(),
			Broadcasting:      broadcasting,
			MatchID:           matchID,
			ViewerCount:       len(viewerIDs),
			ViewerIDs:         viewerIDs,
			LateJoin:          !r.Private && matchHasPortsFor(r, 1),
			Private:           r.Private,
			MaxPing:           maxPing,
			WiredOnly:         wiredOnly,
			GameOptions:       gameOptionsPayload(r.GameOptionList()),
			GameOptionsPreset: gameOptionsPresetPayload(r.GameOptionsPresetInfo()),
		})
	}
	return payload
}

// broadcastRoomState sends the full room state to every user currently in it.
func (h *Hub) broadcastRoomState(room *state.Room) {
	h.broadcastToRoom(room, protocol.TypeRoomState, h.roomState(room))
}

// broadcastToRoom sends a message to every seated player in the given room.
// Spectators are not included for now (none yet).
func (h *Hub) broadcastToRoom(room *state.Room, msgType string, data any) {
	envBytes, err := json.Marshal(protocol.Envelope{
		Type: msgType,
		Data: mustMarshal(data),
	})
	if err != nil {
		return
	}
	for _, seat := range room.Players {
		if seat.User == nil || seat.User.Send == nil {
			continue
		}
		select {
		case seat.User.Send <- envBytes:
		default:
		}
	}
}

// roomState is ROOM_STATE (and ROOM_JOIN_OK) for room as players see it:
// roomStatePayload, with only the join limits lobby.json allows. Send this.
func (h *Hub) roomState(r *state.Room) protocol.RoomStatePayload {
	out := roomStatePayload(r)
	if out.JoinLimits != nil {
		maxPing, wiredOnly := h.joinLimits(r)
		out.JoinLimits = &protocol.RoomJoinLimitsPayload{MaxPing: maxPing, WiredOnly: wiredOnly}
	}
	return out
}

// roomStatePayload is room r as it's stored, join limits lobby.json may have
// turned off included. Players are sent roomState.
func roomStatePayload(r *state.Room) protocol.RoomStatePayload {
	out := protocol.RoomStatePayload{
		ID:                r.ID,
		Name:              r.GetName(),
		MaxPlayers:        r.MaxPlayers,
		Delay:             r.Delay,
		Prediction:        r.Prediction,
		Pacing:            r.Pacing,
		DelayAuto:         r.DelayAuto,
		PredictionAuto:    r.PredictionAuto,
		LiveReplayEnabled: r.LiveReplayEnabled,
		InGameSettings:    true,
		LateJoin:          roomAcceptsLateJoin(r),
		Reseat:            roomAcceptsReseat(r),
		CanStartAlone:     roomCanStartAlone(r),
		Private:           r.Private,
		Resizable:         roomResizable(r),
		Renamable:         roomRenamable(r),
		GameOptions:       gameOptionsPayload(r.GameOptionList()),
		GameOptionsPreset: gameOptionsPresetPayload(r.GameOptionsPresetInfo()),
		Rom: protocol.RomInfo{
			Name:   r.RomName,
			MD5:    r.RomMD5,
			Region: r.RomRegion,
		},
		State: string(r.State),
	}
	if m := roomMatch(r); m != nil && r.State == state.RoomStateInGame {
		out.SeatsInGame = !r.QuickMatch
		out.MatchPorts = m.Ports
		if !r.QuickMatch {
			switchable := m.Seats > 0
			out.LateJoinSwitchable = &switchable
		}
	}
	if r.Host != nil {
		out.HostID = r.Host.ID
	}
	if !r.QuickMatch {
		out.GameOptionsOffered = true
		out.GameOptionsMax = gameOptionsMax
		out.GameOptionParams = true
		enabled := r.LateJoinOn()
		out.LateJoinEnabled = &enabled
		out.SaveData = &protocol.RoomSaveDataPayload{}
		if r.SaveData != nil {
			out.SaveData = &protocol.RoomSaveDataPayload{
				Enabled: true,
				Label:   r.SaveData.Label,
				Kinds:   r.SaveData.Kinds,
				Bytes:   r.SaveData.Bytes,
				Hash:    r.SaveData.Hash,
			}
		}
		if !r.Private {
			maxPing, wiredOnly := r.JoinLimits()
			out.JoinLimits = &protocol.RoomJoinLimitsPayload{MaxPing: maxPing, WiredOnly: wiredOnly}
		}
	}
	for _, seat := range r.Players {
		if seat.User == nil {
			continue
		}
		out.Players = append(out.Players, protocol.RoomSeatPayload{
			UserID:           seat.User.ID,
			Username:         seat.User.Username,
			Slot:             seat.Slot,
			FrameDelay:       seat.FrameDelay,
			DelayAuto:        seat.DelayAuto,
			PredictionWindow: r.Prediction,
			PredictionAuto:   r.PredictionAuto,
			ICESupported:     seat.User.ICESupported,
			InMatch:          seat.User.CurrentMatch != nil,
			LateJoin:         canLateJoin(seat.User),
			PeerID:           seat.User.Primary().ID,
			SaveData:         seat.User.SaveData,
			GameOptions:      seat.User.GameOptions,
			GameOptionsMax:   gameOptionsLimit(seat.User),
		})
	}
	return out
}

func mustMarshal(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

func (c *Client) sendRoomCreateFail(id, reason string) {
	c.sendEnvelope(protocol.TypeRoomCreateFail, id, protocol.RoomJoinFailPayload{Reason: reason})
}

// broadcastPresenceUpdated emits one PRESENCE_DELTA with the users in "updated".
func (h *Hub) broadcastPresenceUpdated(users ...*state.User) {
	updated := make([]protocol.PresenceUser, 0, len(users))
	for _, u := range users {
		updated = append(updated, h.presenceUserFromState(u))
	}
	h.broadcastToAll(protocol.TypePresenceDelta, protocol.PresenceDeltaPayload{Updated: updated}, 0)
}
