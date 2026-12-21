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
// allowed in HELLO_OK and, after a reload changes it, in JOIN_LIMITS_ALLOWED
// (switches.go).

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

// refreshJoinLimits sends again the rooms that have a limit a reload just
// allowed or stopped allowing, so it disappears or comes back without anyone
// rejoining: in the room list, and to each such room's players.
func (h *Hub) refreshJoinLimits(was, now protocol.JoinLimitsAllowedPayload) {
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
