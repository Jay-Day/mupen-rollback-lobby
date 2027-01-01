package ws

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/ratelimit"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// Late join: a room member who isn't in the running match (they joined the
// room mid-match, or dropped out of it) can be added by the host. Every client
// already emulates one controller port per seat (MatchBeginPayload.Seats), so
// the joiner takes over an idle controller instead of changing the machine.
//
// The hand-off itself is peer to peer; the server only checks and routes it:
//
//	host   MATCH_ADMIT                → server: MATCH_ADMIT_BEGIN → players, joiner
//	host   manifest (chunked)         → joiner   (pre-match settings)
//	joiner ready                      → host     (booted, connected to every player)
//	host   cut {frame}                → players  (stop at that frame)
//	player cut_ready {ok}             → host
//	host   state (chunked)            → joiner   (the game at the cut)
//	host   go                         → players, joiner; the server commits the join
//	anyone abort                      → everyone else involved
//
// A hand-off adds a whole PC: adding any of its players adds all of them, and
// the owner's client speaks for them. Admission.Joiner is that owner.
//
// Only one hand-off runs per match. A stale one (the host's client vanished
// mid-way without the room dissolving) is replaced after admitStaleAfter.

const (
	admitStaleAfter    = 90 * time.Second
	admitMaxChunkB64   = 700 * 1024 // stays under the 1 MiB WebSocket read limit
	admitMaxChunkCount = 256

	// The most one hand-off relays of each chunked step, as the clients cap
	// them on arrival: the pre-match settings (the size a broadcast's may be)
	// and the encoded game state (the size a keyframe may be). A host that
	// sends more is ending the hand-off, not completing it.
	admitMaxManifestBytes = 512 * 1024
	admitMaxStateBytes    = maxKeyframeBytes
)

// admitRelayLimit is the base64 size one hand-off may relay for a chunked
// step. A blob is split anywhere, so every chunk may carry its own padding.
func admitRelayLimit(step string) int {
	raw := admitMaxStateBytes
	if step == protocol.AdmitStepManifest {
		raw = admitMaxManifestBytes
	}
	return base64.StdEncoding.EncodedLen(raw) + 4*admitMaxChunkCount
}

var admitIDs atomic.Uint64

// canLateJoin reports whether u's client can take part in a hand-off.
func canLateJoin(u *state.User) bool {
	return u != nil && u.LateJoin && u.ICESupported
}

// roomMatch returns the room's running match. The host is always in it: a
// host drop ends the match and a host leave dissolves the room.
func roomMatch(room *state.Room) *state.Match {
	if room == nil {
		return nil
	}
	host := room.Host
	if host == nil {
		return nil
	}
	m := host.CurrentMatch
	if m == nil || m.RoomID != room.ID {
		return nil
	}
	return m
}

// lateJoinMatch returns the room's running match if it can take more players,
// otherwise nil. The host can end the match at any moment on their own
// goroutine, so callers use what this returned instead of looking it up again.
func lateJoinMatch(room *state.Room) *state.Match {
	if room == nil || room.QuickMatch || room.State != state.RoomStateInGame || !room.LateJoinOn() {
		return nil
	}
	if m := roomMatch(room); m != nil && m.Seats > 0 {
		return m
	}
	return nil
}

// roomAcceptsLateJoin reports whether the room's running match can take more
// players.
func roomAcceptsLateJoin(room *state.Room) bool {
	return lateJoinMatch(room) != nil
}

// matchHasPortsFor reports whether n more players could be added to the room's
// running match from the seats free now. A room grown since the match started
// can have seats past the match's ports, and those are for the next match.
func matchHasPortsFor(room *state.Room, n int) bool {
	m := lateJoinMatch(room)
	return m != nil && room.FreePorts(m.Seats) >= n
}

// sparePortsFor is how many ports a new match gets when the spare ones can be
// unplugged, so the game doesn't see them: every seat the room has, or all a
// game has when the host may add seats while it runs. Late joiners take them,
// and with late join on or off the host can move players to them. 0 when
// somebody's client can't do that.
func sparePortsFor(room *state.Room) int {
	if room.QuickMatch || !roomUnplugsPorts(room) {
		return 0
	}
	for _, u := range room.SeatedUsers() {
		if !canReseat(u) {
			return 0
		}
	}
	if roomResizable(room) {
		return maxRoomPlayers
	}
	return room.MaxPlayers
}

// matchSeatsFor is how many ports of a new match late joiners may take while
// late join is on. 0 when they never can: somebody's client can't take part in
// a hand-off, or late join is off and the match gets no spare ports, so turning
// it on later would have none to offer.
func matchSeatsFor(room *state.Room) int {
	if room.QuickMatch || room.MaxPlayers < 2 {
		return 0
	}
	for _, seat := range room.Players {
		if seat.User == nil || !canLateJoin(seat.User) {
			return 0
		}
	}
	spare := sparePortsFor(room)
	if spare == 0 && !room.LateJoinOn() {
		return 0
	}
	return max(room.MaxPlayers, spare)
}

// roomUnplugsPorts reports whether everyone seated can play a match with
// nothing plugged into the ports without a player.
func roomUnplugsPorts(room *state.Room) bool {
	for _, u := range room.SeatedUsers() {
		if !u.UnplugsPorts {
			return false
		}
	}
	return true
}

// roomCanStartAlone reports whether the host may start with nobody else seated.
// Only a match that can take late joiners qualifies; otherwise nobody could ever
// join it.
func roomCanStartAlone(room *state.Room) bool {
	return room.LateJoinOn() && matchSeatsFor(room) > 0
}

func matchPeerFor(u *state.User, slot int) protocol.MatchPeer {
	ip, port := u.Primary().GetUDPEndpoint()
	return protocol.MatchPeer{
		UserID:       u.ID,
		Username:     u.Username,
		PublicIP:     ip,
		PublicPort:   port,
		LocalIP:      u.LocalIP,
		Slot:         slot,
		ICESupported: u.ICESupported,
		PeerID:       u.Primary().ID,
	}
}

func seatSlotOf(room *state.Room, u *state.User) int {
	for _, seat := range room.Players {
		if seat.User != nil && seat.User.ID == u.ID {
			return seat.Slot
		}
	}
	return 0
}

// activeMatchPlayers is everyone still playing in m, in seat order.
func activeMatchPlayers(room *state.Room, m *state.Match) []*state.RoomSeat {
	var out []*state.RoomSeat
	for _, seat := range room.Players {
		if seat.User != nil && seat.User.CurrentMatch == m {
			out = append(out, seat)
		}
	}
	return out
}

func (c *Client) sendMatchAdmitFail(matchID, userID uint64, reason string) {
	c.sendEnvelope(protocol.TypeMatchAdmitFail, "", protocol.MatchAdmitFailPayload{
		MatchID: matchID, UserID: userID, Reason: reason,
	})
}

func sendEnvelopeTo(u *state.User, msgType string, data any) {
	if u == nil || u.Send == nil {
		return
	}
	env, err := json.Marshal(protocol.Envelope{Type: msgType, Data: mustMarshal(data)})
	if err != nil {
		return
	}
	select {
	case u.Send <- env:
	default:
		// a host can send hand-off chunks faster than a joiner reads them
		if log, more := lateJoinDropLog.Allow(u.Username); log {
			slog.Warn("late join message dropped (channel full)", "user", u.Username, "type", msgType,
				"more_since_last_line", more)
		}
	}
}

// endStaleAdmission gives up on a hand-off that never finished, so it doesn't
// hold up whatever the host does next.
func (h *Hub) endStaleAdmission(room *state.Room, match *state.Match) {
	if old := match.CurrentAdmission(); old != nil && time.Since(old.StartedAt) > admitStaleAfter {
		h.abortAdmission(room, match, old.ID, "timeout", 0)
	}
}

func (h *Hub) handleMatchAdmit(c *Client, env protocol.Envelope) {
	var req protocol.MatchAdmitRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	match := c.user.CurrentMatch
	if room == nil || match == nil || match.ID != req.MatchID ||
		room.Host == nil || room.Host.ID != c.user.ID {
		c.sendMatchAdmitFail(req.MatchID, req.UserID, protocol.ReasonNotAuthorized)
		return
	}
	if !roomAcceptsLateJoin(room) || !canLateJoin(c.user) {
		c.sendMatchAdmitFail(req.MatchID, req.UserID, protocol.ReasonLateJoinUnsupported)
		return
	}

	var joiner *state.User
	for _, seat := range room.Players {
		if seat.User != nil && seat.User.ID == req.UserID {
			joiner = seat.User.Primary()
		}
	}
	if joiner == nil {
		c.sendMatchAdmitFail(req.MatchID, req.UserID, protocol.ReasonNotWaiting)
		return
	}
	joinerSlot := seatSlotOf(room, joiner)
	joiners := make([]protocol.MatchPeer, 0, maxPlayersPerPC)
	for _, u := range joiner.Group() {
		if u.CurrentMatch != nil {
			c.sendMatchAdmitFail(req.MatchID, req.UserID, protocol.ReasonNotWaiting)
			return
		}
		slot := seatSlotOf(room, u)
		if !canLateJoin(u) || slot < 1 || slot > match.Seats ||
			(room.SaveData != nil && !u.SaveData) ||
			!userTakesGameOptions(u, len(room.GameOptionList())) {
			c.sendMatchAdmitFail(req.MatchID, req.UserID, protocol.ReasonLateJoinUnsupported)
			return
		}
		joiners = append(joiners, matchPeerFor(u, slot))
	}
	// Builds emulate differently (see the v0.9.14/v0.9.15 divergence), so a
	// joiner must run exactly the host's build to stay in sync. It's also why
	// UnplugsPorts needs no check here: the same build says the same, and the
	// host's controller settings tell the joiner which ports are empty.
	if joiner.ClientVersion != c.user.ClientVersion {
		c.sendMatchAdmitFail(req.MatchID, req.UserID, protocol.ReasonVersionMismatch)
		return
	}
	// Adding a player reaches every player once it's done (room list and
	// presence), so it spends the match_start budget. Clients show an unknown
	// reason as "Couldn't add <name>: something went wrong (<reason>)."
	if ok, retry := h.allowAction(c, ratelimit.ActionMatchStart); !ok {
		c.sendMatchAdmitFail(req.MatchID, req.UserID,
			"you're adding players too fast; try again in "+waitText(retry))
		return
	}

	h.endStaleAdmission(room, match)
	admit, epoch, ok := match.BeginAdmission(admitIDs.Add(1), joiner, joinerSlot)
	if !ok {
		c.sendMatchAdmitFail(req.MatchID, req.UserID, protocol.ReasonAdmitBusy)
		return
	}

	players := activeMatchPlayers(room, match)
	peers := make([]protocol.MatchPeer, 0, len(players)+len(joiners))
	for _, seat := range players {
		peers = append(peers, matchPeerFor(seat.User, seat.Slot))
	}
	peers = append(peers, joiners...)

	payload := protocol.MatchAdmitBeginPayload{
		MatchID: match.ID,
		AdmitID: admit.ID,
		Epoch:   epoch,
		Seats:   match.Seats,
		HostID:  c.user.ID,
		Joiner:  joiners[0],
		Peers:   peers,
		Joiners: joiners,
	}
	for _, seat := range players {
		sendEnvelopeTo(seat.User, protocol.TypeMatchAdmitBegin, payload)
	}
	sendEnvelopeTo(joiner, protocol.TypeMatchAdmitBegin, payload)

	slog.Info("late join started", "match", match.ID, "admit", admit.ID, "joiner", joiner.Username,
		"slot", joinerSlot, "seats", len(joiners), "epoch", epoch, "players", len(players))
}

func (h *Hub) handleMatchAdmitSignal(c *Client, env protocol.Envelope) {
	var sig protocol.MatchAdmitSignalPayload
	if err := json.Unmarshal(env.Data, &sig); err != nil {
		return
	}
	room := c.user.CurrentRoom
	if room == nil {
		return
	}
	match := roomMatch(room)
	if match == nil || match.ID != sig.MatchID {
		return
	}
	admit := match.CurrentAdmission()
	if admit == nil || admit.ID != sig.AdmitID {
		return
	}
	if len(sig.Data) > admitMaxChunkB64 || sig.Count < 0 || sig.Count > admitMaxChunkCount ||
		sig.Index < 0 || (sig.Count > 0 && sig.Index >= sig.Count) {
		return
	}

	isHost := room.Host != nil && room.Host.ID == c.user.ID
	isJoiner := admit.Joiner != nil && admit.Joiner.ID == c.user.ID
	isPlayer := c.user.CurrentMatch == match
	sig.FromUserID = c.user.ID

	// Only the settings and the game state carry data; every other step is a
	// short signal, some of them relayed to every player.
	isBlob := sig.Step == protocol.AdmitStepManifest || sig.Step == protocol.AdmitStepState
	if !isBlob && (sig.Data != "" || sig.Count != 0) {
		return
	}
	// A port swap has nobody to boot: it only stops the players at a cut and
	// moves them on.
	if admit.Reseat && (isBlob || sig.Step == protocol.AdmitStepReady) {
		return
	}

	switch sig.Step {
	case protocol.AdmitStepManifest, protocol.AdmitStepState:
		if !isHost {
			return
		}
		if !match.CountAdmissionRelay(admit.ID, sig.Step, len(sig.Data), admitRelayLimit(sig.Step)) {
			slog.Warn("late join: host sent more than a hand-off may relay",
				"match", match.ID, "admit", admit.ID, "host", c.user.Username, "step", sig.Step)
			h.abortAdmission(room, match, admit.ID, sig.Step+"_too_large", 0)
			return
		}
		sendEnvelopeTo(admit.Joiner, protocol.TypeMatchAdmitSignal, sig)
	case protocol.AdmitStepReady:
		if isJoiner {
			sendEnvelopeTo(room.Host, protocol.TypeMatchAdmitSignal, sig)
		}
	case protocol.AdmitStepCut:
		if isHost {
			for _, seat := range activeMatchPlayers(room, match) {
				if seat.User.ID != c.user.ID {
					sendEnvelopeTo(seat.User, protocol.TypeMatchAdmitSignal, sig)
				}
			}
		}
	case protocol.AdmitStepCutReady:
		if isPlayer && !isHost {
			sendEnvelopeTo(room.Host, protocol.TypeMatchAdmitSignal, sig)
		}
	case protocol.AdmitStepGo:
		if isHost && admit.Reseat {
			h.commitReseat(room, match, admit, sig)
		} else if isHost {
			h.commitAdmission(room, match, admit, sig)
		}
	case protocol.AdmitStepAbort:
		if isHost || isJoiner || isPlayer {
			h.abortAdmission(room, match, admit.ID, sig.Reason, c.user.ID)
		}
	}
}

// commitAdmission makes the joiner a match player and tells everyone to switch
// to the new session.
func (h *Hub) commitAdmission(room *state.Room, match *state.Match, admit *state.Admission, sig protocol.MatchAdmitSignalPayload) {
	if match.EndAdmission(admit.ID) == nil {
		return
	}
	joiner := admit.Joiner
	if joiner == nil || joiner.CurrentRoom != room || joiner.CurrentMatch != nil {
		// The joiner left after the players stopped at the cut. The players
		// still switch sessions; the empty seat simply stays idle.
		for _, seat := range activeMatchPlayers(room, match) {
			if seat.User.ID != sig.FromUserID {
				sendEnvelopeTo(seat.User, protocol.TypeMatchAdmitSignal, sig)
			}
		}
		return
	}

	for _, seat := range activeMatchPlayers(room, match) {
		if seat.User.ID != sig.FromUserID {
			sendEnvelopeTo(seat.User, protocol.TypeMatchAdmitSignal, sig)
		}
	}
	sendEnvelopeTo(joiner, protocol.TypeMatchAdmitSignal, sig)

	group := joiner.Group()
	for _, u := range group {
		match.AddPlayer(u)
		u.CurrentMatch = match
		u.SetState(state.UserStatePlaying)
		h.modlog.GamePlayerJoined(match.ID, logPlayer(u, seatSlotOf(room, u)))
	}

	slog.Info("late join committed", "match", match.ID, "admit", admit.ID, "joiner", joiner.Username,
		"slot", admit.Slot, "seats", len(group))
	// Their connection is the game's now: nobody measures it any more.
	sendPingCheckEnds(h.pingChecks.endWith(joiner))
	// Joining is input from the joiner's PC (idle.go).
	h.noteMatchInput(room, match, joiner)
	// It doesn't put off matchMax, whose warning the joiner now plays under.
	h.repeatIdleWarning(room, joiner)

	h.broadcastRoomState(room)
	h.broadcastRoomList()
	for _, u := range group {
		h.broadcastPresenceUpdated(u)
	}
}

// abortAdmission ends the hand-off and tells everyone involved except
// exceptUserID (0 tells everyone, for a server-side abort).
func (h *Hub) abortAdmission(room *state.Room, match *state.Match, admitID uint64, reason string, exceptUserID uint64) {
	admit := match.EndAdmission(admitID)
	if admit == nil {
		return
	}
	sig := protocol.MatchAdmitSignalPayload{
		MatchID:    match.ID,
		AdmitID:    admit.ID,
		Step:       protocol.AdmitStepAbort,
		FromUserID: exceptUserID,
		Reason:     clampString(reason, 64),
	}
	for _, seat := range activeMatchPlayers(room, match) {
		if seat.User.ID != exceptUserID {
			sendEnvelopeTo(seat.User, protocol.TypeMatchAdmitSignal, sig)
		}
	}
	if admit.Joiner != nil && admit.Joiner.ID != exceptUserID {
		sendEnvelopeTo(admit.Joiner, protocol.TypeMatchAdmitSignal, sig)
	}
	if admit.Reseat {
		slog.Info("port swap aborted", "match", match.ID, "admit", admit.ID,
			"a", admit.SlotA, "b", admit.SlotB, "reason", sig.Reason, "by", exceptUserID)
		return
	}
	joinerName := ""
	if admit.Joiner != nil {
		joinerName = admit.Joiner.Username
	}
	slog.Info("late join aborted", "match", match.ID, "admit", admit.ID, "joiner", joinerName,
		"reason", sig.Reason, "by", exceptUserID)
}

// abortAdmissionFor cancels a hand-off that u is joining through, before u
// leaves the room or the match ends.
func (h *Hub) abortAdmissionFor(room *state.Room, u *state.User, reason string) {
	match := roomMatch(room)
	if match == nil {
		return
	}
	admit := match.CurrentAdmission()
	if admit == nil || admit.Joiner == nil || admit.Joiner.ID != u.Primary().ID {
		return
	}
	h.abortAdmission(room, match, admit.ID, reason, 0)
}
