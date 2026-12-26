package config

import (
	"fmt"
	"time"
)

// Bounds for the idle rules (matchIdleMinutes, roomIdleMinutes,
// matchMaxMinutes; 0 turns one off) and their warning. A limit shorter than
// its minimum would close rooms people are using: a match's menus, a room
// waiting on a friend.
const (
	MinMatchIdleMinutes   = 5
	MaxMatchIdleMinutes   = 24 * 60
	MinRoomIdleMinutes    = 10
	MaxRoomIdleMinutes    = 7 * 24 * 60
	MinMatchMaxMinutes    = 30
	MaxMatchMaxMinutes    = 7 * 24 * 60
	MinIdleWarningSeconds = 30
	MaxIdleWarningSeconds = 600
)

func (s *Settings) validateIdle() error {
	for _, f := range []struct {
		name     string
		value    int
		min, max int
	}{
		{"matchIdleMinutes", s.MatchIdleMinutes, MinMatchIdleMinutes, MaxMatchIdleMinutes},
		{"roomIdleMinutes", s.RoomIdleMinutes, MinRoomIdleMinutes, MaxRoomIdleMinutes},
		{"matchMaxMinutes", s.MatchMaxMinutes, MinMatchMaxMinutes, MaxMatchMaxMinutes},
	} {
		if f.value != 0 && (f.value < f.min || f.value > f.max) {
			return fmt.Errorf("%s must be %d-%d, or 0 to turn it off, got %d", f.name, f.min, f.max, f.value)
		}
	}
	if s.IdleWarningSeconds < MinIdleWarningSeconds || s.IdleWarningSeconds > MaxIdleWarningSeconds {
		return fmt.Errorf("idleWarningSeconds must be %d-%d, got %d",
			MinIdleWarningSeconds, MaxIdleWarningSeconds, s.IdleWarningSeconds)
	}
	return nil
}

// IdleLimits are the idle rules as durations, 0 for a rule that's off.
type IdleLimits struct {
	MatchIdle, RoomIdle, MatchMax time.Duration
	// Warning is how long before a close the room's members are warned:
	// idleWarningSeconds, but never more than half the shortest limit that's
	// on, so nobody is warned the moment a match starts.
	Warning time.Duration
}

// Off reports whether every rule is off.
func (l IdleLimits) Off() bool { return l.MatchIdle == 0 && l.RoomIdle == 0 && l.MatchMax == 0 }

// IdleLimits returns the idle rules with minute as the length of one of their
// minutes (and a sixtieth of it as one of the warning's seconds). The server
// passes time.Minute; tests pass less, to try the rules in seconds.
func (s *Settings) IdleLimits(minute time.Duration) IdleLimits {
	l := IdleLimits{
		MatchIdle: time.Duration(s.MatchIdleMinutes) * minute,
		RoomIdle:  time.Duration(s.RoomIdleMinutes) * minute,
		MatchMax:  time.Duration(s.MatchMaxMinutes) * minute,
		Warning:   time.Duration(s.IdleWarningSeconds) * minute / 60,
	}
	for _, limit := range []time.Duration{l.MatchIdle, l.RoomIdle, l.MatchMax} {
		if limit > 0 && l.Warning > limit/2 {
			l.Warning = limit / 2
		}
	}
	return l
}
