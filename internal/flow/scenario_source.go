package flow

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/ir"
)

// SharedCursorPlumbingMarker is the stable prefix of the neutral marker line
// ScenarioSource emits where shared cursor plumbing cannot be assigned to one
// variant. It deliberately contains no SQL text.
const SharedCursorPlumbingMarker = "/* tux: shared cursor plumbing"

type sourceSQLNode struct {
	start, end int
	ids        []string
	cursor     string
	isCursor   bool
}

type sourceSharedSpan struct {
	start, end int
	ids        []string
	cursor     string
	isCursor   bool
}

func renderScenarioSource(sc *Scenario, tree *Tree, src []byte) (string, map[string][2]int) {
	if sc == nil || tree == nil {
		return "", map[string][2]int{}
	}
	kept := keptLineSet(sc, tree)
	plumbing := map[int]txSite{}
	for _, s := range txSites(sc, tree) {
		plumbing[s.line] = s
	}
	var out []int
	seen := map[int]bool{}
	braces := entryBraceLines(tree, src)
	add := func(from, to int) {
		for l := from; l <= to; l++ {
			if seen[l] || braces[l] {
				continue
			}
			seen[l] = true
			out = append(out, l)
		}
	}
	for i := 0; i+1 < len(sc.Preamble); i += 2 {
		add(sc.Preamble[i], sc.Preamble[i+1])
	}
	for _, l := range bodyLines(sc) {
		add(l, l)
	}
	sort.Ints(out)

	lines := bytes.Split(src, []byte("\n"))
	baseLines := make([]int, 0, len(out))
	for _, l := range out {
		if l < 1 || l > len(lines) {
			continue
		}
		if s, ok := plumbing[l]; ok && s.role == "abort" && lineIsTxPlumbingCall(string(lines[l-1]), s.name) {
			continue
		}
		baseLines = append(baseLines, l)
	}

	// Classify every kept SQL node: a node owned by exactly one query is a
	// candidate replacement region; a node owned by none (shared cursor
	// FETCH/CLOSE) or by several queries is shared plumbing and becomes a
	// neutral marker.
	var ownerSpans = map[string][]sourceSQLNode{}
	var shared []sourceSharedSpan
	var visit func(n *Node)
	visit = func(n *Node) {
		if n == nil || !kept[n.Line] {
			return
		}
		if n.Kind == KindSQL {
			ids := uniqueIDs(n.QueryIDs)
			cur, isCur := sqlNodeCursorInfo(tree, n)
			switch {
			case len(ids) == 1:
				ownerSpans[ids[0]] = append(ownerSpans[ids[0]], sourceSQLNode{
					start: n.Line, end: n.EndLine, ids: ids, cursor: cur, isCursor: isCur,
				})
			case len(ids) > 1:
				shared = append(shared, sourceSharedSpan{
					start: n.Line, end: n.EndLine, ids: ids, cursor: cur, isCursor: isCur,
				})
			case isCur || isQuerySQLNode(n):
				shared = append(shared, sourceSharedSpan{
					start: n.Line, end: n.EndLine, ids: ids, cursor: cur, isCursor: isCur,
				})
			default:
				// Non-query SQL plumbing (INCLUDE/DECLARE SECTION/CONNECT/...)
				// stays verbatim as before; it carries no replaceable query.
			}
		}
		for _, child := range n.Children {
			visit(child)
		}
	}
	for _, n := range tree.Root {
		visit(n)
	}

	qRanges := map[string][2]int{}
	qIDS := make([]string, 0, len(ownerSpans))
	for id := range ownerSpans {
		qIDS = append(qIDS, id)
	}
	qIDS = orderQueryIDs(tree, qIDS)
	for _, id := range qIDS {
		spans := ownerSpans[id]
		sort.Slice(spans, func(i, j int) bool {
			if spans[i].start != spans[j].start {
				return spans[i].start < spans[j].start
			}
			return spans[i].end < spans[j].end
		})
		var merged [][2]int
		for _, sp := range spans {
			if len(merged) == 0 {
				merged = append(merged, [2]int{sp.start, sp.end})
				continue
			}
			last := &merged[len(merged)-1]
			if sp.start <= last[1]+1 && !mergeConflict(tree, id, [2]int{last[0], sp.end}, ownerSpans, shared) {
				if sp.end > last[1] {
					last[1] = sp.end
				}
				continue
			}
			merged = append(merged, [2]int{sp.start, sp.end})
		}
		if len(merged) == 0 {
			continue
		}
		qRanges[id] = merged[0]
		for _, extra := range merged[1:] {
			cur, isCur := queryCursorInfo(tree, id)
			shared = append(shared, sourceSharedSpan{
				start: extra[0], end: extra[1], ids: []string{id}, cursor: cur, isCursor: isCur,
			})
		}
	}

	// Identical ranges owned by distinct queries: deduplicate into one shared
	// marker rather than assigning the same span twice.
	byRange := map[[2]int][]string{}
	for _, id := range orderQueryIDs(tree, mapKeysRange(qRanges)) {
		r := qRanges[id]
		byRange[r] = append(byRange[r], id)
	}
	for _, r := range sortedRangeKeys(byRange) {
		ids := orderQueryIDs(tree, byRange[r])
		if len(ids) <= 1 {
			continue
		}
		cur, isCur := queryCursorInfo(tree, ids[0])
		shared = append(shared, sourceSharedSpan{
			start: r[0], end: r[1], ids: ids, cursor: cur, isCursor: isCur,
		})
		for _, id := range ids {
			delete(qRanges, id)
		}
	}

	// Resolve remaining overlaps (nested/partial) between query regions and
	// shared markers, and between query regions, deterministically.
	for guard := 0; guard < 10000; guard++ {
		shared = normalizeShared(tree, shared)
		changed := false

		// q vs shared: subtract shared marker spans from the query range;
		// a query split into multiple pieces keeps its first piece and turns
		// the remainder into a marker so no raw SQL or overlap remains.
		for _, id := range orderQueryIDs(tree, mapKeysRange(qRanges)) {
			r, ok := qRanges[id]
			if !ok {
				continue
			}
			for si := range shared {
				sh := shared[si]
				if !spansOverlap(r[0], r[1], sh.start, sh.end) {
					continue
				}
				pieces := subtractSpan(r, [2]int{sh.start, sh.end})
				delete(qRanges, id)
				cur, isCur := queryCursorInfo(tree, id)
				if len(pieces) > 0 {
					qRanges[id] = pieces[0]
					for _, p := range pieces[1:] {
						shared = append(shared, sourceSharedSpan{
							start: p[0], end: p[1], ids: []string{id}, cursor: cur, isCursor: isCur,
						})
					}
				} else {
					shared[si].ids = uniqueIDs(append(shared[si].ids, id))
				}
				changed = true
				break
			}
			if changed {
				break
			}
		}
		if changed {
			continue
		}

		// q vs q: turn the intersection into a shared marker, keep one
		// contiguous remainder per query when available.
		ids := orderQueryIDs(tree, mapKeysRange(qRanges))
		sort.SliceStable(ids, func(i, j int) bool {
			a, b := qRanges[ids[i]], qRanges[ids[j]]
			if a[0] != b[0] {
				return a[0] < b[0]
			}
			if a[1] != b[1] {
				return a[1] < b[1]
			}
			return ids[i] < ids[j]
		})
		for i := 0; i < len(ids) && !changed; i++ {
			for j := i + 1; j < len(ids); j++ {
				a, b := qRanges[ids[i]], qRanges[ids[j]]
				if !spansOverlap(a[0], a[1], b[0], b[1]) {
					continue
				}
				inter := [2]int{maxInt(a[0], b[0]), minInt(a[1], b[1])}
				cur, isCur := queryCursorInfo(tree, ids[i])
				shared = append(shared, sourceSharedSpan{
					start: inter[0], end: inter[1], ids: []string{ids[i], ids[j]}, cursor: cur, isCursor: isCur,
				})
				delete(qRanges, ids[i])
				delete(qRanges, ids[j])
				for _, id := range []string{ids[i], ids[j]} {
					var orig [2]int
					if id == ids[i] {
						orig = a
					} else {
						orig = b
					}
					pieces := subtractSpan(orig, inter)
					c, ic := queryCursorInfo(tree, id)
					if len(pieces) > 0 {
						qRanges[id] = pieces[0]
						for _, p := range pieces[1:] {
							shared = append(shared, sourceSharedSpan{
								start: p[0], end: p[1], ids: []string{id}, cursor: c, isCursor: ic,
							})
						}
					}
				}
				changed = true
				break
			}
		}
		if !changed {
			break
		}
	}
	shared = normalizeShared(tree, shared)

	// Render the final text, eliding every shared marker span's raw lines and
	// inserting one deterministic marker line at its position.
	var display []string
	origIdx := map[int]int{}
	mi := 0
	for _, l := range baseLines {
		for mi < len(shared) && shared[mi].start <= l {
			display = append(display, sharedMarkerLine(tree, shared[mi], lines))
			mi++
		}
		if lineInShared(l, shared) {
			continue
		}
		origIdx[l] = len(display) + 1
		display = append(display, strings.TrimRight(string(lines[l-1]), "\r"))
	}
	for ; mi < len(shared); mi++ {
		display = append(display, sharedMarkerLine(tree, shared[mi], lines))
	}

	slices := make(map[string][2]int, len(qRanges))
	for _, id := range orderQueryIDs(tree, mapKeysRange(qRanges)) {
		r := qRanges[id]
		s, e := 0, 0
		for l := r[0]; l <= r[1]; l++ {
			if idx, ok := origIdx[l]; ok {
				if s == 0 {
					s = idx
				}
				e = idx
			}
		}
		if s == 0 || e < s {
			continue
		}
		slices[id] = [2]int{s, e}
	}
	return strings.Join(display, "\n"), slices
}

func isQuerySQLNode(n *Node) bool {
	switch n.Sub {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "MERGE", "TRUNCATE", "DECLARE_CURSOR", "OPEN_CURSOR_FOR":
		return true
	}
	fields := strings.Fields(strings.ToUpper(n.Text))
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "MERGE", "TRUNCATE":
		return true
	}
	return false
}

func mergeConflict(tree *Tree, id string, union [2]int, owner map[string][]sourceSQLNode, shared []sourceSharedSpan) bool {
	for _, sh := range shared {
		if spansOverlap(union[0], union[1], sh.start, sh.end) {
			return true
		}
	}
	for other, spans := range owner {
		if other == id {
			continue
		}
		for _, sp := range spans {
			if spansOverlap(union[0], union[1], sp.start, sp.end) {
				return true
			}
		}
	}
	return false
}

func normalizeShared(tree *Tree, in []sourceSharedSpan) []sourceSharedSpan {
	if len(in) == 0 {
		return nil
	}
	sort.SliceStable(in, func(i, j int) bool {
		if in[i].start != in[j].start {
			return in[i].start < in[j].start
		}
		if in[i].end != in[j].end {
			return in[i].end < in[j].end
		}
		return in[i].cursor < in[j].cursor
	})
	out := make([]sourceSharedSpan, 0, len(in))
	for _, sp := range in {
		if len(out) == 0 {
			out = append(out, sp)
			continue
		}
		last := &out[len(out)-1]
		if sp.start <= last.end {
			if sp.end > last.end {
				last.end = sp.end
			}
			last.ids = uniqueIDs(append(last.ids, sp.ids...))
			if last.cursor == "" {
				last.cursor = sp.cursor
			}
			last.isCursor = last.isCursor || sp.isCursor
			continue
		}
		out = append(out, sp)
	}
	return out
}

func sharedMarkerLine(tree *Tree, sp sourceSharedSpan, lines [][]byte) string {
	indent := ""
	if sp.start >= 1 && sp.start <= len(lines) {
		indent = common.Leading(string(lines[sp.start-1]))
	}
	group, ids, cursorMarker := markerDescriptor(tree, sp.ids, sp.cursor, sp.isCursor)
	var body string
	if cursorMarker {
		if group == "" {
			group = "unresolved"
		}
		idText := "none"
		if len(ids) > 0 {
			idText = strings.Join(ids, ",")
		}
		body = fmt.Sprintf("%s cursor_group=%s queries=%s; selector TODO: replace with per-variant store calls */",
			SharedCursorPlumbingMarker, group, idText)
	} else {
		idText := "none"
		if len(ids) > 0 {
			idText = strings.Join(ids, ",")
		}
		body = fmt.Sprintf("/* tux: shared query region queries=%s; selector TODO */", idText)
	}
	return indent + body
}

func markerDescriptor(tree *Tree, ids []string, cursor string, isCursor bool) (group string, ordered []string, cursorMarker bool) {
	f := (*ir.File)(nil)
	if tree != nil {
		f = tree.irFile
	}
	ids = uniqueIDs(ids)
	if cursor == "" && f != nil {
		for _, id := range ids {
			if q := queryByID(f, id); q != nil && q.CursorFlattened && q.CursorName != "" {
				cursor = q.CursorName
				break
			}
		}
	}
	if f != nil && cursor != "" {
		var groupQs []*ir.Query
		for _, q := range f.Queries {
			if q != nil && q.CursorFlattened && q.CursorName != "" && ir.SameCursor(q.CursorName, cursor) {
				groupQs = append(groupQs, q)
			}
		}
		if len(groupQs) > 0 {
			sortCursorVariants(groupQs)
			group = groupQs[0].CursorGroup
			if group == "" {
				group = groupQs[0].CursorName
			}
			for _, q := range groupQs {
				ordered = append(ordered, q.ID)
			}
			// Include any explicit ids outside the cursor family deterministically.
			ordered = uniqueIDs(append(ordered, orderQueryIDs(tree, ids)...))
			return group, ordered, true
		}
	}
	if f != nil {
		ordered = orderQueryIDs(tree, ids)
		for _, id := range ordered {
			if q := queryByID(f, id); q != nil && q.CursorGroup != "" {
				return q.CursorGroup, ordered, true
			}
		}
	} else {
		ordered = append(ordered, ids...)
		sort.Strings(ordered)
	}
	if isCursor || cursor != "" {
		return group, ordered, true
	}
	return "", ordered, false
}

func sqlNodeCursorInfo(tree *Tree, n *Node) (string, bool) {
	isCursorSub := func(sub string) bool {
		switch sub {
		case "DECLARE_CURSOR", "OPEN_CURSOR_FOR", "OPEN", "FETCH", "CLOSE":
			return true
		}
		return false
	}
	if tree != nil && tree.facts != nil {
		for i := range tree.facts.AllSQL {
			s := &tree.facts.AllSQL[i]
			if s.Func != tree.Function || s.StartLine != n.Line {
				continue
			}
			if isCursorSub(s.Kind.String()) {
				return s.CursorName, true
			}
		}
	}
	if isCursorSub(n.Sub) {
		return cursorFromSQLText(n.Text), true
	}
	return "", false
}

// cursorFromSQLText harvests the cursor name from a normalized cursor
// choreography statement when scanner facts are unavailable.
func cursorFromSQLText(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	up := strings.ToUpper(fields[0])
	switch up {
	case "DECLARE":
		if len(fields) >= 2 {
			return fields[1]
		}
	case "FETCH", "CLOSE":
		if len(fields) >= 2 {
			return fields[1]
		}
	case "OPEN":
		if len(fields) >= 2 {
			if fields[1] == ":" && len(fields) >= 3 {
				return fields[2]
			}
			return fields[1]
		}
	case "EXECUTE":
		for i := 0; i < len(fields)-1; i++ {
			if strings.ToUpper(fields[i]) == "OPEN" {
				return fields[i+1]
			}
		}
	}
	return ""
}

func queryCursorInfo(tree *Tree, id string) (string, bool) {
	if tree == nil || tree.irFile == nil {
		return "", false
	}
	q := queryByID(tree.irFile, id)
	if q == nil || !q.CursorFlattened || q.CursorName == "" {
		return "", false
	}
	return q.CursorName, true
}

func queryByID(f *ir.File, id string) *ir.Query {
	if f == nil {
		return nil
	}
	for _, q := range f.Queries {
		if q != nil && q.ID == id {
			return q
		}
	}
	return nil
}

func orderQueryIDs(tree *Tree, ids []string) []string {
	ids = uniqueIDs(ids)
	if tree != nil && tree.irFile != nil {
		rank := make(map[string]int, len(tree.irFile.Queries))
		for i, q := range tree.irFile.Queries {
			if q != nil {
				rank[q.ID] = i
			}
		}
		sort.SliceStable(ids, func(i, j int) bool {
			ri, oki := rank[ids[i]]
			rj, okj := rank[ids[j]]
			switch {
			case oki && okj:
				if ri != rj {
					return ri < rj
				}
			case oki != okj:
				return oki
			}
			return ids[i] < ids[j]
		})
		return ids
	}
	sort.Strings(ids)
	return ids
}

func sortCursorVariants(qs []*ir.Query) {
	sort.SliceStable(qs, func(i, j int) bool {
		if qs[i].CursorVariant != qs[j].CursorVariant {
			if qs[i].CursorVariant == 0 {
				return false
			}
			if qs[j].CursorVariant == 0 {
				return true
			}
			return qs[i].CursorVariant < qs[j].CursorVariant
		}
		if qs[i].StartLine != qs[j].StartLine {
			return qs[i].StartLine < qs[j].StartLine
		}
		return qs[i].ID < qs[j].ID
	})
}

func uniqueIDs(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func spansOverlap(aStart, aEnd, bStart, bEnd int) bool {
	return aStart <= bEnd && bStart <= aEnd
}

func subtractSpan(r, cut [2]int) [][2]int {
	if !spansOverlap(r[0], r[1], cut[0], cut[1]) {
		return [][2]int{r}
	}
	var out [][2]int
	if cut[0] > r[0] {
		out = append(out, [2]int{r[0], cut[0] - 1})
	}
	if cut[1] < r[1] {
		out = append(out, [2]int{cut[1] + 1, r[1]})
	}
	return out
}

func lineInShared(line int, shared []sourceSharedSpan) bool {
	for _, sp := range shared {
		if sp.start > line {
			break
		}
		if line >= sp.start && line <= sp.end {
			return true
		}
	}
	return false
}

func mapKeysRange(m map[string][2]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func sortedRangeKeys(m map[[2]int][]string) [][2]int {
	out := make([][2]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
