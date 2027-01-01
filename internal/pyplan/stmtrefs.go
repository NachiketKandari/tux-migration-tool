package pyplan

import (
	"sort"

	"tux-migration-tool/internal/batchflow"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/pystmt"
)

// QueryRefs maps statement-IR SQL regions to IR query units. A flattened
// cursor is bound at each FETCH line (the DECLARE/OPEN are choreography, not
// the call site); a dynamic statement is bound at its EXECUTE line; every
// other query is bound at its own start line. A truncate half of a rebuild
// pair is skipped: the rebuild method is called once, at the insert site.
//
// all is the file's full query list, including duplicates. The flow carries
// only unique statements, so a second identical UPDATE (BAT_SAMPLE_RETURNS has
// two UPDATE SAMPLE_RET_MSTR sites) would otherwise have no call site and the
// emitted service would show it as unmapped. A duplicate is bound to the ID
// of the statement it folded into, which is the repository method that owns
// both sites.
func QueryRefs(flow *batchflow.Flow, all []*ir.Query) []pystmt.QueryRef {
	if flow == nil {
		return nil
	}
	seen := map[int]bool{}
	pairedTrunc := map[string]bool{}
	for _, s := range flow.Steps {
		if s.TruncateQueryID != "" {
			pairedTrunc[s.TruncateQueryID] = true
		}
	}
	var refs []pystmt.QueryRef
	add := func(line int, q *ir.Query, kind string) {
		if line <= 0 || q == nil || seen[line] {
			return
		}
		if line < flow.BodyStart || line > flow.BodyEnd {
			return
		}
		id := q.ID
		if q.DuplicateOf != "" {
			id = q.DuplicateOf
		}
		seen[line] = true
		refs = append(refs, pystmt.QueryRef{StartLine: line, ID: id, Kind: kind})
	}
	queries := all
	if len(queries) == 0 {
		queries = flow.Queries
	}
	for _, q := range queries {
		if pairedTrunc[q.ID] {
			continue
		}
		switch {
		case q.Dynamic:
			for _, line := range q.Sites {
				add(line, q, string(q.Type))
			}
		case q.CursorFlattened:
			if len(q.FetchSites) == 0 {
				add(q.StartLine, q, "FETCH")
				continue
			}
			for _, site := range q.FetchSites {
				add(site.Line, q, "FETCH")
			}
		default:
			add(q.StartLine, q, string(q.Type))
		}
	}
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].StartLine < refs[j].StartLine })
	return refs
}
