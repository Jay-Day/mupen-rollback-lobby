package ws

import (
	"encoding/json"
	"log/slog"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/ratelimit"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// Port swap: the host exchanges the controller ports of two seats while the
// match runs, as ROOM_SWAP_SLOTS does before it starts. Every client already
// holds the same game, so the swap is a late join hand-off with nobody to add:
// the players stop on the same frame and carry on in a new rollback session
// with the new ports.
//
//	host   MATCH_RESEAT {slotA, slotB} → server: MATCH_RESEAT_BEGIN → players
//	host   cut {frame}                 → players  (stop at that frame)
//	player cut_ready {ok}              → host
//	host   go                          → players; the server swaps the seats
//	anyone abort                       → everyone else involved
//
// The steps travel as MATCH_ADMIT_SIGNAL and share the match's one hand-off
// at a time with late joins. The seats only change on go, so an aborted swap
// leaves the room as it was.

// canReseat reports whether u's client can take part in a port swap.
func canReseat(u *state.User) bool {
	return u != nil && u.Reseat && u.ICESupported
}

// roomAcceptsReseat reports whether the host may swap ports in the room's
// running match: every player in it can take part.
func roomAcceptsReseat(room *state.Room) bool {
	if room == nil || room.QuickMatch || room.State != state.RoomStateInGame {
		return false
	}
	m := roomMatch(room)
	if m == nil || m.Ports < 2 {
		return false
	}
	players := activeMatchPlayers(room, m)
	if len(players) == 0 {
		return false
	}
	for _, seat := range players {
		if !canReseat(seat.User) {
			return false
		}
	}
	return true
}

func (c *Client) sendMatchReseatFail(matchID uint64, reason string) {
	c.sendEnvelope(protocol.TypeMatchReseatFail, "", protocol.MatchReseatFailPayload{
		MatchID: matchID, Reason: reason,
	})
}

// swappedSlot is where a seat at slot ends up when slotA and slotB swap.
func swappedSlot(slot, slotA, slotB int) int {
	switch slot {
	case slotA:
		return slotB
	case slotB:
		return slotA
	}
	return slot
}

func (h *Hub) handleMatchReseat(c *Client, env protocol.Envelope) {
	var req protocol.MatchReseatRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	room := c.user.CurrentRoom
	match := c.user.CurrentMatch
	if room == nil || match == nil || match.ID != req.MatchID ||
		room.Host == nil || room.Host.ID != c.user.ID {
		c.sendMatchReseatFail(req.MatchID, protocol.ReasonNotAuthorized)
		return
	}
	if !roomAcceptsReseat(room) {
		c.sendMatchReseatFail(req.MatchID, protocol.ReasonReseatUnsupported)
		return
	}
	// The clients emulate a fixed number of ports, which can be more than the
	// room has seats; a swap stays within both.
	ports := min(match.Ports, room.MaxPlayers)
	if req.SlotA < 1 || req.SlotA > ports || req.SlotB < 1 || req.SlotB > ports ||
		req.SlotA == req.SlotB {
		c.sendMatchReseatFail(req.MatchID, protocol.ReasonInvalidSlots)
		return
	}
	players := activeMatchPlayers(room, match)
	moves := false
	for _, seat := range players {
		if seat.Slot == req.SlotA || seat.Slot == req.SlotB {
			moves = true
		}
	}
	// Moving only members outside the match changes nothing in the game, so
	// that's a ROOM_SWAP_SLOTS.
	if !moves {
		c.sendMatchReseatFail(req.MatchID, protocol.ReasonInvalidSlots)
		return
	}
	if ok, retry := h.allowAction(c, ratelimit.ActionRoomUpdate); !ok {
		c.sendMatchReseatFail(req.MatchID, "you're changing ports too fast; try again in "+waitText(retry))
		return
	}

	if old := match.CurrentAdmission(); old != nil && time.Since(old.StartedAt) > admitStaleAfter {
		h.abortAdmission(room, match, old.ID, "timeout", 0)
	}
	admit, epoch, ok := match.BeginReseat(admitIDs.Add(1), req.SlotA, req.SlotB)
	if !ok {
		c.sendMatchReseatFail(req.MatchID, protocol.ReasonAdmitBusy)
		return
	}

	peers := make([]protocol.MatchPeer, 0, len(players))
	for _, seat := range players {
		peers = append(peers, matchPeerFor(seat.User, swappedSlot(seat.Slot, req.SlotA, req.SlotB)))
	}
	payload := protocol.MatchReseatBeginPayload{
		MatchID: match.ID,
		AdmitID: admit.ID,
		Epoch:   epoch,
		Seats:   match.Ports,
		HostID:  c.user.ID,
		SlotA:   req.SlotA,
		SlotB:   req.SlotB,
		Peers:   peers,
	}
	for _, seat := range players {
		sendEnvelopeTo(seat.User, protocol.TypeMatchReseatBegin, payload)
	}

	slog.Info("port swap started", "match", match.ID, "admit", admit.ID, "a", req.SlotA, "b", req.SlotB,
		"epoch", epoch, "players", len(players), "by", c.user.Username)
}

// commitReseat tells the players to switch to the new session and swaps the
// seats to match.
func (h *Hub) commitReseat(room *state.Room, match *state.Match, admit *state.Admission, sig protocol.MatchAdmitSignalPayload) {
	if match.EndAdmission(admit.ID) == nil {
		return
	}
	for _, seat := range activeMatchPlayers(room, match) {
		if seat.User.ID != sig.FromUserID {
			sendEnvelopeTo(seat.User, protocol.TypeMatchAdmitSignal, sig)
		}
	}
	// A player who left during the swap is already gone from the seats, so
	// whoever remains in the pair still moves as the clients expect. Members
	// outside the match move with the pair too; the game doesn't see them.
	room.SwapSlots(admit.SlotA, admit.SlotB)

	slog.Info("port swap committed", "match", match.ID, "admit", admit.ID, "a", admit.SlotA, "b", admit.SlotB)
	h.broadcastRoomState(room)
}
