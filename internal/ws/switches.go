package ws

import (
	"log/slog"

	"github.com/jay-day/rmgk-lobby/internal/config"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
)

// Lobby switches: lobby.json settings that clients have to know, because
// they change what a client shows or offers. They are which join limits
// hosts may set (allowRoomWiredOnly, allowRoomMaxPing; joinlimits.go) and
// whether a match's players share its spectators' chat
// (spectatorChatForPlayers; sharesSpectatorChat). A connection hears them in
// HELLO_OK and, after a reload changes one, in that switch's own message:
// JOIN_LIMITS_ALLOWED or SPECTATOR_CHAT_FOR_PLAYERS.
//
// Under switchesMu, HELLO_OK reads them and records what the connection was
// told, and a reload tells each registered connection what changed for it.
// So a player logging in while lobby.json reloads can't keep the old values:
// HELLO_OK either has the new ones, or the reload (or, for a connection the
// hub registers after it, catchUpSwitches) follows with them.

// lobbySwitches is one set of the switches' values.
type lobbySwitches struct {
	joinLimits    protocol.JoinLimitsAllowedPayload
	spectatorChat bool // spectatorChatForPlayers
}

func switchesOf(cfg *config.Settings) lobbySwitches {
	return lobbySwitches{joinLimits: joinLimitsAllowed(cfg), spectatorChat: cfg.SpectatorChatForPlayers}
}

// sendHelloOK queues HELLO_OK with the switches as they are right now.
func (h *Hub) sendHelloOK(c *Client, id string, resp protocol.HelloOKResponse) {
	h.switchesMu.Lock()
	defer h.switchesMu.Unlock()
	now := switchesOf(h.cfg())
	resp.JoinLimits = now.joinLimits
	// Off, spectatorChat is left out, as lobbies from before spectator chat
	// did, so every client keeps its players out of its spectators' chat.
	resp.SpectatorChat = now.spectatorChat
	if c.trySendEnvelope(protocol.TypeHelloOK, id, resp) {
		c.switchesTold = &now
		// A client that can't hear it change holds to this (sharesSpectatorChat).
		c.user.SetSpectatorChatAtLogin(now.spectatorChat)
	}
}

// settingsChanged follows each lobby.json reload that changed something
// (config.Store.OnChange). When it changed a switch, every connection hears
// the new value, and the rooms that have a join limit that came or went are
// sent again. Spectator chat needs nothing more: each line reads the setting
// as it's relayed.
func (h *Hub) settingsChanged(old, cur *config.Settings) {
	was, now := switchesOf(old), switchesOf(cur)
	if was == now {
		return
	}
	h.tellSwitches()
	if was.joinLimits != now.joinLimits {
		h.refreshJoinLimits(was.joinLimits, now.joinLimits)
	}
	if was.spectatorChat != now.spectatorChat {
		slog.Info("spectator chat for players changed", "on", now.spectatorChat)
	}
}

// tellSwitches tells every registered connection the switches it was told
// otherwise. One the hub hasn't registered yet hears them at registration
// (catchUpSwitches); one still waiting for its HELLO_OK reads them there.
func (h *Hub) tellSwitches() {
	h.switchesMu.Lock()
	defer h.switchesMu.Unlock()
	now := switchesOf(h.cfg())
	h.mu.Lock()
	clients := make([]*Client, 0, len(h.clients))
	for _, c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	for _, c := range clients {
		tellSwitchesLocked(c, now)
	}
}

// catchUpSwitches tells a connection the hub just registered about changes
// since its HELLO_OK, which tellSwitches missed. Run calls it.
func (h *Hub) catchUpSwitches(c *Client) {
	h.switchesMu.Lock()
	defer h.switchesMu.Unlock()
	tellSwitchesLocked(c, switchesOf(h.cfg()))
}

// tellSwitchesLocked sends c a message for each switch it was told otherwise;
// nothing before its HELLO_OK, which will say. Callers hold switchesMu.
// Clients without HELLO spectatorChatLive get SPECTATOR_CHAT_FOR_PLAYERS too:
// they ignore it, and what they share doesn't go by what they were sent.
func tellSwitchesLocked(c *Client, now lobbySwitches) {
	told := c.switchesTold
	if told == nil || *told == now {
		return
	}
	next := *told
	if told.joinLimits != now.joinLimits && c.trySendEnvelope(protocol.TypeJoinLimitsAllowed, "", now.joinLimits) {
		next.joinLimits = now.joinLimits
	}
	if told.spectatorChat != now.spectatorChat && c.trySendEnvelope(protocol.TypeSpectatorChatForPlayers, "",
		protocol.SpectatorChatForPlayersPayload{On: now.spectatorChat}) {
		next.spectatorChat = now.spectatorChat
	}
	c.switchesTold = &next
}
