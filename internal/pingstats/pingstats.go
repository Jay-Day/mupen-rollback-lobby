// Package pingstats learns typical pings between places from the pings
// players measure, so a client can estimate its ping to someone before it
// measures one.
//
// A PC that measured its round trip to another PC reports it (PING_REPORT).
// The lobby files the sample under the unordered pair of places the two PCs
// are in (Bucket: a country, with the US, Canada and Mexico split by region),
// and publishes a pair of places (a cell) once enough different PC pairs have
// contributed to it: the median of its recent samples.
//
// Privacy: nothing finer than those places is kept. The samples file holds no
// addresses and no names; per sample only the round trip, the backbone
// estimate, the time, and a short salted tag of the two PCs' addresses, which
// lets "different PC pairs" be counted across restarts.
package pingstats

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// What a sample may say, and what the store keeps.
const (
	MinRTT = 1    // ms
	MaxRTT = 2000 // ms

	// A cell keeps its newest MaxSamplesPerCell samples, none older than MaxAge.
	MaxSamplesPerCell = 200
	MaxAge            = 90 * 24 * time.Hour

	// A cell is published once it holds MinSamples samples from MinPairs
	// different PC pairs. Its backbone is published once MinSamples of them
	// were taken with both PCs' last miles known.
	MinSamples = 5
	MinPairs   = 3

	// One sample per pair of addresses per DedupeWindow; the first one wins
	// (both ends of a link report it).
	DedupeWindow = 6 * time.Hour

	// A last mile counts for at most this much of a round trip, here and in
	// the client's sums: a PC whose nearest probe endpoint is far away would
	// otherwise eat the whole backbone.
	MaxLastMile = 80 // ms
)

const (
	maxCells     = 4096    // pairs of places; the least recently sampled goes first
	maxRecent    = 1 << 16 // address pairs remembered for DedupeWindow
	maxBucketLen = 32

	// While samples come in, the published table is rebuilt at most once per
	// tableMinAge; without new samples, once per tableMaxAge, so old samples
	// age out of it.
	tableMinAge = time.Minute
	tableMaxAge = time.Hour

	saltBytes   = 16
	tagBytes    = 3 // a short tag: enough to count pairs, too short to name an address
	fileVersion = 1
)

// Bucket is the place a sample is filed under: "" without a country (such a
// sample isn't filed), the country with its region for the countries the
// client's time zone splits ("US:us-east"; just "US" without a region), and
// the country code alone for every other country. Clients compute the same
// from the country and region in presence.
func Bucket(country, region string) string {
	switch {
	case country == "":
		return ""
	case country == "US" || country == "CA" || country == "MX":
		if region == "" {
			return country
		}
		return country + ":" + region
	}
	return country
}

// validBucket reports whether b looks like something Bucket returns.
func validBucket(b string) bool {
	if b == "" || len(b) > maxBucketLen {
		return false
	}
	for _, r := range b {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == ':' || r == '-') {
			return false
		}
	}
	return true
}

// Sample is one measured round trip between two PCs, with what the lobby
// knows of them. The addresses are only hashed, never kept.
type Sample struct {
	AddrA, AddrB         string // the two PCs' public addresses
	BucketA, BucketB     string // the two PCs' places (Bucket)
	RTTMs                int
	LastMileA, LastMileB int // each PC's own access latency in ms; 0 when unknown
}

// Cell is one published pair of places.
type Cell struct {
	A, B        string // A <= B; equal for two PCs in the same place
	Ms          int    // median round trip
	N           int    // samples behind Ms
	BackboneMs  int    // median of the round trips less both last miles
	HasBackbone bool   // BackboneMs is known
}

type cellKey struct{ a, b string }

func makeKey(a, b string) cellKey {
	if b < a {
		a, b = b, a
	}
	return cellKey{a, b}
}

// entry is one stored sample.
type entry struct {
	at       int64  // unix seconds
	rtt      uint16 // ms
	backbone int32  // ms; -1 when a last mile was unknown
	tag      uint32 // the PC pair's short tag
}

type digest [sha256.Size]byte

// Store holds the samples. It is safe for concurrent use.
type Store struct {
	path   string     // "" keeps the samples in memory only
	saveMu sync.Mutex // one save at a time

	mu      sync.Mutex
	now     func() time.Time
	salt    []byte
	cells   map[cellKey][]entry // oldest first
	recent  map[digest]time.Time
	pruned  time.Time // when recent was last pruned
	dirty   bool      // changed since the last save
	changed bool      // changed since the table was built
	table   []Cell
	builtAt time.Time
}

// New returns an empty store that keeps its samples in memory only.
func New() *Store {
	return newStore("", newSalt())
}

func newStore(path string, salt []byte) *Store {
	return &Store{
		path:   path,
		now:    time.Now,
		salt:   salt,
		cells:  make(map[cellKey][]entry),
		recent: make(map[digest]time.Time),
	}
}

func newSalt() []byte {
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		panic(fmt.Sprintf("pingstats: no randomness for the salt: %v", err))
	}
	return salt
}

// SetClock replaces the time source (for tests).
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// Path is the file the store saves to, "" for none.
func (s *Store) Path() string { return s.path }

// Add files one sample and reports whether it was kept. It isn't when it says
// something impossible, when either place is unknown, or when the same two
// addresses already gave a sample within DedupeWindow.
func (s *Store) Add(smp Sample) bool {
	if smp.RTTMs < MinRTT || smp.RTTMs > MaxRTT || !validBucket(smp.BucketA) || !validBucket(smp.BucketB) ||
		smp.AddrA == "" || smp.AddrB == "" || smp.AddrA == smp.AddrB {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	d := s.pairDigest(smp.AddrA, smp.AddrB)
	if at, ok := s.recent[d]; ok && now.Sub(at) < DedupeWindow {
		return false
	}
	s.pruneRecent(now)
	if len(s.recent) >= maxRecent {
		return false
	}
	s.recent[d] = now

	e := entry{at: now.Unix(), rtt: uint16(smp.RTTMs), backbone: -1, tag: tagOf(d)}
	if smp.LastMileA > 0 && smp.LastMileB > 0 {
		e.backbone = int32(max(0, smp.RTTMs-min(smp.LastMileA, MaxLastMile)-min(smp.LastMileB, MaxLastMile)))
	}
	key := makeKey(smp.BucketA, smp.BucketB)
	samples, ok := s.cells[key]
	if !ok && len(s.cells) >= maxCells {
		s.evictCell()
	}
	if len(samples) >= MaxSamplesPerCell {
		copy(samples, samples[len(samples)-MaxSamplesPerCell+1:])
		samples = samples[:MaxSamplesPerCell-1]
	}
	s.cells[key] = append(samples, e)
	s.dirty, s.changed = true, true
	return true
}

// pairDigest identifies the unordered pair of addresses, under the salt.
func (s *Store) pairDigest(a, b string) digest {
	if b < a {
		a, b = b, a
	}
	mac := hmac.New(sha256.New, s.salt)
	mac.Write([]byte(a))
	mac.Write([]byte{0})
	mac.Write([]byte(b))
	var d digest
	copy(d[:], mac.Sum(nil))
	return d
}

func tagOf(d digest) uint32 {
	var t uint32
	for _, b := range d[:tagBytes] {
		t = t<<8 | uint32(b)
	}
	return t
}

// pruneRecent forgets address pairs older than DedupeWindow, every few
// minutes or when the map is full. Call with mu held.
func (s *Store) pruneRecent(now time.Time) {
	if now.Sub(s.pruned) < 10*time.Minute && len(s.recent) < maxRecent {
		return
	}
	s.pruned = now
	for d, at := range s.recent {
		if now.Sub(at) >= DedupeWindow {
			delete(s.recent, d)
		}
	}
}

// evictCell drops the cell sampled least recently. Call with mu held.
func (s *Store) evictCell() {
	var victim cellKey
	var newest int64
	first := true
	for key, samples := range s.cells {
		last := int64(0)
		if len(samples) > 0 {
			last = samples[len(samples)-1].at
		}
		if first || last < newest || (last == newest && (key.a < victim.a || key.a == victim.a && key.b < victim.b)) {
			victim, newest, first = key, last, false
		}
	}
	delete(s.cells, victim)
}

// pruneAged drops samples older than MaxAge, and cells left empty. Call with
// mu held.
func (s *Store) pruneAged(now time.Time) {
	cutoff := now.Add(-MaxAge).Unix()
	for key, samples := range s.cells {
		i := 0
		for i < len(samples) && samples[i].at < cutoff {
			i++
		}
		switch {
		case i == 0:
			continue
		case i == len(samples):
			delete(s.cells, key)
		default:
			s.cells[key] = append(samples[:0], samples[i:]...)
		}
		s.dirty, s.changed = true, true
	}
}

// Table returns the published cells, sorted by A then B. The slice is shared:
// treat it as read only.
func (s *Store) Table() []Cell {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	age := now.Sub(s.builtAt)
	if s.table != nil && age < tableMaxAge && (!s.changed || age < tableMinAge) {
		return s.table
	}
	s.pruneAged(now)
	s.table = s.build(now)
	s.builtAt = now
	s.changed = false
	return s.table
}

// build makes the published table from the samples. Call with mu held.
func (s *Store) build(now time.Time) []Cell {
	cutoff := now.Add(-MaxAge).Unix()
	out := make([]Cell, 0)
	var rtts, backbones []int
	pairs := make(map[uint32]struct{})
	for key, samples := range s.cells {
		rtts, backbones = rtts[:0], backbones[:0]
		clear(pairs)
		for _, e := range samples {
			if e.at < cutoff {
				continue
			}
			rtts = append(rtts, int(e.rtt))
			pairs[e.tag] = struct{}{}
			if e.backbone >= 0 {
				backbones = append(backbones, int(e.backbone))
			}
		}
		if len(rtts) < MinSamples || len(pairs) < MinPairs {
			continue
		}
		c := Cell{A: key.a, B: key.b, Ms: median(rtts), N: len(rtts)}
		if len(backbones) >= MinSamples {
			c.BackboneMs, c.HasBackbone = median(backbones), true
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].A != out[j].A {
			return out[i].A < out[j].A
		}
		return out[i].B < out[j].B
	})
	return out
}

// median sorts v and returns its middle value, the rounded mean of the two
// middle values for an even count.
func median(v []int) int {
	slices.Sort(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2] + 1) / 2
}

// Counts returns how many pairs of places and samples the store holds.
func (s *Store) Counts() (cells, samples int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.cells {
		samples += len(c)
	}
	return len(s.cells), samples
}

// The samples file. It holds no addresses and no names.
type fileData struct {
	Version int        `json:"version"`
	Salt    string     `json:"salt"` // keys the pair tags
	Cells   []fileCell `json:"cells"`
}

type fileCell struct {
	A       string       `json:"a"`
	B       string       `json:"b"`
	Samples []fileSample `json:"samples"`
}

type fileSample struct {
	At       int64  `json:"t"`            // unix seconds
	Ms       int    `json:"ms"`           // round trip
	Backbone *int   `json:"bb,omitempty"` // round trip less both last miles; omitted when unknown
	Pair     string `json:"p"`            // the PC pair's short tag, hex
}

// Open loads the samples saved at path and saves later changes there. A
// missing or empty file gives an empty store. Samples past MaxAge, or that
// don't make sense, are dropped. An unreadable or malformed file is an
// error: the caller decides whether to run without one.
func Open(path string) (*Store, error) {
	if path == "" {
		return New(), nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newStore(path, newSalt()), nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return newStore(path, newSalt()), nil
	}
	var f fileData
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	if f.Version != fileVersion {
		return nil, fmt.Errorf("unknown ping stats file version %d", f.Version)
	}
	salt, err := hex.DecodeString(f.Salt)
	if err != nil || len(salt) < saltBytes {
		return nil, errors.New("ping stats file has no valid salt")
	}
	s := newStore(path, salt)
	now := s.now()
	oldest, newest := now.Add(-MaxAge).Unix(), now.Add(24*time.Hour).Unix()
	for _, fc := range f.Cells {
		if !validBucket(fc.A) || !validBucket(fc.B) {
			continue
		}
		key := makeKey(fc.A, fc.B)
		samples := s.cells[key]
		for _, saved := range fc.Samples {
			tag, ok := parseTag(saved.Pair)
			if !ok || saved.Ms < MinRTT || saved.Ms > MaxRTT || saved.At < oldest || saved.At > newest {
				continue
			}
			e := entry{at: saved.At, rtt: uint16(saved.Ms), backbone: -1, tag: tag}
			if saved.Backbone != nil && *saved.Backbone >= 0 && *saved.Backbone <= MaxRTT {
				e.backbone = int32(*saved.Backbone)
			}
			samples = append(samples, e)
		}
		if len(samples) == 0 {
			continue
		}
		sort.SliceStable(samples, func(i, j int) bool { return samples[i].at < samples[j].at })
		if len(samples) > MaxSamplesPerCell {
			samples = samples[len(samples)-MaxSamplesPerCell:]
		}
		s.cells[key] = samples
	}
	for len(s.cells) > maxCells {
		s.evictCell()
	}
	s.changed = true
	return s, nil
}

func parseTag(h string) (uint32, bool) {
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != tagBytes {
		return 0, false
	}
	var t uint32
	for _, x := range b {
		t = t<<8 | uint32(x)
	}
	return t, true
}

// marshal renders the store as its file. Call with mu held.
func (s *Store) marshal() ([]byte, error) {
	f := fileData{Version: fileVersion, Salt: hex.EncodeToString(s.salt), Cells: make([]fileCell, 0, len(s.cells))}
	for key, samples := range s.cells {
		fc := fileCell{A: key.a, B: key.b, Samples: make([]fileSample, 0, len(samples))}
		for _, e := range samples {
			out := fileSample{At: e.at, Ms: int(e.rtt), Pair: fmt.Sprintf("%0*x", tagBytes*2, e.tag)}
			if e.backbone >= 0 {
				bb := int(e.backbone)
				out.Backbone = &bb
			}
			fc.Samples = append(fc.Samples, out)
		}
		f.Cells = append(f.Cells, fc)
	}
	sort.Slice(f.Cells, func(i, j int) bool {
		if f.Cells[i].A != f.Cells[j].A {
			return f.Cells[i].A < f.Cells[j].A
		}
		return f.Cells[i].B < f.Cells[j].B
	})
	return json.Marshal(f)
}

// Save writes the samples to the store's file when they changed since the
// last save: to a temporary file beside it, then renamed over it, so a crash
// never leaves half a file. A store without a file saves nothing.
func (s *Store) Save() error {
	if s.path == "" {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	s.pruneAged(s.now())
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	data, err := s.marshal()
	s.dirty = false
	s.mu.Unlock()
	if err == nil {
		tmp := s.path + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, s.path)
		}
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true // the next save tries again
		s.mu.Unlock()
	}
	return err
}

// Run saves the samples every interval until ctx ends. Run it in its own
// goroutine, and call Save once more at shutdown.
func (s *Store) Run(ctx context.Context, interval time.Duration) {
	if s.path == "" {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Save(); err != nil {
				slog.Error("ping stats not saved", "path", s.path, "err", err)
			}
		}
	}
}
