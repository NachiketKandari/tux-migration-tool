package main

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	"tux-migration-tool/internal/plan"
)

// Mapping-yaml patching for the ainames pass. The drafts are hand-rendered
// text whose comments carry the census evidence and the provenance markers,
// and the loader runs KnownFields(true) — so a naming pass must rewrite
// values line-by-line, never marshal the struct back (yaml.v3 would drop
// every comment). Everything here is line-oriented and value-scoped: only
// name:/route:/dbMethods pin values and their marker comments change.

// epBlock is one `  - <ref-kind>: <value>` endpoint block's patch coordinates.
type epBlock struct {
	refKind   string // scenarioRef | scenarioFilter | conditionRef | condition
	refValue  string // unquoted scalar before the census comment
	nameLine  int    // 0-based index, -1 when absent
	routeLine int
	aiNamed   bool // the name line already carries an ai-suggested marker
	aiRouted  bool // the route line already carries an ai-suggested marker
}

// refKey is the join key against plan.Endpoint (endpointRefKey).
func (b epBlock) refKey() string {
	return b.refKind + ":" + b.refValue
}

var (
	epBlockStartRe = regexp.MustCompile(`^ {2}- (scenarioRef|scenarioFilter|conditionRef|condition):[ \t]*("[^"]*"|[^ \t#]*)`)
	epNameLineRe   = regexp.MustCompile(`^([ \t]+)name:[ \t]*("[^"]*"|[^ \t#]*)[ \t]*(#.*)?$`)
	epRouteLineRe  = regexp.MustCompile(`^([ \t]+)route:[ \t]*("[^"]*"|[^ \t#]*)[ \t]*(#.*)?$`)
	dbMethodLineRe = regexp.MustCompile(`^([ \t]+)((?:[A-Za-z0-9_]+)(?::[A-Za-z0-9_]+)?):[ \t]*\{([^}]*)\}[ \t]*(?:#.*)?$`)
	pinNameRe      = regexp.MustCompile(`name:[ \t]*[A-Za-z0-9_]+`)
	pinRowRe       = regexp.MustCompile(`row:[ \t]*[A-Za-z0-9_]+`)
	topLevelKeyRe  = regexp.MustCompile(`^[A-Za-z_]`)
)

const aiSuggestedMarker = "# ai-suggested — edit freely"
const deterministicFallbackMarker = "# deterministic — edit freely (AI naming fallback)"

// endpointRefKey is the join key a mapping endpoint answers to.
func endpointRefKey(e plan.Endpoint) string {
	switch {
	case e.ScenarioRef != "":
		return "scenarioRef:" + e.ScenarioRef
	case e.ScenarioFilter != "":
		return "scenarioFilter:" + e.ScenarioFilter
	case e.ConditionRef != "":
		return "conditionRef:" + e.ConditionRef
	default:
		return "condition:" + strconv.Itoa(e.Condition)
	}
}

// endpointBlocks scans the yaml's endpoint list. A block runs from its
// `  - <ref>:` line to the next block start or the first top-level key
// (dbMethods:). Blocks outside those shapes (user additions, comments)
// are never touched.
func endpointBlocks(lines []string) []epBlock {
	var out []epBlock
	cur := -1
	for i, line := range lines {
		if m := epBlockStartRe.FindStringSubmatch(line); m != nil {
			out = append(out, epBlock{refKind: m[1], refValue: strings.Trim(m[2], `"`), nameLine: -1, routeLine: -1})
			cur = len(out) - 1
			continue
		}
		if cur < 0 {
			continue
		}
		if topLevelKeyRe.MatchString(line) {
			cur = -1
			continue
		}
		if epNameLineRe.MatchString(line) && out[cur].nameLine < 0 {
			out[cur].nameLine = i
			out[cur].aiNamed = strings.Contains(line, "ai-suggested")
			continue
		}
		if epRouteLineRe.MatchString(line) && out[cur].routeLine < 0 {
			out[cur].routeLine = i
			out[cur].aiRouted = strings.Contains(line, "ai-suggested")
		}
	}
	return out
}

// endpointForRef finds the mapping endpoint a block belongs to.
func endpointForRef(m *plan.Mapping, b epBlock) (plan.Endpoint, bool) {
	want := b.refKey()
	for _, e := range m.Endpoints {
		if endpointRefKey(e) == want {
			return e, true
		}
	}
	return plan.Endpoint{}, false
}

// dbMethodState is one dbMethods line's provenance parsed from the yaml.
type dbMethodState struct {
	ID            string
	Line          int
	AISuggested   bool
	Deterministic bool
	HasName       bool
	HasRow        bool
	Name          string
	Row           string
}

// scanDBMethodLines parses the dbMethods block's existing entries and
// per-line ai-suggested markers. Callers use it to skip existing AI pins
// unless --force and to report coverage.
func scanDBMethodLines(lines []string) map[string]dbMethodState {
	out := map[string]dbMethodState{}
	inDB := false
	for i, line := range lines {
		if topLevelKeyRe.MatchString(line) {
			inDB = strings.HasPrefix(line, "dbMethods:")
			continue
		}
		if !inDB {
			continue
		}
		m := dbMethodLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		content := m[3]
		st := dbMethodState{
			ID:            m[2],
			Line:          i,
			AISuggested:   strings.Contains(line, "ai-suggested"),
			Deterministic: strings.Contains(line, "deterministic"),
		}
		if loc := pinNameRe.FindString(content); loc != "" {
			st.HasName = true
			st.Name = strings.TrimSpace(strings.TrimPrefix(loc, "name:"))
		}
		if loc := pinRowRe.FindString(content); loc != "" {
			st.HasRow = true
			st.Row = strings.TrimSpace(strings.TrimPrefix(loc, "row:"))
		}
		out[st.ID] = st
	}
	return out
}

// patchMappingYAML rewrites the yaml text: every endpoint block with a
// suggestion gets its name/route values and marker replaced; dbMethods
// pins named by the suggestions' Methods update in place. Existing
// ai-suggested endpoint name/route lines and dbMethod lines are skipped
// unless force is true. All other lines pass through byte-for-byte.
func patchMappingYAML(raw string, blocks []epBlock, suggestions map[string]aiSuggestion, force ...bool) string {
	f := forceFlag(force)
	lines := strings.Split(raw, "\n")
	for _, b := range blocks {
		sug, ok := suggestions[b.refKey()]
		if !ok {
			continue
		}
		marker := markerForSuggestion(sug.Deterministic)
		if b.nameLine >= 0 && sug.Name != "" {
			if f || !strings.Contains(lines[b.nameLine], "ai-suggested") {
				lines[b.nameLine] = nameIndent(lines[b.nameLine]) + "name: " + strconv.Quote(sug.Name) + " " + marker
			}
		}
		if b.routeLine >= 0 && sug.Route != "" {
			if f || !strings.Contains(lines[b.routeLine], "ai-suggested") {
				lines[b.routeLine] = nameIndent(lines[b.routeLine]) + "route: " + strconv.Quote(sug.Route) + " " + marker
			}
		}
	}
	return patchDBMethodLines(lines, suggestions, f)
}

func forceFlag(force []bool) bool {
	return len(force) > 0 && force[0]
}

func markerForSuggestion(deterministic bool) string {
	if deterministic {
		return deterministicFallbackMarker
	}
	return aiSuggestedMarker
}

// patchDBMethodLines applies the suggestions' method pins to the
// dbMethods block: `{name: X, row: Y}` values update in place, the marker
// flips to ai-suggested, and untouched entries (queries of pruned
// endpoints, fn-library pins) pass through untouched. An entry already
// carrying an ai-suggested marker is skipped unless force is true. Missing
// entries for proposed pins are appended to the dbMethods block. Existing
// row pins are preserved unless force is true.
func patchDBMethodLines(lines []string, suggestions map[string]aiSuggestion, force ...bool) string {
	f := forceFlag(force)
	pins := collectMethodPins(suggestions)
	if len(pins) == 0 {
		return strings.Join(lines, "\n")
	}
	inDB := false
	dbHeader := -1
	lastEntry := -1
	indent := "  "
	seen := map[string]bool{}
	// Work on a copy so callers can reuse their line slice.
	work := append([]string(nil), lines...)
	for i, line := range work {
		if topLevelKeyRe.MatchString(line) {
			inDB = strings.HasPrefix(line, "dbMethods:")
			if inDB && dbHeader < 0 {
				dbHeader = i
			}
			continue
		}
		if !inDB {
			continue
		}
		m := dbMethodLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		id := m[2]
		seen[id] = true
		lastEntry = i
		if indent == "  " && m[1] != "" {
			indent = m[1]
		}
		pin, ok := pins[id]
		if !ok {
			continue
		}
		// Never overwrite an existing ai-suggested db pin unless force.
		if !f && strings.Contains(line, "ai-suggested") {
			continue
		}
		content := m[3]
		hadRow := pinRowRe.MatchString(content)
		touched := false
		if pin.Name != "" {
			content, _ = replacePinField(content, pinNameRe, "name", pin.Name, false)
			touched = true
		}
		if pin.Row != "" {
			if hadRow && !f {
				// Keep existing user/deterministic row pins intact.
			} else if hadRow {
				content, _ = replacePinField(content, pinRowRe, "row", pin.Row, false)
				touched = true
			} else {
				content = strings.TrimSpace(content + ", row: " + pin.Row)
				touched = true
			}
		}
		if !touched {
			continue
		}
		work[i] = m[1] + m[2] + ": {" + content + "}   " + markerForSuggestion(pin.Deterministic)
	}

	// Append entries the mapping did not previously carry for proposed pins.
	var missing []string
	for id, pin := range pins {
		if seen[id] || pin.Name == "" {
			continue
		}
		missing = append(missing, id)
	}
	sort.Strings(missing)
	if len(missing) == 0 {
		return strings.Join(work, "\n")
	}
	entry := func(id string, pin methodPinSuggestion) string {
		content := "name: " + pin.Name
		if pin.Row != "" {
			content += ", row: " + pin.Row
		}
		return indent + id + ": {" + content + "}   " + markerForSuggestion(pin.Deterministic)
	}
	if dbHeader < 0 {
		out := strings.Join(work, "\n")
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		out += "dbMethods:\n"
		for _, id := range missing {
			out += entry(id, pins[id]) + "\n"
		}
		return out
	}
	pos := dbHeader + 1
	if lastEntry >= 0 {
		pos = lastEntry + 1
	}
	add := make([]string, 0, len(missing))
	for _, id := range missing {
		add = append(add, entry(id, pins[id]))
	}
	out := make([]string, 0, len(work)+len(add))
	out = append(out, work[:pos]...)
	out = append(out, add...)
	out = append(out, work[pos:]...)
	return strings.Join(out, "\n")
}

var (
	pinRowCommaRe   = regexp.MustCompile(`[ \t]*,[ \t]*row:[ \t]*[A-Za-z0-9_]+`)
	pinRowLeadingRe = regexp.MustCompile(`^[ \t]*row:[ \t]*[A-Za-z0-9_]+[ \t]*,[ \t]*`)
	pinRowOnlyRe    = regexp.MustCompile(`^[ \t]*row:[ \t]*[A-Za-z0-9_]+[ \t]*$`)
)

// stripRowField removes a row pin from a dbMethods brace body while keeping
// any other pinned fields intact.
func stripRowField(content string) string {
	t := strings.TrimSpace(content)
	if pinRowOnlyRe.MatchString(t) {
		return ""
	}
	if loc := pinRowLeadingRe.FindStringIndex(t); loc != nil {
		t = t[loc[1]:]
	}
	if loc := pinRowCommaRe.FindStringIndex(t); loc != nil {
		t = t[:loc[0]] + t[loc[1]:]
	}
	return strings.TrimSpace(t)
}

// stripRowPinsFromLines rewrites dbMethods lines for dropIDs, removing only
// the row field and leaving names/comments/markers byte-for-byte.
func stripRowPinsFromLines(lines []string, dropIDs map[string]bool) []string {
	out := append([]string(nil), lines...)
	inDB := false
	for i, line := range out {
		if topLevelKeyRe.MatchString(line) {
			inDB = strings.HasPrefix(line, "dbMethods:")
			continue
		}
		if !inDB {
			continue
		}
		idx := dbMethodLineRe.FindStringSubmatchIndex(line)
		if idx == nil {
			continue
		}
		id := line[idx[4]:idx[5]]
		if !dropIDs[id] {
			continue
		}
		content := line[idx[6]:idx[7]]
		newContent := stripRowField(content)
		if newContent == content {
			continue
		}
		out[i] = line[:idx[6]] + newContent + line[idx[7]:]
	}
	return out
}

// replacePinField rewrites one `field: value` inside a dbMethods brace
// body (appending the field when absent), reporting whether a rewrite
// happened.
func replacePinField(content string, re *regexp.Regexp, field, value string, changed bool) (string, bool) {
	replacement := field + ": " + value
	if re.MatchString(content) {
		if re.FindString(content) == replacement {
			return content, changed
		}
		return re.ReplaceAllString(content, replacement), true
	}
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return replacement, true
	}
	return trimmed + ", " + replacement, true
}

// nameIndent preserves the block's indentation from the original line.
func nameIndent(line string) string {
	for i, r := range line {
		if r != ' ' && r != '\t' {
			return line[:i]
		}
	}
	return ""
}
