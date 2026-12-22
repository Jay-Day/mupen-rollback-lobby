package ws

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/config"
	"github.com/jay-day/rmgk-lobby/internal/protocol"
)

// The rulesets offered (lobby.json rulesets and hiddenRulesets;
// config/rulesets.go) reach clients as a lobby switch (switches.go):
// GAME_RULESETS after HELLO_OK, and again whenever what's offered changes. A
// reload changes it, and so does the clock passing a ruleset's from or until,
// for which Run keeps a timer. Nothing is enforced: a room keeps the options
// and preset name it has when the ruleset they came from changes or goes.

const (
	// Run's timer fires this long after a from or until, so that the wall
	// clock has passed it too, and at least this often, in case the wall
	// clock jumped.
	rulesetsSlack   = 50 * time.Millisecond
	rulesetsMaxWait = time.Hour
)

// rulesetsWire is the GAME_RULESETS payload for what cfg offers at t.
func rulesetsWire(cfg *config.Settings, t time.Time) string {
	payload := protocol.GameRulesetsPayload{Rulesets: cfg.ActiveRulesets(t), Hidden: cfg.HiddenRulesets}
	// Empty lists, not null: "none" isn't "no such message".
	if payload.Rulesets == nil {
		payload.Rulesets = []protocol.GameRuleset{}
	}
	if payload.Hidden == nil {
		payload.Hidden = []protocol.HiddenGameRuleset{}
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

// rulesetsWait is how long after t Run's timer waits for the next from or
// until; ok is false when none is coming.
func rulesetsWait(cfg *config.Settings, t time.Time) (time.Duration, bool) {
	next, ok := cfg.NextRulesetChange(t)
	if !ok {
		return 0, false
	}
	return min(next.Sub(t)+rulesetsSlack, rulesetsMaxWait), true
}

// armRulesets sets Run's timer for the next from or until, and returns what's
// offered now.
func (h *Hub) armRulesets(timer *time.Timer) string {
	cfg, at := h.cfg(), h.now()
	if wait, ok := rulesetsWait(cfg, at); ok {
		timer.Reset(wait)
	} else {
		timer.Stop()
	}
	return rulesetsWire(cfg, at)
}

// rulesetsDue is Run's when its timer fires: the clock may have passed a from
// or until since what was offered when the timer was set. Everyone hears what
// changed.
func (h *Hub) rulesetsDue(offered string) {
	cfg, at := h.cfg(), h.now()
	if rulesetsWire(cfg, at) != offered {
		logRulesetsOffered(cfg, at)
	}
	h.tellSwitches()
}

// rulesetsChanged follows each reload (settingsChanged): Run sets its timer
// again for the new from and until times, and rulesets that hosts couldn't
// pick are logged.
func (h *Hub) rulesetsChanged(old, cur *config.Settings) {
	select {
	case h.rulesetsKick <- struct{}{}:
	default: // Run has one waiting
	}
	was, _ := json.Marshal(old.Rulesets)
	now, _ := json.Marshal(cur.Rulesets)
	if !bytes.Equal(was, now) {
		h.warnFilteredRulesets(cur)
	}
}

// warnFilteredRulesets logs the rulesets whose name the chat filter blocks.
// A host who picks one sends it as the room's preset name, which is filtered
// like any other, so the room's game settings wouldn't change.
func (h *Hub) warnFilteredRulesets(cfg *config.Settings) {
	if h.mod == nil {
		return
	}
	for _, r := range cfg.Rulesets {
		labels := []string{r.Label}
		for _, text := range r.Translations {
			if text.Label != "" {
				labels = append(labels, text.Label)
			}
		}
		for _, label := range labels {
			if term, hit := h.mod.FilterMessage(label); hit {
				slog.Warn("ruleset name is blocked by the chat filter; hosts can't pick it",
					"game", r.Game, "id", r.ID, "label", label, "term", term)
			}
		}
	}
}

// logRulesetsOffered logs which rulesets cfg offers at t, as game/id.
func logRulesetsOffered(cfg *config.Settings, t time.Time) {
	offered := []string{}
	for _, r := range cfg.ActiveRulesets(t) {
		offered = append(offered, r.Game+"/"+r.ID)
	}
	slog.Info("game rulesets offered changed", "offered", offered, "hidden", len(cfg.HiddenRulesets))
}
