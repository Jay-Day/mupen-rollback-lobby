package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIdleRulesDefaults(t *testing.T) {
	s, _, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing closes unless lobby.json says so.
	if s.MatchIdleMinutes != 0 || s.RoomIdleMinutes != 0 || s.MatchMaxMinutes != 0 || s.IdleWarningSeconds != 120 {
		t.Fatalf("defaults = %d, %d, %d, %d", s.MatchIdleMinutes, s.RoomIdleMinutes, s.MatchMaxMinutes,
			s.IdleWarningSeconds)
	}
	if got := s.IdleLimits(time.Minute); !got.Off() {
		t.Fatalf("the defaults have rules on: %+v", got)
	}
	s, _, err = Parse([]byte(`{"matchIdleMinutes": 20, "roomIdleMinutes": 120}`))
	if err != nil {
		t.Fatal(err)
	}
	want := IdleLimits{MatchIdle: 20 * time.Minute, RoomIdle: 2 * time.Hour, Warning: 2 * time.Minute}
	if got := s.IdleLimits(time.Minute); got != want {
		t.Fatalf("limits = %+v, want %+v", got, want)
	}
	// A shorter minute shortens everything, the warning's seconds with it.
	want = IdleLimits{MatchIdle: 20 * time.Second, RoomIdle: 120 * time.Second, Warning: 2 * time.Second}
	if got := s.IdleLimits(time.Second); got != want {
		t.Fatalf("limits with second-long minutes = %+v, want %+v", got, want)
	}
}

func TestIdleRulesRanges(t *testing.T) {
	for _, tc := range []struct {
		key   string
		value int
		ok    bool
	}{
		{"matchIdleMinutes", 0, true},
		{"matchIdleMinutes", 5, true},
		{"matchIdleMinutes", 1440, true},
		{"matchIdleMinutes", 4, false},
		{"matchIdleMinutes", 1441, false},
		{"matchIdleMinutes", -1, false},
		{"roomIdleMinutes", 0, true},
		{"roomIdleMinutes", 10, true},
		{"roomIdleMinutes", 10080, true},
		{"roomIdleMinutes", 9, false},
		{"roomIdleMinutes", 10081, false},
		{"matchMaxMinutes", 0, true},
		{"matchMaxMinutes", 30, true},
		{"matchMaxMinutes", 10080, true},
		{"matchMaxMinutes", 29, false},
		{"matchMaxMinutes", 10081, false},
		{"idleWarningSeconds", 30, true},
		{"idleWarningSeconds", 600, true},
		{"idleWarningSeconds", 29, false},
		{"idleWarningSeconds", 601, false},
		{"idleWarningSeconds", 0, false},
	} {
		s, _, err := Parse([]byte(fmt.Sprintf(`{%q: %d}`, tc.key, tc.value)))
		if (err == nil) != tc.ok {
			t.Fatalf("%s = %d: err = %v, want ok %v", tc.key, tc.value, err, tc.ok)
		}
		if err != nil && !strings.Contains(err.Error(), tc.key) {
			t.Fatalf("%s = %d: error doesn't name the key: %v", tc.key, tc.value, err)
		}
		if tc.ok && tc.value == 0 && tc.key != "idleWarningSeconds" {
			if l := s.IdleLimits(time.Minute); (tc.key == "matchIdleMinutes" && l.MatchIdle != 0) ||
				(tc.key == "roomIdleMinutes" && l.RoomIdle != 0) || (tc.key == "matchMaxMinutes" && l.MatchMax != 0) {
				t.Fatalf("%s = 0 should turn the rule off: %+v", tc.key, l)
			}
		}
	}
}

func TestIdleWarningIsShorterThanTheLimits(t *testing.T) {
	for _, tc := range []struct {
		cfg  string
		want time.Duration
	}{
		// At most half the shortest limit that's on.
		{`{"matchIdleMinutes": 5, "idleWarningSeconds": 600}`, 150 * time.Second},
		{`{"matchIdleMinutes": 0, "roomIdleMinutes": 10, "idleWarningSeconds": 600}`, 5 * time.Minute},
		{`{"matchIdleMinutes": 0, "roomIdleMinutes": 0, "matchMaxMinutes": 30, "idleWarningSeconds": 600}`, 10 * time.Minute},
		{`{"idleWarningSeconds": 90}`, 90 * time.Second},
		// With every rule off nothing is warned about; the value stays as set.
		{`{"matchIdleMinutes": 0, "roomIdleMinutes": 0, "idleWarningSeconds": 600}`, 10 * time.Minute},
	} {
		s, _, err := Parse([]byte(tc.cfg))
		if err != nil {
			t.Fatal(err)
		}
		if got := s.IdleLimits(time.Minute).Warning; got != tc.want {
			t.Fatalf("%s: warning = %v, want %v", tc.cfg, got, tc.want)
		}
	}
	s, _, _ := Parse([]byte(`{"matchIdleMinutes": 0, "roomIdleMinutes": 0}`))
	if !s.IdleLimits(time.Minute).Off() {
		t.Fatal("every rule off should be Off")
	}
}

func TestIdleRulesReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lobby.json")
	write(t, path, `{"matchIdleMinutes": 30, "matchMaxMinutes": 180}`)
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var seen []int
	st.OnChange(func(old, cur *Settings) { seen = append(seen, cur.MatchIdleMinutes) })

	// Out of range: logged, and the last good settings stay.
	write(t, path, `{"matchIdleMinutes": 3}`)
	st.Reload()
	if got := st.Get(); got.MatchIdleMinutes != 30 || got.MatchMaxMinutes != 180 || len(seen) != 0 {
		t.Fatalf("a bad edit: %d, %d, %v", got.MatchIdleMinutes, got.MatchMaxMinutes, seen)
	}
	write(t, path, `{"matchIdleMinutes": 0, "matchMaxMinutes": 180}`)
	st.Reload()
	if got := st.Get(); got.MatchIdleMinutes != 0 || got.IdleLimits(time.Minute).MatchIdle != 0 || len(seen) != 1 {
		t.Fatalf("turned off: %d, %v", got.MatchIdleMinutes, seen)
	}
	s1, _, _ := Parse([]byte(`{"matchIdleMinutes": 30}`))
	s2, _, _ := Parse([]byte(`{"matchIdleMinutes": 0}`))
	if changes := diff(s1, s2); len(changes) != 2 || changes[0] != "matchIdleMinutes" || changes[1] != "0 (was 30)" {
		t.Fatalf("reload diff = %v", changes)
	}
	// Taken out, the defaults are back: off.
	write(t, path, `{"matchIdleMinutes": 30, "matchMaxMinutes": 180}`)
	st.Reload()
	write(t, path, `{}`)
	st.Reload()
	if got := st.Get(); got.MatchIdleMinutes != 0 || got.MatchMaxMinutes != 0 || len(seen) != 3 {
		t.Fatalf("taken out: %d, %d, %v", got.MatchIdleMinutes, got.MatchMaxMinutes, seen)
	}
}
