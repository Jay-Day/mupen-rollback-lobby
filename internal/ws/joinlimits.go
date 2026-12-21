package ws

import (
	"log/slog"

	"github.com/jay-day/rmgk-lobby/internal/config"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// Join limits the server allows. lobby.json's allowRoomWiredOnly and
// allowRoomMaxPing say whether hosts may limit their rooms by connection type
// and by ping. A limit that isn't allowed is left unset when a host sets it
// (ROOM_CREATE, ROOM_UPDATE_JOIN_LIMITS) and reads as unset wherever a
// room's limits are applied or shown (joinLimits), so a room set before
// keeps its value for when the limit is allowed again. Clients hear what's
// allowed in HELLO_OK and, after a reload changes it, in JOIN_LIMITS_ALLOWED.

// joinLimitsAllowed is which join limits cfg lets hosts set.
func joinLimitsAllowed(cfg *config.Settings) protocol.JoinLimitsAllowedPayload {
	return protocol.JoinLimitsAllowedPayload{WiredOnly: cfg.AllowRoomWiredOnly, MaxPing: cfg.AllowRoomMaxPing}
}

// allowedJoinLimits is maxPing and wiredOnly with the limits cfg doesn't
// allow unset.
func allowedJoinLimits(cfg *config.Settings, maxPing int, wiredOnly bool) (int, bool) {
	if !cfg.AllowRoomMaxPing {
		maxPing = 0
	}
	if !cfg.AllowRoomWiredOnly {
		wiredOnly = false
	}
	return maxPing, wiredOnly
}

// joinLimits returns room's join limits as they apply right now. Everything
// that applies or shows a room's limits reads them here, not from the room.
func (h *Hub) joinLimits(room *state.Room) (maxPing int, wiredOnly bool) {
	maxPing, wiredOnly = room.JoinLimits()
	return allowedJoinLimits(h.cfg(), maxPing, wiredOnly)
}

// sendHelloOK queues HELLO_OK with the join limits allowed right now. It
// holds joinLimitsMu, so a reload can't come between reading them and
// recording what c was told (see tellJoinLimitsAllowed).
func (h *Hub) sendHelloOK(c *Client, id string, resp protocol.HelloOKResponse) {
	h.joinLimitsMu.Lock()
	defer h.joinLimitsMu.Unlock()
	allowed := joinLimitsAllowed(h.cfg())
	resp.JoinLimits = allowed
	if c.trySendEnvelope(protocol.TypeHelloOK, id, resp) {
		c.joinLimitsTold = &allowed
	}
}

// settingsChanged follows each lobby.json reload that changed something
// (config.Store.OnChange). When it turned a join limit on or off, every
// player hears what's allowed now, and the rooms that have that limit are
// sent again, so it disappears or comes back without anyone rejoining: in
// the room list, and to each such room's players.
func (h *Hub) settingsChanged(old, cur *config.Settings) {
	was, now := joinLimitsAllowed(old), joinLimitsAllowed(cur)
	if was == now {
		return
	}
	h.tellJoinLimitsAllowed()
	refreshed := 0
	for _, room := range h.state.ListRooms() {
		maxPing, wiredOnly := room.JoinLimits()
		if (maxPing > 0 && was.MaxPing != now.MaxPing) || (wiredOnly && was.WiredOnly != now.WiredOnly) {
			h.broadcastRoomState(room)
			refreshed++
		}
	}
	if refreshed > 0 {
		h.broadcastRoomList()
	}
	slog.Info("room join limits allowed changed", "wiredOnly", now.WiredOnly, "maxPing", now.MaxPing,
		"rooms_refreshed", refreshed)
}

// tellJoinLimitsAllowed sends JOIN_LIMITS_ALLOWED to every connection that
// was told something else. One the hub hasn't registered yet hears it at
// registration (catchUpJoinLimits); one still waiting for its HELLO_OK
// reads the new settings there.
func (h *Hub) tellJoinLimitsAllowed() {
	h.joinLimitsMu.Lock()
	defer h.joinLimitsMu.Unlock()
	now := joinLimitsAllowed(h.cfg())
	h.mu.Lock()
	clients := make([]*Client, 0, len(h.clients))
	for _, c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	for _, c := range clients {
		tellJoinLimitsLocked(c, now)
	}
}

// catchUpJoinLimits tells a connection the hub just registered about a
// change since its HELLO_OK, which tellJoinLimitsAllowed missed. Run calls it.
func (h *Hub) catchUpJoinLimits(c *Client) {
	h.joinLimitsMu.Lock()
	defer h.joinLimitsMu.Unlock()
	tellJoinLimitsLocked(c, joinLimitsAllowed(h.cfg()))
}

// tellJoinLimitsLocked sends c JOIN_LIMITS_ALLOWED unless it was told now
// already, or hasn't had its HELLO_OK (which will say). Callers hold
// joinLimitsMu.
func tellJoinLimitsLocked(c *Client, now protocol.JoinLimitsAllowedPayload) {
	if c.joinLimitsTold == nil || *c.joinLimitsTold == now {
		return
	}
	if c.trySendEnvelope(protocol.TypeJoinLimitsAllowed, "", now) {
		c.joinLimitsTold = &now
	}
}
