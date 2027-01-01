package flow

import (
	"sort"
	"strings"

	"tux-migration-tool/internal/ir"
	scanner "tux-migration-tool/internal/tsscan"
)

// CursorVariant is the selector-contract metadata for one flattened cursor
// unit in a scenario: the variant's cursor family and 1-based order, the
// guard of the branch arm that owns its open, its open/close lines, the
// fetch loop it feeds (0/0 when none), and every SQL site associated with it.
// SharedFetchLoop marks a fetch loop that serves more than one variant (the
// common post-branch FETCH loop) so prompts and gates can treat it as shared
// plumbing rather than per-variant logic.
type CursorVariant struct {
	CursorGroup     string `json:"cursor_group"`
	QueryID         string `json:"query_id"`
	Variant         int    `json:"variant"`
	OpenLine        int    `json:"open_line,omitempty"`
	CloseLine       int    `json:"close_line,omitempty"`
	Guard           string `json:"guard,omitempty"`
	FetchLoopStart  int    `json:"fetch_loop_start,omitempty"`
	FetchLoopEnd    int    `json:"fetch_loop_end,omitempty"`
	Sites           []int  `json:"sites,omitempty"`
	SharedFetchLoop bool   `json:"shared_fetch_loop,omitempty"`
}

// CursorVariants returns deterministic selector metadata for every flattened
// cursor variant sharing a cursor family that appears in the scenario. When
// sc is nil (or carries no queries) every cursor family in f is returned.
// Results are ordered by the IR's first appearance of each cursor group, then
// by variant index/source line/query ID.
func CursorVariants(sc *Scenario, tree *Tree, f *ir.File) []CursorVariant {
	if f == nil && tree != nil {
		f = tree.irFile
	}
	if f == nil {
		return nil
	}
	activeKeys := map[string]bool{}
	filter := false
	if sc != nil && len(sc.Queries) > 0 {
		filter = true
		for _, sq := range sc.Queries {
			q := queryByID(f, sq.ID)
			if q != nil && q.CursorFlattened && q.CursorName != "" {
				activeKeys[cursorFamilyKey(q.CursorName)] = true
			}
		}
		if len(activeKeys) == 0 {
			return nil
		}
	}

	type group struct {
		key string
		qs  []*ir.Query
	}
	var groups []*group
	byKey := map[string]*group{}
	for _, q := range f.Queries {
		if q == nil || !q.CursorFlattened || q.CursorName == "" {
			continue
		}
		k := cursorFamilyKey(q.CursorName)
		if filter && !activeKeys[k] {
			continue
		}
		g := byKey[k]
		if g == nil {
			g = &group{key: k}
			byKey[k] = g
			groups = append(groups, g)
		}
		g.qs = append(g.qs, q)
	}

	var out []CursorVariant
	for _, g := range groups {
		qs := append([]*ir.Query(nil), g.qs...)
		sortCursorVariants(qs)
		loops := fetchLoopsForCursor(tree, g.qs[0].CursorName)
		chosenStart := make([]int, len(qs))
		chosenEnd := make([]int, len(qs))
		singleGroup := len(qs) == 1
		for i, q := range qs {
			v := CursorVariant{
				CursorGroup: q.CursorGroup,
				QueryID:     q.ID,
				Variant:     q.CursorVariant,
				Guard:       branchGuardForLine(tree, q.StartLine),
			}
			if v.CursorGroup == "" {
				v.CursorGroup = q.CursorName
			}
			if v.Variant == 0 {
				v.Variant = i + 1
			}
			open, closeLine := cursorOpenCloseLines(tree, q)
			v.OpenLine = open
			v.CloseLine = closeLine
			loopIdx := chooseFetchLoop(loops, q, open)
			if loopIdx >= 0 && loopIdx < len(loops) {
				v.FetchLoopStart = loops[loopIdx].Line
				v.FetchLoopEnd = loops[loopIdx].EndLine
				chosenStart[i] = v.FetchLoopStart
				chosenEnd[i] = v.FetchLoopEnd
			}
			v.Sites = cursorVariantSites(q, open, closeLine)
			out = append(out, v)
		}
		if !singleGroup {
			// A fetch loop selected by more than one variant is shared
			// plumbing; when one loop serves the whole group every variant
			// carries the same loop bounds and the shared flag.
			counts := map[[2]int]int{}
			for i := range qs {
				if chosenStart[i] == 0 && chosenEnd[i] == 0 {
					continue
				}
				counts[[2]int{chosenStart[i], chosenEnd[i]}]++
			}
			base := len(out) - len(qs)
			for i := range qs {
				key := [2]int{chosenStart[i], chosenEnd[i]}
				if counts[key] > 1 {
					out[base+i].SharedFetchLoop = true
				}
			}
		}
	}
	return out
}

// CursorVariants is the Scenario method form of the package function.
func (sc *Scenario) CursorVariants(tree *Tree, f *ir.File) []CursorVariant {
	return CursorVariants(sc, tree, f)
}

func cursorFamilyKey(name string) string {
	return strings.ToUpper(strings.TrimPrefix(name, ":"))
}

// branchGuardForLine returns the condition text of the innermost flow branch
// enclosing line. An else arm reports "else" (its recorded condition is empty).
func branchGuardForLine(tree *Tree, line int) string {
	if tree == nil {
		return ""
	}
	best := ""
	bestSpan := -1
	var walk func(ns []*Node)
	walk = func(ns []*Node) {
		for _, n := range ns {
			if n == nil {
				continue
			}
			if n.Kind == KindBranch && line >= n.Line && line <= nodeEndLine(n) {
				span := nodeEndLine(n) - n.Line
				if bestSpan < 0 || span <= bestSpan {
					bestSpan = span
					best = branchGuardText(n)
				}
				walk(n.Children)
				continue
			}
			walk(n.Children)
		}
	}
	walk(tree.Root)
	return best
}

func nodeEndLine(n *Node) int {
	if n.EndLine >= n.Line {
		return n.EndLine
	}
	return n.Line
}

func branchGuardText(n *Node) string {
	if n == nil {
		return ""
	}
	if strings.TrimSpace(n.Cond) != "" {
		return n.Cond
	}
	switch n.Sub {
	case "else":
		return "else"
	case "elseif":
		return "else if"
	}
	return ""
}

// cursorOpenCloseLines resolves the OPEN/CLOSE line pair for a flattened
// cursor unit from scanner facts, falling back to the unit's own span.
func cursorOpenCloseLines(tree *Tree, q *ir.Query) (int, int) {
	if q == nil {
		return 0, 0
	}
	open := q.StartLine
	closeLine := q.EndLine
	if tree == nil || tree.facts == nil {
		return open, closeLine
	}
	windowEnd := q.CursorWindowEnd
	minOpen := 0
	minClose := 0
	for i := range tree.facts.AllSQL {
		s := &tree.facts.AllSQL[i]
		if s.CursorName == "" || !ir.SameCursor(s.CursorName, q.CursorName) {
			continue
		}
		if s.Func != "" && tree.Function != "" && s.Func != tree.Function {
			continue
		}
		switch s.Kind {
		case scanner.SQLOpen, scanner.SQLOpenCursorFor:
			if s.StartLine < q.StartLine {
				continue
			}
			if windowEnd > 0 && s.StartLine >= windowEnd && s.StartLine != q.StartLine {
				continue
			}
			if minOpen == 0 || s.StartLine < minOpen {
				minOpen = s.StartLine
			}
		case scanner.SQLClose:
			if s.StartLine >= q.StartLine && (minClose == 0 || s.StartLine < minClose) {
				minClose = s.StartLine
			}
		}
	}
	if minOpen == 0 {
		// A declare-in-branch variant may share an OPEN after the branches;
		// fall back to the cursor's first OPEN at/after this unit when its own
		// window holds none.
		for i := range tree.facts.AllSQL {
			s := &tree.facts.AllSQL[i]
			if s.CursorName == "" || !ir.SameCursor(s.CursorName, q.CursorName) {
				continue
			}
			if s.Func != "" && tree.Function != "" && s.Func != tree.Function {
				continue
			}
			if s.Kind != scanner.SQLOpen && s.Kind != scanner.SQLOpenCursorFor {
				continue
			}
			if s.StartLine < q.StartLine {
				continue
			}
			if minOpen == 0 || s.StartLine < minOpen {
				minOpen = s.StartLine
			}
		}
	}
	if minOpen > 0 {
		open = minOpen
	}
	if minClose > 0 && minClose >= open {
		closeLine = minClose
	} else if closeLine < open {
		closeLine = open
	}
	return open, closeLine
}

func cursorVariantSites(q *ir.Query, open, closeLine int) []int {
	set := map[int]bool{}
	for _, l := range q.Sites {
		if l > 0 {
			set[l] = true
		}
	}
	for _, fs := range q.FetchSites {
		if fs.Line > 0 {
			set[fs.Line] = true
		}
	}
	if open > 0 {
		set[open] = true
	}
	if closeLine > 0 {
		set[closeLine] = true
	}
	out := make([]int, 0, len(set))
	for l := range set {
		out = append(out, l)
	}
	sort.Ints(out)
	return out
}

// fetchLoopsForCursor lists every flow loop that contains a FETCH SQL node of
// the named cursor, in source order.
func fetchLoopsForCursor(tree *Tree, cursor string) []*Node {
	if tree == nil {
		return nil
	}
	var out []*Node
	var walk func(ns []*Node)
	walk = func(ns []*Node) {
		for _, n := range ns {
			if n == nil {
				continue
			}
			if n.Kind == KindLoop && subtreeFetchesCursor(tree, n, cursor) {
				out = append(out, n)
				continue
			}
			walk(n.Children)
		}
	}
	walk(tree.Root)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].EndLine < out[j].EndLine
	})
	return out
}

func subtreeFetchesCursor(tree *Tree, n *Node, cursor string) bool {
	if n == nil {
		return false
	}
	if n.Kind == KindSQL && strings.EqualFold(n.Sub, "FETCH") {
		if name := sqlNodeCursorName(tree, n); name != "" && ir.SameCursor(name, cursor) {
			return true
		}
	}
	for _, c := range n.Children {
		if subtreeFetchesCursor(tree, c, cursor) {
			return true
		}
	}
	return false
}

func sqlNodeCursorName(tree *Tree, n *Node) string {
	if tree != nil && tree.facts != nil {
		for i := range tree.facts.AllSQL {
			s := &tree.facts.AllSQL[i]
			if s.Func == tree.Function && s.StartLine == n.Line && s.CursorName != "" {
				return s.CursorName
			}
		}
	}
	return cursorFromSQLText(n.Text)
}

func chooseFetchLoop(loops []*Node, q *ir.Query, open int) int {
	if len(loops) == 0 {
		return -1
	}
	if len(loops) == 1 {
		return 0
	}
	for i, l := range loops {
		if q.StartLine >= l.Line && q.StartLine <= nodeEndLine(l) {
			return i
		}
	}
	for i, l := range loops {
		for _, fs := range q.FetchSites {
			if fs.Line >= l.Line && fs.Line <= nodeEndLine(l) {
				return i
			}
		}
	}
	best := -1
	for i, l := range loops {
		if l.Line >= open && (best < 0 || l.Line < loops[best].Line) {
			best = i
		}
	}
	if best >= 0 {
		return best
	}
	return 0
}
