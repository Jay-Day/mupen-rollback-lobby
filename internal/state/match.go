package state

import (
	"sync"
	"time"
)

type MatchState string

const (
	MatchStateConnecting MatchState = "connecting"
	MatchStateActive     MatchState = "active"
	MatchStateFinished   MatchState = "finished"
)

type Match struct {
	mu sync.RWMutex

	ID        uint64
	RoomID    uint64
	Players   []*User
	StartedAt time.Time
	State     MatchState

	// Seats is how many of the match's ports late joiners may take, from the
	// first, while the room has late join on (0: nobody can join this match,
	// on or off). It's fixed when the match starts.
	Seats int
	// Ports is the controller port count every client emulates: Seats, the
	// spare ports a match gets when every client can unplug them, or the
	// highest seat occupied when it began. A port swap stays within it.
	Ports int
	// Epoch counts the rollback sessions this match has run; each late join
	// and port swap moves every client to a new one.
	Epoch int
	// Admit is the late join or port swap hand-off in progress, if any.
	Admit *Admission

	// liveReplay is set once the match's live replay has started. A match
	// gets one: clients send BROADCAST_BEGIN once, at MATCH_BEGIN.
	liveReplay bool
}

// LiveReplayStarted reports whether the match's live replay has started.
func (m *Match) LiveReplayStarted() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.liveReplay
}

// MarkLiveReplayStarted records that the match's live replay has started.
func (m *Match) MarkLiveReplayStarted() {
	m.mu.Lock()
	m.liveReplay = true
	m.mu.Unlock()
}

// Admission is a late join hand-off: the host adding Joiner to the match. A
// port swap runs as one too, with no Joiner: Reseat is set and SlotA and SlotB
// are the ports it exchanges.
type Admission struct {
	ID        uint64
	Joiner    *User
	Slot      int
	StartedAt time.Time
	Reseat    bool
	SlotA     int
	SlotB     int
	// Relayed counts the base64 bytes of each chunked step (the settings, the
	// game state) passed on to the joiner so far.
	Relayed map[string]int
}

// BeginAdmission starts a hand-off unless one is already running, and returns
// it along with the epoch the clients switch to.
func (m *Match) BeginAdmission(id uint64, joiner *User, slot int) (*Admission, int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Admit != nil {
		return nil, 0, false
	}
	m.Epoch++
	m.Admit = &Admission{ID: id, Joiner: joiner, Slot: slot, StartedAt: time.Now()}
	return m.Admit, m.Epoch, true
}

// BeginReseat starts a port swap of slotA and slotB unless a hand-off is
// already running, and returns it along with the epoch the clients switch to.
func (m *Match) BeginReseat(id uint64, slotA, slotB int) (*Admission, int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Admit != nil {
		return nil, 0, false
	}
	m.Epoch++
	m.Admit = &Admission{ID: id, StartedAt: time.Now(), Reseat: true, SlotA: slotA, SlotB: slotB}
	return m.Admit, m.Epoch, true
}

// AdmissionRunning reports whether a hand-off is in progress.
func (m *Match) AdmissionRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.Admit != nil
}

// CurrentAdmission returns the running hand-off, or nil.
func (m *Match) CurrentAdmission() *Admission {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.Admit
}

// CountAdmissionRelay adds n bytes to what hand-off id has relayed for step
// and reports whether the total is still within limit. Past the limit nothing
// is added.
func (m *Match) CountAdmissionRelay(id uint64, step string, n, limit int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Admit == nil || m.Admit.ID != id {
		return false
	}
	if m.Admit.Relayed == nil {
		m.Admit.Relayed = make(map[string]int)
	}
	if m.Admit.Relayed[step]+n > limit {
		return false
	}
	m.Admit.Relayed[step] += n
	return true
}

// EndAdmission clears the hand-off if it is still the one with this id.
func (m *Match) EndAdmission(id uint64) *Admission {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Admit == nil || m.Admit.ID != id {
		return nil
	}
	a := m.Admit
	m.Admit = nil
	return a
}

// AddPlayer appends u to the roster unless it is already there.
func (m *Match) AddPlayer(u *User) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.Players {
		if p == u {
			return
		}
	}
	m.Players = append(m.Players, u)
}

func (m *Match) SetState(s MatchState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.State = s
}

func (m *Match) GetState() MatchState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.State
}
