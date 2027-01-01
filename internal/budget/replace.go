package budget

import (
	"fmt"
	"sort"
	"strings"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/ir"
)

// QueryReport is the per-query accounting of one replacement — the audit
// side of the rewrite (PRD §4.7): what was removed, what replaced it, and
// where both live.
type QueryReport struct {
	QueryID     string
	QueryType   ir.QueryType
	StartLine   int // 1-based source lines of the replaced region
	EndLine     int
	ViewLine    int // 1-based line of the call in the rewritten source
	LinesBefore int
	CharsBefore int
	CharsAfter  int
}

// View is the rewritten legacy source plus its accounting.
type View struct {
	Source string
	Report []QueryReport

	CharsBefore int // total chars of the replaced SQL regions
	CharsAfter  int // total chars of the replacing call lines
}

// ShrinkPct returns the char mass removed from the replaced regions.
func (v View) ShrinkPct() float64 {
	if v.CharsBefore == 0 {
		return 0
	}
	return (1 - float64(v.CharsAfter)/float64(v.CharsBefore)) * 100
}

// ReplaceQueries rewrites src — a whole .pc file or a branch slice — by
// replacing every query's [StartLine, EndLine] line range (1-based,
// inclusive, interpreted relative to src; flattened cursors already span
// DECLARE..CLOSE) with its resolved call lines, indented to the replaced
// first line's depth. Every query must resolve in calls and every call must
// carry a context name — a gap is an error, never a raw-SQL passthrough,
// since the controller prompt contract (§4.2.4) forbids leaking SQL.
//
// Overlapping/shared ranges are tolerated rather than fatal: flattened cursor
// variants and shared cursor plumbing can give several queries identical,
// nested, or partially overlapping spans. Overlapping ranges are grouped into
// one replacement region (transitively, inclusive-line overlap) that emits
// every grouped query's call line in deterministic order (source start, end,
// then query ID), so no raw SQL survives and every query gets a QueryReport.
// Exact duplicate ranges are merged the same way. View.CharsBefore counts each
// merged replacement region once; QueryReport.CharsBefore counts that query's
// own original span. Out-of-range, missing-call, empty-name and empty-context
// errors stay fatal.
func ReplaceQueries(src string, queries []*ir.Query, calls map[string]DBCall) (View, error) {
	ranges := make([]*ir.Query, 0, len(queries))
	for _, q := range queries {
		if q == nil {
			return View{}, fmt.Errorf("budget: nil query in replacement set")
		}
		ranges = append(ranges, q)
	}
	sort.SliceStable(ranges, func(i, j int) bool {
		if ranges[i].StartLine != ranges[j].StartLine {
			return ranges[i].StartLine < ranges[j].StartLine
		}
		if ranges[i].EndLine != ranges[j].EndLine {
			return ranges[i].EndLine < ranges[j].EndLine
		}
		return ranges[i].ID < ranges[j].ID
	})

	lines := strings.Split(src, "\n")
	for _, q := range ranges {
		if q.StartLine < 1 || q.EndLine < q.StartLine || q.EndLine > len(lines) {
			return View{}, fmt.Errorf("budget: query %q range %d-%d outside src (%d lines)",
				q.ID, q.StartLine, q.EndLine, len(lines))
		}
		call, ok := calls[q.ID]
		if !ok {
			return View{}, fmt.Errorf("budget: no resolved DB call for query %q", q.ID)
		}
		if call.Name == "" {
			return View{}, fmt.Errorf("budget: empty DB call name for query %q", q.ID)
		}
		if call.CtxName == "" {
			return View{}, fmt.Errorf("budget: empty context name for query %q call %s", q.ID, call.Name)
		}
	}

	type cluster struct {
		members    []*ir.Query
		start, end int
	}
	var clusters []*cluster
	for _, q := range ranges {
		if len(clusters) == 0 {
			clusters = append(clusters, &cluster{members: []*ir.Query{q}, start: q.StartLine, end: q.EndLine})
			continue
		}
		last := clusters[len(clusters)-1]
		if q.StartLine <= last.end {
			last.members = append(last.members, q)
			if q.EndLine > last.end {
				last.end = q.EndLine
			}
			continue
		}
		clusters = append(clusters, &cluster{members: []*ir.Query{q}, start: q.StartLine, end: q.EndLine})
	}

	regionChars := func(start, end int) int {
		chars := 0
		if region := lines[start:end]; len(region) > 0 {
			for _, l := range region {
				chars += len(l) + 1
			}
			chars--
		}
		return chars
	}

	view := View{Report: make([]QueryReport, 0, len(ranges))}
	var out []string
	pos := 0 // 0-based index of the next uncopied line
	for _, cl := range clusters {
		start, end := cl.start-1, cl.end // half-open for copy(out, lines)
		out = append(out, lines[pos:start]...)
		indent := common.Leading(lines[start])
		regionLen := regionChars(start, end)
		view.CharsBefore += regionLen
		for _, q := range cl.members {
			call := calls[q.ID]
			callLine := indent + call.Line()
			out = append(out, callLine)
			chars := regionChars(q.StartLine-1, q.EndLine)
			view.Report = append(view.Report, QueryReport{
				QueryID:     q.ID,
				QueryType:   q.Type,
				StartLine:   q.StartLine,
				EndLine:     q.EndLine,
				ViewLine:    len(out), // 1-based: the call was appended last
				LinesBefore: q.EndLine - q.StartLine + 1,
				CharsBefore: chars,
				CharsAfter:  len(callLine),
			})
			view.CharsAfter += len(callLine)
		}
		pos = end
	}
	out = append(out, lines[pos:]...)
	view.Source = strings.Join(out, "\n")
	return view, nil
}
