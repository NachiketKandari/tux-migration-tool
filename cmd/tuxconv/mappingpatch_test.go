package main

import (
	"strings"
	"testing"
)

const syntheticMappingRaw = `service: syn
module: app/syn
endpoints:
  - condition: 1                       # lines 1-9 | reads: FML_A | writes: FML_B
    name: "AiEndpoint"                 # ai-suggested — edit freely
    route: "/ai-endpoint"              # ai-suggested — edit freely
  - condition: 2                       # lines 10-18 | reads: FML_A | writes: FML_C
    name: "DraftEndpoint"              # deterministic — edit freely
    route: "/draft-endpoint"           # deterministic — edit freely

dbMethods:                             # deterministic — edit freely; params stay
  q1: {name: KeepPin}   # ai-suggested — edit freely
  q2: {name: DraftPin}   # deterministic — edit freely
  q3: {name: MissingRowPin}
# trailing comment
`

func TestPatchMappingYAMLRespectsAISuggestedUnlessForce(t *testing.T) {
	lines := strings.Split(syntheticMappingRaw, "\n")
	blocks := endpointBlocks(lines)
	sugs := map[string]aiSuggestion{
		"condition:1": {Name: "ForcedEndpoint", Route: "/forced-endpoint", Methods: map[string]methodPinSuggestion{
			"q1": {Name: "ReplaceKeepPin"},
		}},
		"condition:2": {Name: "NamedEndpoint", Route: "/named-endpoint", Methods: map[string]methodPinSuggestion{
			"q2": {Name: "AiDraftPin"},
			"q3": {Name: "NamedRowPin", Row: "NamedRow"},
		}},
	}
	got := patchMappingYAML(syntheticMappingRaw, blocks, sugs)
	if !strings.Contains(got, `name: "AiEndpoint"`) || !strings.Contains(got, `route: "/ai-endpoint"`) {
		t.Fatalf("default patch overwrote ai-suggested endpoint:\n%s", got)
	}
	if !strings.Contains(got, `q1: {name: KeepPin}   # ai-suggested`) {
		t.Fatalf("default patch overwrote ai-suggested db pin:\n%s", got)
	}
	if !strings.Contains(got, `name: "NamedEndpoint"`) || !strings.Contains(got, `route: "/named-endpoint"`) {
		t.Fatalf("default patch did not name deterministic endpoint:\n%s", got)
	}
	if !strings.Contains(got, `q2: {name: AiDraftPin}   # ai-suggested`) {
		t.Fatalf("default patch did not update deterministic db pin:\n%s", got)
	}
	if !strings.Contains(got, `q3: {name: NamedRowPin, row: NamedRow}   # ai-suggested`) {
		t.Fatalf("default patch did not fill q3 pin/row:\n%s", got)
	}

	forced := patchMappingYAML(syntheticMappingRaw, blocks, sugs, true)
	if !strings.Contains(forced, `name: "ForcedEndpoint"`) || !strings.Contains(forced, `route: "/forced-endpoint"`) {
		t.Fatalf("force patch did not re-name ai-suggested endpoint:\n%s", forced)
	}
	if !strings.Contains(forced, `q1: {name: ReplaceKeepPin}   # ai-suggested`) {
		t.Fatalf("force patch did not re-name ai-suggested db pin:\n%s", forced)
	}
	// Untouched lines/comments survive.
	if !strings.Contains(forced, "# trailing comment") || !strings.Contains(forced, "module: app/syn") {
		t.Fatalf("force patch lost unrelated lines:\n%s", forced)
	}
}

func TestPatchDBMethodLinesPreservesExistingRowUnlessForce(t *testing.T) {
	raw := "service: syn\nendpoints:\n  - condition: 1\n    name: \"A\"\n    route: \"/a\"\n\ndbMethods:\n  q1: {name: Pin, row: ExistingRow}   # deterministic\n"
	lines := strings.Split(raw, "\n")
	sugs := map[string]aiSuggestion{
		"condition:1": {Methods: map[string]methodPinSuggestion{
			"q1": {Name: "AiPin", Row: "NewRow"},
		}},
	}
	got := patchDBMethodLines(lines, sugs)
	if !strings.Contains(got, "q1: {name: AiPin, row: ExistingRow}") {
		t.Fatalf("non-force patch replaced existing row pin:\n%s", got)
	}
	forced := patchDBMethodLines(strings.Split(raw, "\n"), sugs, true)
	if !strings.Contains(forced, "q1: {name: AiPin, row: NewRow}") {
		t.Fatalf("force patch did not replace row pin:\n%s", forced)
	}
}

func TestPatchDBMethodLinesAppendsMissingPins(t *testing.T) {
	raw := "service: syn\nendpoints:\n  - condition: 1\n    name: \"A\"\n    route: \"/a\"\n\ndbMethods:\n  q1: {name: Pin}   # deterministic\n# note\n"
	sugs := map[string]aiSuggestion{
		"condition:1": {Methods: map[string]methodPinSuggestion{
			"q2": {Name: "AddedPin", Row: "AddedRow"},
		}},
	}
	got := patchDBMethodLines(strings.Split(raw, "\n"), sugs)
	if !strings.Contains(got, `q2: {name: AddedPin, row: AddedRow}   # ai-suggested — edit freely`) {
		t.Fatalf("missing db method pin not appended:\n%s", got)
	}
	if _, err := loadPatchedMappingForTest(got); err != nil {
		t.Fatalf("patched yaml not loadable: %v\n%s", err, got)
	}

	noBlock := "service: syn\nendpoints:\n  - condition: 1\n    name: \"A\"\n    route: \"/a\"\n"
	got = patchDBMethodLines(strings.Split(noBlock, "\n"), sugs)
	if !strings.Contains(got, "dbMethods:\n") || !strings.Contains(got, "q2: {name: AddedPin, row: AddedRow}") {
		t.Fatalf("missing dbMethods block not appended:\n%s", got)
	}
}

func TestScanDBMethodLinesTracksMarkersPerLine(t *testing.T) {
	states := scanDBMethodLines(strings.Split(syntheticMappingRaw, "\n"))
	if len(states) != 3 {
		t.Fatalf("states = %d, want 3: %#v", len(states), states)
	}
	if !states["q1"].AISuggested || !states["q1"].HasName || states["q1"].Name != "KeepPin" {
		t.Fatalf("q1 state = %#v", states["q1"])
	}
	if states["q2"].AISuggested || states["q2"].Name != "DraftPin" {
		t.Fatalf("q2 state = %#v", states["q2"])
	}
	if states["q3"].AISuggested || states["q3"].HasRow {
		t.Fatalf("q3 state = %#v", states["q3"])
	}
}

func TestPatchMappingYAMLPreservesDeterministicFallbackProvenance(t *testing.T) {
	raw := "service: syn\nendpoints:\n  - condition: 1\n    name: \"DraftName\"   # deterministic — edit freely\n    route: \"/draft\"     # deterministic — edit freely\n\ndbMethods:\n  q1: {name: DraftPin}   # deterministic — edit freely\n"
	blocks := endpointBlocks(strings.Split(raw, "\n"))
	sugs := map[string]aiSuggestion{
		"condition:1": {
			Name: "FallbackName", Route: "/fallback", Deterministic: true,
			Methods: map[string]methodPinSuggestion{
				"q1": {Name: "FallbackPin", Deterministic: true},
			},
		},
	}
	got := patchMappingYAML(raw, blocks, sugs)
	if strings.Contains(got, "ai-suggested") {
		t.Fatalf("deterministic fallback must not be marked ai-suggested:\n%s", got)
	}
	if !strings.Contains(got, `name: "FallbackName" # deterministic — edit freely (AI naming fallback)`) {
		t.Fatalf("deterministic marker missing on endpoint name:\n%s", got)
	}
	if !strings.Contains(got, `q1: {name: FallbackPin}   # deterministic — edit freely (AI naming fallback)`) {
		t.Fatalf("deterministic marker missing on db pin:\n%s", got)
	}
	// A deterministic fallback endpoint is not aiNamed, so a later pass retries it.
	for _, b := range endpointBlocks(strings.Split(got, "\n")) {
		if b.aiNamed {
			t.Fatalf("fallback endpoint marked aiNamed: %+v", b)
		}
	}
	states := scanDBMethodLines(strings.Split(got, "\n"))
	if states["q1"].AISuggested || !states["q1"].Deterministic {
		t.Fatalf("fallback db pin state: %+v", states["q1"])
	}
}

func TestStripRowFieldHelpers(t *testing.T) {
	cases := map[string]string{
		"row: SharedRow":                     "",
		"row: SharedRow, name: X":            "name: X",
		"name: X, row: SharedRow":            "name: X",
		"name: X, row: SharedRow, params: y": "name: X, params: y",
	}
	for in, want := range cases {
		if got := stripRowField(in); got != want {
			t.Errorf("stripRowField(%q)=%q want %q", in, got, want)
		}
	}
}
