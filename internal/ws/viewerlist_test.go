package ws

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/protocol"
	"github.com/jay-day/rmgk-lobby/internal/state"
)

// viewerCounts returns the BROADCAST_VIEWER_COUNT payloads c receives within d.
func viewerCounts(t *testing.T, c *Client, d time.Duration) []protocol.BroadcastViewerCountPayload {
	t.Helper()
	var out []protocol.BroadcastViewerCountPayload
	for _, r := range listen(t, c, d) {
		if r.env.Type != protocol.TypeBroadcastViewerCount {
			continue
		}
		var p protocol.BroadcastViewerCountPayload
		if err := json.Unmarshal(r.env.Data, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func viewerClient(h *Hub, id uint64, name string) *Client {
	c := &Client{user: &state.User{ID: id, Username: name, State: state.UserStateIdle}, send: make(chan []byte, 256)}
	h.mu.Lock()
	h.clients[id] = c
	h.mu.Unlock()
	return c
}

// The count names who it counts, in id order, to everyone it goes to.
func TestViewerCountNamesTheViewers(t *testing.T) {
	h, c, _ := listHub(t, 0)
	addRoom(h, 1)
	const matchID = 51
	if !h.broadcasts.begin(matchID, 1, 77, []uint64{77}, "", false) {
		t.Fatal("begin")
	}
	t.Cleanup(func() { h.broadcasts.endByMatch(matchID) })
	expect := func(want ...uint64) {
		t.Helper()
		got := viewerCounts(t, c, 150*time.Millisecond)
		if len(got) != 1 || got[0].MatchID != matchID || got[0].ViewerCount != len(want) ||
			!slices.Equal(got[0].ViewerIDs, want) {
			t.Fatalf("counts = %+v, want one naming %v", got, want)
		}
	}
	h.broadcasts.notifyViewerCount(matchID)
	expect()
	second := viewerClient(h, 912, "second")
	first := viewerClient(h, 911, "first")
	h.broadcasts.spectateStart(second, matchID)
	expect(912)
	h.broadcasts.spectateStart(first, matchID)
	expect(911, 912)
	h.broadcasts.spectateStop(second.user.ID, matchID)
	expect(911)
	h.broadcasts.onUserGone(first.user.ID)
	expect()
}

// No viewers, no field: older clients and servers look the same as ever.
func TestViewerCountOmitsAnEmptyList(t *testing.T) {
	raw, err := json.Marshal(protocol.BroadcastViewerCountPayload{MatchID: 3})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"matchId":3,"viewerCount":0}` {
		t.Fatalf("empty count = %s", raw)
	}
}

// One viewer leaving and another arriving before the count goes out leaves
// the number the same, but not who it is: that's sent.
func TestViewerCountSentWhenTheViewersChangeButNotTheirNumber(t *testing.T) {
	h, c, _ := listHub(t, 0)
	addRoom(h, 1)
	const matchID = 52
	if !h.broadcasts.begin(matchID, 1, 77, []uint64{77}, "", false) {
		t.Fatal("begin")
	}
	t.Cleanup(func() { h.broadcasts.endByMatch(matchID) })
	leaving := viewerClient(h, 921, "leaving")
	arriving := viewerClient(h, 922, "arriving")
	h.broadcasts.spectateStart(leaving, matchID)
	if got := viewerCounts(t, c, 150*time.Millisecond); len(got) != 1 || !slices.Equal(got[0].ViewerIDs, []uint64{921}) {
		t.Fatalf("first count = %+v", got)
	}

	h.broadcasts.mu.Lock()
	b := h.broadcasts.byMatch[matchID]
	h.broadcasts.mu.Unlock()
	b.mu.Lock()
	stopBroadcastSpectator(b.spectators[leaving.user.ID])
	delete(b.spectators, leaving.user.ID)
	b.spectators[arriving.user.ID] = &broadcastSpectator{client: arriving, done: make(chan struct{}), wake: make(chan struct{}, 1)}
	b.mu.Unlock()
	h.broadcasts.notifyViewerCount(matchID)
	got := viewerCounts(t, c, 150*time.Millisecond)
	if len(got) != 1 || got[0].ViewerCount != 1 || !slices.Equal(got[0].ViewerIDs, []uint64{922}) {
		t.Fatalf("after the swap = %+v, want one count naming 922", got)
	}
	h.broadcasts.notifyViewerCount(matchID)
	if again := viewerCounts(t, c, 100*time.Millisecond); len(again) != 0 {
		t.Fatalf("an unchanged audience was sent again: %+v", again)
	}
}

// The room list names the same viewers its count counts.
func TestRoomListNamesTheViewers(t *testing.T) {
	h, _, _ := listHub(t, 0)
	addRoom(h, 1)
	addRoom(h, 2)
	const matchID = 53
	if !h.broadcasts.begin(matchID, 1, 77, []uint64{77}, "", false) {
		t.Fatal("begin")
	}
	t.Cleanup(func() { h.broadcasts.endByMatch(matchID) })
	h.broadcasts.spectateStart(viewerClient(h, 932, "b"), matchID)
	h.broadcasts.spectateStart(viewerClient(h, 931, "a"), matchID)
	for _, r := range h.buildRoomListPayload().Rooms {
		switch r.ID {
		case 1:
			if r.MatchID != matchID || r.ViewerCount != 2 || !slices.Equal(r.ViewerIDs, []uint64{931, 932}) {
				t.Fatalf("broadcasting room = %+v", r)
			}
		case 2:
			if r.ViewerCount != 0 || r.ViewerIDs != nil {
				t.Fatalf("idle room = %+v", r)
			}
		}
	}
	raw, _ := json.Marshal(h.buildRoomListPayload())
	var generic struct {
		Rooms []map[string]any `json:"rooms"`
	}
	json.Unmarshal(raw, &generic)
	for _, r := range generic.Rooms {
		if _, named := r["viewerIds"]; named != (r["id"] == float64(1)) {
			t.Fatalf("viewerIds present %v in %v", named, r)
		}
	}
}

func TestHelloOffersTheViewerList(t *testing.T) {
	h := NewHub(state.New(), "", protocol.ICEConfiguration{}, nil, nil)
	c := &Client{hub: h, send: make(chan []byte, 64), ip: "192.168.1.21"}
	raw, _ := json.Marshal(map[string]any{"username": "mira", "clientVersion": "vdev-test"})
	if err := h.handleHello(c, protocol.Envelope{Type: protocol.TypeHello, Data: raw}); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	if ok := payloadOf[protocol.HelloOKResponse](t, drainClient(t, c), protocol.TypeHelloOK); !ok.ViewerList {
		t.Fatal("HELLO_OK doesn't offer the viewer list")
	}
}
