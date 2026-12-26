package ws

import (
	"encoding/json"

	"github.com/jay-day/rmgk-lobby/internal/pingstats"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/ratelimit"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// The learned ping table (internal/pingstats). PCs report the pings they
// measure to each other (PING_REPORT); the lobby files each under the two
// PCs' places, as it sees them, and sends clients that ask (HELLO pingTable)
// the typical ping between places (PING_TABLE), so they can estimate a ping
// before measuring one.
//
// A report is only taken between two PCs that could have measured it: they
// share a room, or hold a ping check grant. They must be different PCs
// behind different public addresses, and neither may have asked to keep its
// country to itself (Anonymous): a cell's sample count changing after a
// match would say which place the opponent is in. Anything else is dropped
// silently, like a bad ICE signal.

// SetPingStats makes the hub file ping reports in s and send its table. Call
// before Run. A new hub has a store that keeps its samples in memory only.
func (h *Hub) SetPingStats(s *pingstats.Store) { h.pingStats = s }

func (h *Hub) handlePingReport(c *Client, env protocol.Envelope) {
	var req protocol.PingReportRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		return
	}
	if req.PeerUserID == 0 || req.RTTMs < pingstats.MinRTT || req.RTTMs > pingstats.MaxRTT {
		return
	}
	peer := h.state.GetUser(req.PeerUserID)
	if peer == nil {
		return
	}
	// A local player is measured through its owner's PC.
	me, them := c.user.Primary(), peer.Primary()
	if !h.pingLinked(me, them) {
		return
	}
	// Spent only by reports that would be filed: a refusal counts toward the
	// automatic ban, and duplicates are routine (both ends report a link).
	smp, ok := h.pingSample(me, them, req.RTTMs)
	if !ok || !h.pingStats.WouldAdd(smp) {
		return
	}
	if ok, _ := h.allowAction(c, ratelimit.ActionPingReport); !ok {
		return
	}
	h.pingStats.Add(smp)
}

// pingLinked reports whether two PCs (connection owners) could have measured
// the ping between them: different PCs behind different public addresses
// (IPv6: different /64s), in the same room or holding a ping check grant.
func (h *Hub) pingLinked(a, b *state.User) bool {
	if a == nil || b == nil || a == b {
		return false
	}
	netA, netB := pingstats.Network(a.PublicIP), pingstats.Network(b.PublicIP)
	if netA == "" || netB == "" || netA == netB {
		return false
	}
	if room := a.CurrentRoom; room != nil && room == b.CurrentRoom {
		return true
	}
	return h.pingChecks.linked(a, b)
}

// pingSample is rttMs as a sample between two PCs (connection owners), under
// their places and last miles as the lobby knows them now; false when either
// is anonymous, or there's no store.
func (h *Hub) pingSample(a, b *state.User, rttMs int) (pingstats.Sample, bool) {
	if h.pingStats == nil || a.Anonymous || b.Anonymous {
		return pingstats.Sample{}, false
	}
	return pingstats.Sample{
		AddrA:     a.PublicIP,
		AddrB:     b.PublicIP,
		BucketA:   pingstats.Bucket(a.Country, a.Region),
		BucketB:   pingstats.Bucket(b.Country, b.Region),
		RTTMs:     rttMs,
		LastMileA: int(a.GetLastMile()),
		LastMileB: int(b.GetLastMile()),
	}, true
}

// filePingSample files rttMs between two PCs (see pingSample) and reports
// whether the sample was kept.
func (h *Hub) filePingSample(a, b *state.User, rttMs int) bool {
	smp, ok := h.pingSample(a, b, rttMs)
	return ok && h.pingStats.Add(smp)
}

// sendPingTable sends c the learned ping table.
func (h *Hub) sendPingTable(c *Client) {
	payload := protocol.PingTablePayload{Cells: []protocol.PingTableCell{}}
	if h.pingStats != nil {
		cells := h.pingStats.Table()
		payload.Cells = make([]protocol.PingTableCell, 0, len(cells))
		for _, cell := range cells {
			out := protocol.PingTableCell{A: cell.A, B: cell.B, Ms: cell.Ms, N: cell.N}
			if cell.HasBackbone {
				bb := cell.BackboneMs
				out.BackboneMs = &bb
			}
			payload.Cells = append(payload.Cells, out)
		}
	}
	c.sendEnvelope(protocol.TypePingTable, "", payload)
}

// recordJoinPing files the ping a client measured to a room's host before
// joining it (ROOM_JOIN pingMeasured), for clients that predate PING_REPORT.
// The two now share the room; a newer client's own report of the same
// measurement is the same address pair, so only one of them is kept.
func (h *Hub) recordJoinPing(u *state.User, room *state.Room, req protocol.RoomJoinRequest) {
	if !req.PingMeasured || req.PingMs < pingstats.MinRTT || req.PingMs > pingstats.MaxRTT ||
		room == nil || room.Host == nil {
		return
	}
	me, host := u.Primary(), room.Host.Primary()
	if !me.PingCheck || !h.pingLinked(me, host) {
		return
	}
	h.filePingSample(me, host, req.PingMs)
}
