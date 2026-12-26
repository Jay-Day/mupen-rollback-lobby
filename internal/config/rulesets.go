package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jay-day/rmgk-lobby/internal/protocol"
)

// Rulesets are game settings presets the lobby offers on top of the ones in
// the clients' game options packs (a tournament's, for the week around it),
// and hiddenRulesets are pack presets it takes out of the clients' lists. A
// ruleset is only a named set of option ids the clients already have, so it
// can't add a patch; a client offers it only when its pack has every option.
// One with a pack preset's id stands in for that preset. Entries have a pack
// preset's fields, so clients load them as they load a pack's presets.

// Caps on rulesets and hiddenRulesets.
const (
	MaxRulesets            = 32
	MaxHiddenRulesets      = 64
	MaxRulesetLabel        = 48  // characters: as much of a preset as rooms show
	MaxRulesetDescription  = 300 // characters
	MaxRulesetExtraText    = 256 // bytes of a withPlayers description, the clients' limit
	MaxRulesetTranslations = 16  // languages per entry
	MaxRulesetOptions      = 16  // a match's most game options, withPlayers ones included
	MaxRulesetStageList    = 256 // characters of a share code (85 stages take 223)
	MaxRulesetsBytes       = 64 << 10
)

// Ruleset is one entry of lobby.json's rulesets: the preset clients get in
// GAME_RULESETS, and when they get it.
type Ruleset struct {
	protocol.GameRuleset
	// Offered from From (RFC 3339) until just before Until; nil is no limit.
	From  *time.Time `json:"from,omitempty"`
	Until *time.Time `json:"until,omitempty"`
}

// UnmarshalJSON refuses keys a ruleset doesn't have, where Parse only warns:
// a misspelled "until" would otherwise offer a tournament's ruleset for good.
func (r *Ruleset) UnmarshalJSON(data []byte) error {
	type plain Ruleset
	var p plain
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		var named struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(data, &named)
		return fmt.Errorf("ruleset %q: %w", named.ID, err)
	}
	*r = Ruleset(p)
	return nil
}

// OfferedAt reports whether r is offered at t.
func (r *Ruleset) OfferedAt(t time.Time) bool {
	return (r.From == nil || !t.Before(*r.From)) && (r.Until == nil || t.Before(*r.Until))
}

// ActiveRulesets returns the rulesets offered at t, in the file's order.
func (s *Settings) ActiveRulesets(t time.Time) []protocol.GameRuleset {
	var out []protocol.GameRuleset
	for i := range s.Rulesets {
		if s.Rulesets[i].OfferedAt(t) {
			out = append(out, s.Rulesets[i].GameRuleset)
		}
	}
	return out
}

// NextRulesetChange returns the first from or until after t, when the
// rulesets offered change next; ok is false when none is coming.
func (s *Settings) NextRulesetChange(t time.Time) (next time.Time, ok bool) {
	for _, r := range s.Rulesets {
		for _, edge := range []*time.Time{r.From, r.Until} {
			if edge != nil && edge.After(t) && (!ok || edge.Before(next)) {
				next, ok = *edge, true
			}
		}
	}
	return next, ok
}

func (s *Settings) validateRulesets() error {
	if len(s.Rulesets) > MaxRulesets {
		return fmt.Errorf("rulesets: at most %d, got %d", MaxRulesets, len(s.Rulesets))
	}
	type key struct{ game, id string }
	defined := make(map[key]bool, len(s.Rulesets))
	for i := range s.Rulesets {
		r := &s.Rulesets[i]
		if err := r.validate(); err != nil {
			return fmt.Errorf("ruleset %q: %w", r.ID, err)
		}
		if defined[key{r.Game, r.ID}] {
			return fmt.Errorf("rulesets: %q is there twice for %s", r.ID, r.Game)
		}
		defined[key{r.Game, r.ID}] = true
	}
	if len(s.HiddenRulesets) > MaxHiddenRulesets {
		return fmt.Errorf("hiddenRulesets: at most %d, got %d", MaxHiddenRulesets, len(s.HiddenRulesets))
	}
	hidden := make(map[key]bool, len(s.HiddenRulesets))
	for _, h := range s.HiddenRulesets {
		switch k := (key{h.Game, h.ID}); {
		case !validPackID(h.Game):
			return fmt.Errorf("hiddenRulesets: game %q isn't a game options pack id, such as smash-remix-2.0.1", h.Game)
		case !validOptionID(h.ID):
			return fmt.Errorf("hiddenRulesets: id %q isn't a preset id (1-32 of a-z, 0-9 and -)", h.ID)
		case hidden[k]:
			return fmt.Errorf("hiddenRulesets: %q is there twice for %s", h.ID, h.Game)
		case defined[k]:
			// The ruleset stands in for the pack's preset already.
			return fmt.Errorf("hiddenRulesets: %q for %s is one of the rulesets; leave out one or the other", h.ID, h.Game)
		default:
			hidden[k] = true
		}
	}
	if len(s.Rulesets) == 0 {
		s.Rulesets = nil
	}
	if len(s.HiddenRulesets) == 0 {
		s.HiddenRulesets = nil
	}
	all := protocol.GameRulesetsPayload{Hidden: s.HiddenRulesets}
	for _, r := range s.Rulesets {
		all.Rulesets = append(all.Rulesets, r.GameRuleset)
	}
	if b, _ := json.Marshal(all); len(b) > MaxRulesetsBytes {
		return fmt.Errorf("rulesets and hiddenRulesets: at most %d bytes together, got %d", MaxRulesetsBytes, len(b))
	}
	return nil
}

func (r *Ruleset) validate() error {
	switch {
	case !validOptionID(r.ID) || strings.HasPrefix(r.ID, "custom-") || strings.HasPrefix(r.ID, "user-"):
		return fmt.Errorf(`id must be 1-32 of a-z, 0-9 and "-", not starting with "custom-" or "user-"`)
	case !validPackID(r.Game):
		return fmt.Errorf("game must be the id of a game options pack, such as smash-remix-2.0.1")
	case !validRulesetLabel(r.Label):
		return fmt.Errorf("label must be 1-%d characters on one line, without spaces around them", MaxRulesetLabel)
	case !validRulesetText(r.Description, MaxRulesetDescription, 0):
		return fmt.Errorf("description must be up to %d characters on one line", MaxRulesetDescription)
	case r.From != nil && r.Until != nil && !r.From.Before(*r.Until):
		return fmt.Errorf("from must be before until")
	}
	if err := validateTranslations(r.Translations, MaxRulesetDescription, 0); err != nil {
		return err
	}
	if len(r.Options) == 0 {
		// Clients skip one, and a room can't name a preset without options:
		// the unchanged game is always there as Default.
		return fmt.Errorf("options must name at least one option")
	}
	on := make(map[string]bool, len(r.Options))
	for _, id := range r.Options {
		if !validOptionID(id) || on[id] {
			return fmt.Errorf("options: %q isn't an option id (1-32 of a-z, 0-9 and -) or is there twice", id)
		}
		on[id] = true
	}
	for id, list := range r.StageLists {
		if !on[id] {
			return fmt.Errorf("stageLists: %q isn't one of the ruleset's options", id)
		}
		if !validStageList(list) {
			return fmt.Errorf("stageLists: %q must be one of the option's preset lists or a share code such as STG-...", id)
		}
	}
	total := len(r.Options)
	players := map[int]bool{}
	for _, extra := range r.WithPlayers {
		if extra.MinPlayers < 2 || extra.MinPlayers > 4 || players[extra.MinPlayers] {
			return fmt.Errorf("withPlayers: minPlayers must be 2, 3 or 4, each once")
		}
		players[extra.MinPlayers] = true
		if len(extra.Options) == 0 {
			return fmt.Errorf("withPlayers: the entry for %d players names no options", extra.MinPlayers)
		}
		for _, id := range extra.Options {
			if !validOptionID(id) || on[id] {
				return fmt.Errorf("withPlayers: %q isn't an option id or is on already", id)
			}
			on[id] = true
		}
		total += len(extra.Options)
		if !validRulesetText(extra.Description, 0, MaxRulesetExtraText) {
			return fmt.Errorf("withPlayers: description must be up to %d bytes on one line", MaxRulesetExtraText)
		}
		if err := validateTranslations(extra.Translations, 0, MaxRulesetExtraText); err != nil {
			return fmt.Errorf("withPlayers: %w", err)
		}
	}
	if total > MaxRulesetOptions {
		return fmt.Errorf("options and withPlayers: at most %d options together, got %d", MaxRulesetOptions, total)
	}
	return nil
}

// validateTranslations checks translations' language codes and text, their
// descriptions held to maxRunes characters or maxBytes bytes.
func validateTranslations(translations map[string]protocol.GameRulesetText, maxRunes, maxBytes int) error {
	if len(translations) > MaxRulesetTranslations {
		return fmt.Errorf("translations: at most %d languages", MaxRulesetTranslations)
	}
	languages := make(map[string]bool, len(translations))
	for language, text := range translations {
		// Clients look them up without case ("ja_JP" falls back to "ja").
		lower := strings.ToLower(language)
		if !validLanguage(language) || languages[lower] {
			return fmt.Errorf("translations: %q isn't a language code such as ja, or is there twice", language)
		}
		languages[lower] = true
		if (text.Label != "" && !validRulesetLabel(text.Label)) || !validRulesetText(text.Description, maxRunes, maxBytes) {
			return fmt.Errorf("translations: %q's label or description is too long or isn't one line", language)
		}
	}
	return nil
}

// validRulesetLabel reports whether label passes for a room's preset name,
// which hosts send back when they pick the ruleset: 1-48 characters of one
// line, without spaces around them.
func validRulesetLabel(label string) bool {
	return label != "" && strings.TrimSpace(label) == label && validRulesetText(label, MaxRulesetLabel, 0)
}

// validRulesetText reports whether text is at most maxRunes characters, or
// maxBytes bytes (0: no limit of that kind), of one line that clients show
// as it is: UTF-8 without control, line break or direction characters, nor
// U+FFFD, which stands where text wasn't UTF-8.
func validRulesetText(text string, maxRunes, maxBytes int) bool {
	if !utf8.ValidString(text) || (maxRunes > 0 && utf8.RuneCountInString(text) > maxRunes) ||
		(maxBytes > 0 && len(text) > maxBytes) {
		return false
	}
	for _, r := range text {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || r == utf8.RuneError ||
			(r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069') {
			return false
		}
	}
	return true
}

// validOptionID reports whether id is an option or preset id: 1-32 of a-z,
// 0-9 and "-".
func validOptionID(id string) bool {
	return len(id) >= 1 && len(id) <= 32 && strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// validPackID reports whether id is a game options pack id, as clients take
// them: 1-64 of a-z, 0-9, ".", "_" and "-".
func validPackID(id string) bool {
	return len(id) >= 1 && len(id) <= 64 && strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789-._") == ""
}

// validLanguage reports whether code is a UI language code: 1-16 of letters,
// digits, "_" and "-".
func validLanguage(code string) bool {
	return len(code) >= 1 && len(code) <= 16 &&
		strings.Trim(code, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") == ""
}

// validStageList reports whether list names a stage list as a ruleset's
// stageLists may: one of the option's preset lists (an id that doesn't start
// with "user-", which are hosts' own lists), or a share code, the pack's
// prefix (1-8 of A-Z) and "-" and the code (0-9, A-Z and "-").
func validStageList(list string) bool {
	if validOptionID(list) {
		return !strings.HasPrefix(list, "user-")
	}
	prefix, code, ok := strings.Cut(list, "-")
	return ok && len(list) <= MaxRulesetStageList && len(prefix) >= 1 && len(prefix) <= 8 &&
		strings.Trim(prefix, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" &&
		code != "" && strings.Trim(code, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") == ""
}
