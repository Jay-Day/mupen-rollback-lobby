package pingstats

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestStore(t *testing.T, path string) (*Store, *fakeClock) {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Open checks saved samples against the real clock, so start near it.
	clk := &fakeClock{t: time.Now().UTC().Truncate(time.Second)}
	s.SetClock(clk.now)
	return s, clk
}

// pair returns a sample between the i-th PC pair (its own two addresses).
func pair(i int, a, b string, rtt int) Sample {
	return Sample{
		AddrA: fmt.Sprintf("198.51.100.%d", i), AddrB: fmt.Sprintf("203.0.113.%d", i),
		BucketA: a, BucketB: b, RTTMs: rtt,
	}
}

// tableAfter returns the table once the cached one may be rebuilt.
func tableAfter(s *Store, clk *fakeClock) []Cell {
	clk.advance(tableMinAge)
	return s.Table()
}

func find(cells []Cell, a, b string) (Cell, bool) {
	for _, c := range cells {
		if c.A == a && c.B == b {
			return c, true
		}
	}
	return Cell{}, false
}

func TestBucket(t *testing.T) {
	cases := []struct{ country, region, want string }{
		{"", "", ""},
		{"", "us-east", ""},
		{"US", "us-east", "US:us-east"},
		{"US", "", "US"},
		{"CA", "us-central", "CA:us-central"},
		{"MX", "us-west", "MX:us-west"},
		{"BR", "sa", "BR"},
		{"DE", "eu-west", "DE"},
		{"PR", "us-east", "PR"}, // only the countries the time zone splits keep a region
		{"ZA", "", "ZA"},
	}
	for _, tc := range cases {
		if got := Bucket(tc.country, tc.region); got != tc.want {
			t.Errorf("Bucket(%q, %q) = %q, want %q", tc.country, tc.region, got, tc.want)
		}
	}
}

func TestMedian(t *testing.T) {
	for _, tc := range []struct {
		in   []int
		want int
	}{
		{[]int{5}, 5},
		{[]int{3, 1, 2}, 2},
		{[]int{10, 20}, 15},
		{[]int{10, 21}, 16}, // halves round up
		{[]int{100, 1, 50, 2}, 26},
	} {
		if got := median(append([]int(nil), tc.in...)); got != tc.want {
			t.Errorf("median(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestCellNeedsFiveSamplesFromThreePairs(t *testing.T) {
	s, clk := newTestStore(t, "")
	// 4 samples from 4 pairs: not yet
	for i := 1; i <= 4; i++ {
		if !s.Add(pair(i, "US:us-east", "BR", 100+i)) {
			t.Fatalf("sample %d refused", i)
		}
	}
	if cells := s.Table(); len(cells) != 0 {
		t.Fatalf("published with 4 samples: %+v", cells)
	}
	// the fifth publishes it, filed under the ordered pair of places
	s.Add(pair(5, "US:us-east", "BR", 200))
	cells := tableAfter(s, clk)
	c, ok := find(cells, "BR", "US:us-east")
	if !ok || len(cells) != 1 {
		t.Fatalf("table %+v, want one BR/US:us-east cell", cells)
	}
	if c.Ms != 103 || c.N != 5 || c.HasBackbone {
		t.Fatalf("cell %+v, want median 103 of 5, no backbone", c)
	}

	// Five samples from only two PC pairs don't publish (the pairs come back
	// after the dedupe window).
	s2, clk2 := newTestStore(t, "")
	for round := 0; round < 3; round++ {
		for i := 1; i <= 2; i++ {
			if !s2.Add(pair(i, "DE", "FR", 30)) {
				t.Fatalf("round %d pair %d refused", round, i)
			}
		}
		clk2.advance(DedupeWindow)
	}
	if cells := tableAfter(s2, clk2); len(cells) != 0 {
		t.Fatalf("6 samples from 2 pairs published: %+v", cells)
	}
	s2.Add(pair(3, "FR", "DE", 40))
	if c, ok := find(tableAfter(s2, clk2), "DE", "FR"); !ok || c.N != 7 || c.Ms != 30 {
		t.Fatalf("third pair: %+v %v", c, ok)
	}
}

func TestSameBucketCell(t *testing.T) {
	s, clk := newTestStore(t, "")
	for i := 1; i <= 5; i++ {
		s.Add(pair(i, "JP", "JP", 20))
	}
	if c, ok := find(tableAfter(s, clk), "JP", "JP"); !ok || c.Ms != 20 {
		t.Fatalf("same-place cell %+v %v", c, ok)
	}
}

func TestOnePairPerSixHoursFirstWins(t *testing.T) {
	s, clk := newTestStore(t, "")
	first := pair(1, "US:us-west", "JP", 120)
	if !s.Add(first) {
		t.Fatal("first refused")
	}
	// the other end reporting the same link, addresses the other way round
	other := first
	other.AddrA, other.AddrB = first.AddrB, first.AddrA
	other.RTTMs = 400
	if s.Add(other) {
		t.Fatal("the other end's report of the same link was kept")
	}
	clk.advance(DedupeWindow - time.Second)
	if s.Add(first) {
		t.Fatal("kept again inside the window")
	}
	clk.advance(time.Second)
	if !s.Add(other) {
		t.Fatal("refused after the window")
	}
	if _, n := s.Counts(); n != 2 {
		t.Fatalf("%d samples, want 2", n)
	}
}

func TestNetwork(t *testing.T) {
	for in, want := range map[string]string{
		"198.51.100.7":              "198.51.100.7",
		"::ffff:198.51.100.7":       "198.51.100.7",
		"2001:db8:1:2:a:b:c:d":      "2001:db8:1:2::/64",
		"2001:db8:1:2::1":           "2001:db8:1:2::/64",
		"2001:db8:1:3::1":           "2001:db8:1:3::/64",
		"fe80::1%eth0":              "fe80::/64",
		"":                          "",
		"somewhere":                 "",
		"198.51.100.7:27888":        "",
		"2001:0DB8:0001:0002:0::0a": "2001:db8:1:2::/64",
	} {
		if got := Network(in); got != want {
			t.Errorf("Network(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIPv6CountsAsItsNetwork(t *testing.T) {
	s, clk := newTestStore(t, "")
	add := func(a, b string) bool {
		smp := Sample{AddrA: a, AddrB: b, BucketA: "US:us-east", BucketB: "BR", RTTMs: 100}
		would := s.WouldAdd(smp)
		if kept := s.Add(smp); kept != would {
			t.Fatalf("%s-%s: WouldAdd %v, Add %v", a, b, would, kept)
		}
		return would
	}
	if add("2001:db8:1:2::10", "2001:db8:1:2:aaaa:bbbb:cccc:dddd") {
		t.Fatal("two PCs in one /64 were kept")
	}
	if !add("2001:db8:1:2::10", "2001:db8:9:9::1") {
		t.Fatal("two /64s refused")
	}
	// The same homes with new privacy addresses, either way round.
	if add("2001:db8:1:2:1234::1", "2001:db8:9:9::1") || add("2001:db8:9:9:5678::2", "2001:db8:1:2:4321::3") {
		t.Fatal("a new privacy address counted as a new pair")
	}
	if !add("2001:db8:1:3::10", "2001:db8:9:9::1") {
		t.Fatal("a neighboring /64 refused")
	}
	// IPv4 counts whole, also written as IPv6.
	if !add("198.51.100.1", "198.51.100.2") || !add("198.51.100.1", "198.51.100.3") {
		t.Fatal("IPv4 neighbors refused")
	}
	if add("::ffff:198.51.100.1", "198.51.100.1") || add("::ffff:198.51.100.1", "198.51.100.2") {
		t.Fatal("an IPv4-mapped address counted as another address")
	}
	// Back after the window, a home is still the same pair.
	clk.advance(DedupeWindow)
	if !add("2001:db8:1:2:ffff::1", "2001:db8:9:9::7") {
		t.Fatal("refused after the window")
	}
	tags := map[uint32]bool{}
	for _, e := range s.cells[makeKey("US:us-east", "BR")] {
		tags[e.tag] = true
	}
	if len(tags) != 4 {
		t.Fatalf("%d distinct pairs, want 4", len(tags))
	}
}

func TestWouldAddFilesNothing(t *testing.T) {
	s, _ := newTestStore(t, "")
	smp := pair(1, "US:us-east", "BR", 100)
	if !s.WouldAdd(smp) || !s.WouldAdd(smp) {
		t.Fatal("a sample that would be kept was refused")
	}
	if _, n := s.Counts(); n != 0 {
		t.Fatalf("asking filed %d samples", n)
	}
	if !s.Add(smp) || s.WouldAdd(smp) {
		t.Fatal("WouldAdd disagrees with Add")
	}
}

func TestInvalidSamplesAreRefused(t *testing.T) {
	s, _ := newTestStore(t, "")
	good := pair(1, "US:us-east", "BR", 100)
	for name, bad := range map[string]func(*Sample){
		"rtt 0":        func(x *Sample) { x.RTTMs = 0 },
		"rtt too high": func(x *Sample) { x.RTTMs = MaxRTT + 1 },
		"no place":     func(x *Sample) { x.BucketA = "" },
		"odd place":    func(x *Sample) { x.BucketB = "BR<script>" },
		"long place":   func(x *Sample) { x.BucketB = strings.Repeat("A", maxBucketLen+1) },
		"no address":   func(x *Sample) { x.AddrB = "" },
		"same address": func(x *Sample) { x.AddrB = x.AddrA },
		"negative rtt": func(x *Sample) { x.RTTMs = -5 },
		"bad address":  func(x *Sample) { x.AddrA = "somewhere" },
	} {
		smp := good
		bad(&smp)
		if s.Add(smp) {
			t.Errorf("%s: kept", name)
		}
	}
	if !s.Add(good) {
		t.Fatal("a refused sample took the pair's slot")
	}
}

func TestBackboneCapsLastMile(t *testing.T) {
	s, _ := newTestStore(t, "")
	smp := pair(1, "GB", "US:us-east", 300)
	smp.LastMileA, smp.LastMileB = 200, 20
	if !s.Add(smp) {
		t.Fatal("sample refused")
	}
	for _, samples := range s.cells {
		for _, e := range samples {
			if e.backbone != 300-MaxLastMile-20 {
				t.Fatalf("backbone %d, want %d", e.backbone, 300-MaxLastMile-20)
			}
		}
	}
}

func TestBackbone(t *testing.T) {
	s, clk := newTestStore(t, "")
	add := func(i, rtt, lmA, lmB int) {
		smp := pair(i, "GB", "US:us-east", rtt)
		smp.LastMileA, smp.LastMileB = lmA, lmB
		if !s.Add(smp) {
			t.Fatalf("sample %d refused", i)
		}
	}
	// four with both last miles, one with only one side
	add(1, 90, 10, 10) // 70
	add(2, 100, 5, 15) // 80
	add(3, 80, 50, 50) // never below 0
	add(4, 95, 10, 5)  // 80
	add(5, 85, 10, 0)  // unknown
	c, ok := find(tableAfter(s, clk), "GB", "US:us-east")
	if !ok || c.HasBackbone || c.Ms != 90 {
		t.Fatalf("cell %+v (%v), want ms 90 and no backbone with 4 known", c, ok)
	}
	add(6, 110, 20, 20) // 70
	c, _ = find(tableAfter(s, clk), "GB", "US:us-east")
	// backbones 70, 80, 0, 80, 70: median 70
	if !c.HasBackbone || c.BackboneMs != 70 || c.N != 6 {
		t.Fatalf("cell %+v, want backbone 70 of 6", c)
	}
}

func TestBackboneNeedsThreePairs(t *testing.T) {
	s, clk := newTestStore(t, "")
	add := func(i, rtt, lastMile int) {
		t.Helper()
		smp := pair(i, "GB", "US:us-east", rtt)
		smp.LastMileA, smp.LastMileB = lastMile, lastMile
		if !s.Add(smp) {
			t.Fatalf("pair %d refused", i)
		}
	}
	// The cell has 4 pairs, but only two of them know their last miles.
	add(3, 100, 0)
	add(4, 100, 0)
	for round := 0; round < 3; round++ {
		add(1, 100, 10)
		add(2, 100, 10)
		clk.advance(DedupeWindow)
	}
	c, ok := find(tableAfter(s, clk), "GB", "US:us-east")
	if !ok || c.N != 8 || c.HasBackbone {
		t.Fatalf("cell %+v (%v), want 8 samples and no backbone from 2 pairs", c, ok)
	}
	add(3, 100, 10)
	c, _ = find(tableAfter(s, clk), "GB", "US:us-east")
	if !c.HasBackbone || c.BackboneMs != 80 {
		t.Fatalf("cell %+v, want backbone 80 from the third pair", c)
	}
}

func TestOnePairDoesNotDominateACell(t *testing.T) {
	s, clk := newTestStore(t, "")
	add := func(i, rtt int) {
		t.Helper()
		smp := pair(i, "JP", "US:us-west", rtt)
		smp.LastMileA, smp.LastMileB = 5, 5
		if !s.Add(smp) {
			t.Fatalf("pair %d refused", i)
		}
	}
	// One pair plays all day, every day, over a bad link.
	for i := 0; i < 20; i++ {
		add(1, 400)
		clk.advance(DedupeWindow)
	}
	add(2, 110)
	add(3, 120)
	c, ok := find(tableAfter(s, clk), "JP", "US:us-west")
	if !ok || c.N != 22 || c.Ms != 120 || !c.HasBackbone || c.BackboneMs != 110 {
		t.Fatalf("cell %+v (%v), want ms 120 and backbone 110 of 22", c, ok)
	}
	// More from it moves nothing.
	for i := 0; i < 20; i++ {
		add(1, 400)
		clk.advance(DedupeWindow)
	}
	if c, _ = find(tableAfter(s, clk), "JP", "US:us-west"); c.N != 42 || c.Ms != 120 || c.BackboneMs != 110 {
		t.Fatalf("cell %+v, want it unmoved", c)
	}
}

func TestSamplesAgeOut(t *testing.T) {
	s, clk := newTestStore(t, "")
	start := clk.t
	for i := 1; i <= 5; i++ {
		s.Add(pair(i, "AU", "NZ", 40))
		clk.advance(time.Hour)
	}
	clk.t = start.Add(MaxAge - time.Minute)
	if _, ok := find(s.Table(), "AU", "NZ"); !ok {
		t.Fatal("not published while every sample is under 90 days old")
	}
	// The oldest sample passes 90 days: four left, so the cell goes. Without
	// new samples the cached table catches up within tableMaxAge.
	clk.advance(2 * time.Minute)
	if _, ok := find(s.Table(), "AU", "NZ"); !ok {
		t.Fatal("the cached table changed before its rebuild")
	}
	clk.advance(tableMaxAge)
	if cells := s.Table(); len(cells) != 0 {
		t.Fatalf("aged samples still published: %+v", cells)
	}
	if _, n := s.Counts(); n >= 5 {
		t.Fatalf("aged samples still held: %d", n)
	}
}

func TestCellKeepsItsNewestSamples(t *testing.T) {
	s, clk := newTestStore(t, "")
	for i := 0; i < MaxSamplesPerCell+50; i++ {
		rtt := 300
		if i >= 50 {
			rtt = 100 // the newest MaxSamplesPerCell
		}
		smp := pair(i%250, "IN", "SG", rtt)
		smp.AddrA = fmt.Sprintf("10.0.%d.%d", i/250, i%250)
		if !s.Add(smp) {
			t.Fatalf("sample %d refused", i)
		}
		clk.advance(time.Second)
	}
	c, ok := find(tableAfter(s, clk), "IN", "SG")
	if !ok || c.N != MaxSamplesPerCell || c.Ms != 100 {
		t.Fatalf("cell %+v, want the newest %d at 100", c, MaxSamplesPerCell)
	}
}

func TestTableIsCached(t *testing.T) {
	s, clk := newTestStore(t, "")
	for i := 1; i <= 5; i++ {
		s.Add(pair(i, "CL", "AR", 30))
	}
	if c, _ := find(s.Table(), "AR", "CL"); c.N != 5 {
		t.Fatalf("first build: %+v", c)
	}
	s.Add(pair(6, "CL", "AR", 30))
	clk.advance(tableMinAge - time.Second)
	if c, _ := find(s.Table(), "AR", "CL"); c.N != 5 {
		t.Fatalf("rebuilt within a minute: %+v", c)
	}
	clk.advance(time.Second)
	if c, _ := find(s.Table(), "AR", "CL"); c.N != 6 {
		t.Fatalf("not rebuilt after a minute: %+v", c)
	}
}

func TestPersistenceRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pingstats.json")
	s, clk := newTestStore(t, path)
	for i := 1; i <= 4; i++ {
		smp := pair(i, "US:us-central", "MX:us-central", 50+i)
		if i%2 == 0 {
			smp.LastMileA, smp.LastMileB = 10, 12
		}
		s.Add(smp)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// no addresses (nor any piece of one) and no names
	for _, frag := range []string{"198.51.100", "203.0.113", "username"} {
		if strings.Contains(string(data), frag) {
			t.Fatalf("file holds %q: %s", frag, data)
		}
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temporary file left behind: %v", err)
	}

	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r.SetClock(clk.now)
	if cells, n := r.Counts(); cells != 1 || n != 4 {
		t.Fatalf("reloaded %d cells, %d samples", cells, n)
	}
	// Pair 1 again after a restart is still pair 1: five samples, four pairs.
	clk.advance(DedupeWindow)
	again := pair(1, "US:us-central", "MX:us-central", 60)
	if !r.Add(again) {
		t.Fatal("refused after the restart")
	}
	c, ok := find(r.Table(), "MX:us-central", "US:us-central")
	// Pair 1's median is 56 (51 and 60), beside 52, 53 and 54.
	if !ok || c.N != 5 || c.Ms != 54 {
		t.Fatalf("cell after reload %+v (%v)", c, ok)
	}
	r.mu.Lock()
	pairs := map[uint32]bool{}
	backbones := 0
	for _, e := range r.cells[makeKey("US:us-central", "MX:us-central")] {
		pairs[e.tag] = true
		if e.backbone >= 0 {
			backbones++
		}
	}
	r.mu.Unlock()
	if len(pairs) != 4 || backbones != 2 {
		t.Fatalf("%d distinct pairs and %d backbones after reload, want 4 and 2", len(pairs), backbones)
	}

	// Nothing changed since: nothing written.
	r2, _ := Open(path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := r2.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("an unchanged store was written")
	}
}

func TestOpen(t *testing.T) {
	dir := t.TempDir()
	// missing and empty files are empty stores
	for _, name := range []string{"missing.json", "empty.json"} {
		path := filepath.Join(dir, name)
		if name == "empty.json" {
			os.WriteFile(path, []byte("\n"), 0o600)
		}
		s, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c, n := s.Counts(); c != 0 || n != 0 || s.Path() != path {
			t.Fatalf("%s: %d cells %d samples, path %q", name, c, n, s.Path())
		}
	}
	// a malformed file is an error, so the caller doesn't overwrite it
	for name, body := range map[string]string{
		"garbage.json": "{not json",
		"version.json": `{"version": 99, "salt": "00112233445566778899aabbccddeeff", "cells": []}`,
		"nosalt.json":  `{"version": 1, "salt": "", "cells": []}`,
	} {
		path := filepath.Join(dir, name)
		os.WriteFile(path, []byte(body), 0o600)
		if _, err := Open(path); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	// samples that make no sense are dropped, the rest kept
	now := time.Now().Unix()
	body := fmt.Sprintf(`{"version": 1, "salt": "00112233445566778899aabbccddeeff", "cells": [
		{"a": "US:us-east", "b": "BR", "samples": [
			{"t": %d, "ms": 100, "p": "0a0b0c"},
			{"t": %d, "ms": 0, "p": "0a0b0d"},
			{"t": %d, "ms": 100, "p": "zz"},
			{"t": %d, "ms": 100, "p": "0a0b0e"},
			{"t": %d, "ms": 100, "bb": -4, "p": "0a0b0f"}
		]},
		{"a": "<bad>", "b": "BR", "samples": [{"t": %d, "ms": 100, "p": "0a0b0c"}]}
	]}`, now, now, now, now-int64(MaxAge/time.Second)-10, now, now)
	path := filepath.Join(dir, "mixed.json")
	os.WriteFile(path, []byte(body), 0o600)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if c, n := s.Counts(); c != 1 || n != 2 {
		t.Fatalf("kept %d cells, %d samples; want 1 and 2", c, n)
	}
	s.mu.Lock()
	for _, e := range s.cells[makeKey("BR", "US:us-east")] {
		if e.backbone != -1 {
			t.Errorf("a negative backbone was kept: %+v", e)
		}
	}
	s.mu.Unlock()
}

func TestMemoryOnlyStoreSavesNothing(t *testing.T) {
	s := New()
	s.Add(pair(1, "US:us-east", "BR", 100))
	if err := s.Save(); err != nil || s.Path() != "" {
		t.Fatalf("Save = %v, path %q", err, s.Path())
	}
}

func TestSaveFailureKeepsTheChanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing-dir", "pingstats.json")
	s, _ := newTestStore(t, path)
	s.Add(pair(1, "US:us-east", "BR", 100))
	if err := s.Save(); err == nil {
		t.Fatal("saved into a folder that doesn't exist")
	}
	if err := os.Mkdir(filepath.Join(dir, "missing-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, n := r.Counts(); n != 1 {
		t.Fatalf("%d samples saved, want 1", n)
	}
}

func TestCellCountIsBounded(t *testing.T) {
	s, clk := newTestStore(t, "")
	for i := 0; i < maxCells+10; i++ {
		smp := pair(1, fmt.Sprintf("A%d", i), "ZZZ", 100)
		smp.AddrA = fmt.Sprintf("10.%d.%d.1", i/250, i%250)
		if !s.Add(smp) {
			t.Fatalf("sample %d refused", i)
		}
		clk.advance(time.Second)
	}
	if cells, _ := s.Counts(); cells != maxCells {
		t.Fatalf("%d cells, want %d", cells, maxCells)
	}
	s.mu.Lock()
	_, oldest := s.cells[makeKey("A0", "ZZZ")]
	_, newest := s.cells[makeKey(fmt.Sprintf("A%d", maxCells+9), "ZZZ")]
	s.mu.Unlock()
	if oldest || !newest {
		t.Fatalf("evicted the wrong cells: oldest kept %v, newest kept %v", oldest, newest)
	}
}
