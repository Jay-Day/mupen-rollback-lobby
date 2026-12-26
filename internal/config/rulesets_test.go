package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jay-day/rmgk-lobby/internal/protocol"
)

// tournamentWeek is a lobby.json with a ruleset for a tournament week, one
// that edits a shipped preset, and a shipped preset taken out.
const tournamentWeek = `{
  "rulesets": [
    {
      "id": "maafia-monthly",
      "game": "smash-remix-2.0.1",
      "label": "Maafia Monthly",
      "description": "December bracket rules",
      "translations": { "ja": { "label": "マアフィア月例", "description": "12月のルール" } },
      "options": ["stage-list", "skip-to-css", "tournament-profile"],
      "stageLists": { "stage-list": "STG-220C-9K3F" },
      "withPlayers": [ { "minPlayers": 4, "options": ["teams-default"], "description": "starts on Team Battle",
        "translations": { "ja": { "description": "チーム戦で始まる" } } } ],
      "from": "2026-12-28T00:00:00Z",
      "until": "2027-01-04T00:00:00Z"
    },
    {
      "id": "remix-tournament",
      "game": "smash-remix-2.0.1",
      "label": "Remix Tournament",
      "options": ["stage-list", "skip-to-css", "tournament-profile"],
      "stageLists": { "stage-list": "competitive" }
    }
  ],
  "hiddenRulesets": [ { "game": "smash-remix-2.0.1", "id": "vanilla-tournament" } ]
}`

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestRulesetsDefaultToNone(t *testing.T) {
	for _, data := range []string{``, `{}`, `{"rulesets": [], "hiddenRulesets": []}`} {
		s, unknown, err := Parse([]byte(data))
		if err != nil || len(unknown) != 0 {
			t.Fatalf("Parse(%s): %v, unknown %v", data, err, unknown)
		}
		if s.Rulesets != nil || s.HiddenRulesets != nil || s.ActiveRulesets(time.Now()) != nil {
			t.Fatalf("Parse(%s): rulesets %v, hidden %v", data, s.Rulesets, s.HiddenRulesets)
		}
		if _, ok := s.NextRulesetChange(time.Now()); ok {
			t.Fatalf("Parse(%s): a ruleset change is coming", data)
		}
	}
	// Empty is the same as left out: no change to log.
	s, _, _ := Parse([]byte(`{"rulesets": []}`))
	if changes := diff(Defaults(), s); len(changes) != 0 {
		t.Fatalf("reload diff = %v", changes)
	}
}

func TestRulesetsParse(t *testing.T) {
	s, unknown, err := Parse([]byte(tournamentWeek))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("Parse: %v, unknown %v", err, unknown)
	}
	if len(s.Rulesets) != 2 || len(s.HiddenRulesets) != 1 {
		t.Fatalf("rulesets %+v, hidden %+v", s.Rulesets, s.HiddenRulesets)
	}
	r := s.Rulesets[0]
	want := protocol.GameRuleset{
		ID: "maafia-monthly", Game: "smash-remix-2.0.1", Label: "Maafia Monthly", Description: "December bracket rules",
		Translations: map[string]protocol.GameRulesetText{"ja": {Label: "マアフィア月例", Description: "12月のルール"}},
		Options:      []string{"stage-list", "skip-to-css", "tournament-profile"},
		StageLists:   map[string]string{"stage-list": "STG-220C-9K3F"},
		WithPlayers: []protocol.GameRulesetExtra{{MinPlayers: 4, Options: []string{"teams-default"},
			Description: "starts on Team Battle", Translations: map[string]protocol.GameRulesetText{"ja": {Description: "チーム戦で始まる"}}}},
	}
	if !reflect.DeepEqual(r.GameRuleset, want) {
		t.Fatalf("ruleset = %+v\nwant %+v", r.GameRuleset, want)
	}
	if !r.From.Equal(at("2026-12-28T00:00:00Z")) || !r.Until.Equal(at("2027-01-04T00:00:00Z")) {
		t.Fatalf("from %v, until %v", r.From, r.Until)
	}
	if s.Rulesets[1].From != nil || s.Rulesets[1].Until != nil {
		t.Fatal("a ruleset without from or until got one")
	}
	if s.HiddenRulesets[0] != (protocol.HiddenGameRuleset{Game: "smash-remix-2.0.1", ID: "vanilla-tournament"}) {
		t.Fatalf("hidden = %+v", s.HiddenRulesets)
	}
}

func TestRulesetsWhenOffered(t *testing.T) {
	s, _, err := Parse([]byte(tournamentWeek))
	if err != nil {
		t.Fatal(err)
	}
	ids := func(when string) []string {
		var out []string
		for _, r := range s.ActiveRulesets(at(when)) {
			out = append(out, r.ID)
		}
		return out
	}
	for _, tc := range []struct {
		when string
		want []string
		next string // "" for none coming
	}{
		{"2026-12-01T00:00:00Z", []string{"remix-tournament"}, "2026-12-28T00:00:00Z"},
		{"2026-12-27T23:59:59Z", []string{"remix-tournament"}, "2026-12-28T00:00:00Z"},
		// From is in, until is out.
		{"2026-12-28T00:00:00Z", []string{"maafia-monthly", "remix-tournament"}, "2027-01-04T00:00:00Z"},
		{"2027-01-03T23:59:59Z", []string{"maafia-monthly", "remix-tournament"}, "2027-01-04T00:00:00Z"},
		{"2027-01-04T00:00:00Z", []string{"remix-tournament"}, ""},
	} {
		if got := ids(tc.when); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("at %s: offered %v, want %v", tc.when, got, tc.want)
		}
		next, ok := s.NextRulesetChange(at(tc.when))
		if ok != (tc.next != "") || (ok && !next.Equal(at(tc.next))) {
			t.Fatalf("at %s: next change %v (%v), want %q", tc.when, next, ok, tc.next)
		}
	}
	// The soonest edge of any ruleset.
	two, _, err := Parse([]byte(`{"rulesets": [
		{"id": "a", "game": "g", "label": "A", "options": ["x"], "until": "2027-02-01T00:00:00Z"},
		{"id": "b", "game": "g", "label": "B", "options": ["x"], "from": "2027-01-15T00:00:00Z"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if next, ok := two.NextRulesetChange(at("2027-01-01T00:00:00Z")); !ok || !next.Equal(at("2027-01-15T00:00:00Z")) {
		t.Fatalf("next change %v %v", next, ok)
	}
}

func TestRulesetsRejected(t *testing.T) {
	// valid with fields replaced or added.
	entry := func(fields string) string {
		return `{"rulesets": [{"id": "maafia-monthly", "game": "smash-remix-2.0.1", "label": "Maafia Monthly",
			"options": ["stage-list", "skip-to-css"]` + fields + `}]}`
	}
	if _, _, err := Parse([]byte(entry(``))); err != nil {
		t.Fatalf("the base entry: %v", err)
	}
	long := strings.Repeat("x", 49)
	for name, data := range map[string]string{
		"misspelled key":            entry(`, "untill": "2027-01-04T00:00:00Z"`),
		"no id":                     `{"rulesets": [{"game": "g", "label": "L", "options": ["x"]}]}`,
		"id with capitals":          entry(`, "id": "Maafia"`),
		"id too long":               entry(`, "id": "` + strings.Repeat("a", 33) + `"`),
		"custom- id":                entry(`, "id": "custom-cup"`),
		"user- id":                  entry(`, "id": "user-0badc0de"`),
		"no game":                   `{"rulesets": [{"id": "a", "label": "L", "options": ["x"]}]}`,
		"game with space":           entry(`, "game": "smash remix"`),
		"no label":                  `{"rulesets": [{"id": "a", "game": "g", "options": ["x"]}]}`,
		"label too long":            entry(`, "label": "` + long + `"`),
		"label with spaces":         entry(`, "label": " Maafia "`),
		"label on two lines":        entry(`, "label": "Maafia\nMonthly"`),
		"label line separator":      entry(`, "label": "Maafia\u2028Monthly"`),
		"label bidi override":       entry(`, "label": "\u202eMaafia"`),
		"label U+FFFD":              entry(`, "label": "Maafia \ufffd"`),
		"description too long":      entry(`, "description": "` + strings.Repeat("d", 301) + `"`),
		"no options":                entry(`, "options": []`),
		"bad option id":             entry(`, "options": ["Stage List"]`),
		"option twice":              entry(`, "options": ["x", "x"]`),
		"17 options":                entry(`, "options": [` + optionList(17) + `]`),
		"stage list not on":         entry(`, "stageLists": {"other": "competitive"}`),
		"stage list user-":          entry(`, "stageLists": {"stage-list": "user-0badc0de"}`),
		"stage list lowercase code": entry(`, "stageLists": {"stage-list": "stg-220C"}`),
		"stage list bad code":       entry(`, "stageLists": {"stage-list": "STG-220c"}`),
		"stage list long code":      entry(`, "stageLists": {"stage-list": "STG-` + strings.Repeat("A", 253) + `"}`),
		"stage list prefix":         entry(`, "stageLists": {"stage-list": "STAGELIST-220C"}`),
		"withPlayers 5":             entry(`, "withPlayers": [{"minPlayers": 5, "options": ["t"]}]`),
		"withPlayers twice":         entry(`, "withPlayers": [{"minPlayers": 4, "options": ["t"]}, {"minPlayers": 4, "options": ["u"]}]`),
		"withPlayers empty":         entry(`, "withPlayers": [{"minPlayers": 4, "options": []}]`),
		"withPlayers on already":    entry(`, "withPlayers": [{"minPlayers": 4, "options": ["skip-to-css"]}]`),
		"withPlayers too many":      entry(`, "withPlayers": [{"minPlayers": 4, "options": [` + optionList(15) + `]}]`),
		"withPlayers long description": entry(`, "withPlayers": [{"minPlayers": 4, "options": ["t"], "description": "` +
			strings.Repeat("チ", 86) + `"}]`),
		"withPlayers unknown key": entry(`, "withPlayers": [{"minPlayers": 4, "options": ["t"], "players": 4}]`),
		"translation key":         entry(`, "translations": {"j a": {"label": "x"}}`),
		"translation twice":       entry(`, "translations": {"ja": {"label": "x"}, "JA": {"label": "y"}}`),
		"translation label long":  entry(`, "translations": {"ja": {"label": "` + long + `"}}`),
		"translation unknown key": entry(`, "translations": {"ja": {"name": "x"}}`),
		"from after until":        entry(`, "from": "2027-01-04T00:00:00Z", "until": "2026-12-28T00:00:00Z"`),
		"from equals until":       entry(`, "from": "2027-01-04T00:00:00Z", "until": "2027-01-04T00:00:00Z"`),
		"date only":               entry(`, "from": "2026-12-28"`),
		"same id twice": `{"rulesets": [{"id": "a", "game": "g", "label": "A", "options": ["x"]},
			{"id": "a", "game": "g", "label": "B", "options": ["y"]}]}`,
		"hidden without game": `{"hiddenRulesets": [{"id": "vanilla-tournament"}]}`,
		"hidden bad id":       `{"hiddenRulesets": [{"game": "g", "id": "Vanilla"}]}`,
		"hidden twice":        `{"hiddenRulesets": [{"game": "g", "id": "a"}, {"game": "g", "id": "a"}]}`,
		"hidden and defined": `{"rulesets": [{"id": "a", "game": "g", "label": "A", "options": ["x"]}],
			"hiddenRulesets": [{"game": "g", "id": "a"}]}`,
		"33 rulesets": `{"rulesets": [` + rulesets(33) + `]}`,
	} {
		if _, _, err := Parse([]byte(data)); err == nil {
			t.Errorf("%s: Parse accepted %s", name, data)
		}
	}

	// Errors say which ruleset.
	_, _, err := Parse([]byte(entry(`, "untill": "2027-01-04T00:00:00Z"`)))
	if err == nil || !strings.Contains(err.Error(), `"maafia-monthly"`) || !strings.Contains(err.Error(), "untill") {
		t.Fatalf("error %v doesn't name the ruleset and key", err)
	}

	// The same id for two games, the same game's id once, and every limit
	// at its edge are fine.
	for name, data := range map[string]string{
		"two games": `{"rulesets": [{"id": "a", "game": "g", "label": "A", "options": ["x"]},
			{"id": "a", "game": "h", "label": "A", "options": ["x"]}], "hiddenRulesets": [{"game": "h", "id": "b"}]}`,
		"48 characters":     entry(`, "label": "` + strings.Repeat("マ", 48) + `"`),
		"16 options":        entry(`, "options": [` + optionList(14) + `], "withPlayers": [{"minPlayers": 3, "options": ["t3"]}, {"minPlayers": 4, "options": ["t4"]}]`),
		"list id":           entry(`, "stageLists": {"stage-list": "dream-land"}`),
		"longest code":      entry(`, "stageLists": {"stage-list": "STG-` + strings.Repeat("A", 252) + `"}`),
		"other prefix":      entry(`, "stageLists": {"stage-list": "SR-12AB"}`),
		"only until":        entry(`, "until": "2027-01-04T00:00:00Z"`),
		"offset time zone":  entry(`, "from": "2026-12-27T19:00:00-05:00"`),
		"32 rulesets":       `{"rulesets": [` + rulesets(32) + `]}`,
		"regional language": entry(`, "translations": {"ja_JP": {"description": "x"}, "pt-BR": {"label": "y"}}`),
	} {
		if _, _, err := Parse([]byte(data)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// optionList is n distinct option ids as JSON strings.
func optionList(n int) string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf(`"o%d"`, i)
	}
	return strings.Join(ids, ", ")
}

// rulesets is n distinct rulesets for one game.
func rulesets(n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf(`{"id": "r%d", "game": "g", "label": "R%d", "options": ["x"]}`, i, i)
	}
	return strings.Join(out, ", ")
}

func TestRulesetsAllTogetherHaveACap(t *testing.T) {
	big := make([]string, MaxRulesets)
	for i := range big {
		translations := make([]string, MaxRulesetTranslations)
		for j := range translations {
			translations[j] = fmt.Sprintf(`"l%d": {"description": "%s"}`, j, strings.Repeat("d", MaxRulesetDescription))
		}
		big[i] = fmt.Sprintf(`{"id": "r%d", "game": "g", "label": "R", "options": ["x"], "translations": {%s}}`,
			i, strings.Join(translations, ", "))
	}
	_, _, err := Parse([]byte(`{"rulesets": [` + strings.Join(big, ", ") + `]}`))
	if err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("Parse of %d full rulesets: %v", MaxRulesets, err)
	}
}

func TestRulesetsReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lobby.json")
	write(t, path, tournamentWeek)
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	st.OnChange(func(old, cur *Settings) { calls++ })

	// A broken edit keeps the last good rulesets.
	write(t, path, strings.Replace(tournamentWeek, `"until"`, `"untill"`, 1))
	st.Reload()
	if calls != 0 || len(st.Get().Rulesets) != 2 {
		t.Fatalf("a bad edit: %d calls, rulesets %+v", calls, st.Get().Rulesets)
	}

	// Editing one is a change, logged by name.
	edited := strings.Replace(tournamentWeek, `"December bracket rules"`, `"January bracket rules"`, 1)
	write(t, path, edited)
	st.Reload()
	if calls != 1 || st.Get().Rulesets[0].Description != "January bracket rules" {
		t.Fatalf("an edit: %d calls, rulesets %+v", calls, st.Get().Rulesets)
	}
	s1, _, _ := Parse([]byte(tournamentWeek))
	s2, _, _ := Parse([]byte(edited))
	changes := diff(s1, s2)
	const names = "[smash-remix-2.0.1/maafia-monthly smash-remix-2.0.1/remix-tournament]"
	if len(changes) != 2 || changes[0] != "rulesets" || changes[1] != names+" edited (was "+names+")" {
		t.Fatalf("reload diff = %v", changes)
	}

	// Taking them out brings back the packs' presets.
	write(t, path, `{}`)
	st.Reload()
	if calls != 2 || st.Get().Rulesets != nil || st.Get().HiddenRulesets != nil {
		t.Fatalf("taken out: %d calls, %+v", calls, st.Get())
	}
}
