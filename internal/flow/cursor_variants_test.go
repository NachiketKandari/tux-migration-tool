package flow

import (
	"sort"
	"strings"
	"testing"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/ir"
)

const syntheticCursorFlowSrc = `void SYNTH_ENTRY(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		EXEC SQL EXECUTE BEGIN OPEN :cur_items FOR SELECT ITEM_A, ITEM_B INTO :h_a, :h_b FROM T_SYNTH_A WHERE K = :h_key; END; END-EXEC;
	} else if (c_mode == 'B') {
		EXEC SQL EXECUTE BEGIN OPEN :cur_items FOR SELECT ITEM_C INTO :h_c FROM T_SYNTH_B WHERE K = :h_key; END; END-EXEC;
	} else {
		EXEC SQL EXECUTE BEGIN OPEN :cur_items FOR SELECT ITEM_D INTO :h_d FROM T_SYNTH_C WHERE K = :h_key; END; END-EXEC;
	}
	for (i = 0; i < 10; i++) {
		EXEC SQL FETCH :cur_items INTO :h_a, :h_b;
		if (sqlca.sqlcode != 0) break;
		Fadd32(ptr_fml_Obuffer, FML_ITEM, &h_a, 0);
	}
	EXEC SQL CLOSE :cur_items;
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func syntheticCursorFlow(t *testing.T) (*ir.File, *Tree, *Scenario) {
	t.Helper()
	f, err := ir.ExtractSourceOpts([]byte(syntheticCursorFlowSrc), "synthetic.pc", ir.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := TreeFor(syntheticCursorFlowSrc, f)
	if err != nil {
		t.Fatal(err)
	}
	sc := ScenarioFor(tree, nil, "whole")
	return f, tree, sc
}

func walkNodes(ns []*Node, fn func(*Node)) {
	for _, n := range ns {
		if n == nil {
			continue
		}
		fn(n)
		walkNodes(n.Children, fn)
	}
}

func TestAnnotateSharedCursorFetchLoopOwnsNoVariant(t *testing.T) {
	f, tree, _ := syntheticCursorFlow(t)
	qids := map[string]bool{}
	for _, q := range f.Queries {
		if q.CursorFlattened {
			qids[q.ID] = true
		}
	}
	if len(qids) != 3 {
		t.Fatalf("got %d flattened cursor queries, want 3", len(qids))
	}
	openOwners := map[string]int{}
	loopAttached := []string{}
	walkNodes(tree.Root, func(n *Node) {
		if n.Kind == KindSQL && n.Sub == "OPEN_CURSOR_FOR" {
			cursorIDs := 0
			for _, id := range n.QueryIDs {
				if qids[id] {
					cursorIDs++
					openOwners[id]++
				}
			}
			if cursorIDs != 1 {
				t.Errorf("open SQL node L%d carries %d cursor variant ids: %v", n.Line, cursorIDs, n.QueryIDs)
			}
		}
		if n.Kind == KindLoop {
			for _, id := range n.QueryIDs {
				if qids[id] {
					loopAttached = append(loopAttached, n.Sub+":"+id)
				}
			}
		}
		if n.Kind == KindSQL && (n.Sub == "FETCH" || n.Sub == "CLOSE") {
			for _, id := range n.QueryIDs {
				if qids[id] {
					t.Errorf("shared %s SQL node L%d owns variant %q", n.Sub, n.Line, id)
				}
			}
		}
	})
	if len(openOwners) != 3 {
		t.Errorf("open nodes did not map one-to-one to variants: %v", openOwners)
	}
	if len(loopAttached) != 0 {
		t.Errorf("shared fetch loop attached variant ids: %v", loopAttached)
	}
}

func TestScenarioSourceSharedCursorPlumbingResolution(t *testing.T) {
	f, tree, sc := syntheticCursorFlow(t)
	text, regions := ScenarioSource(sc, tree, []byte(syntheticCursorFlowSrc))
	// Shared cursor plumbing (FETCH/CLOSE) is elided from the pre-replacement
	// slice; per-variant OPEN statements stay as replaceable query regions.
	for _, raw := range []string{"FETCH :cur_items", "CLOSE :cur_items", "EXEC SQL FETCH", "EXEC SQL CLOSE"} {
		if strings.Contains(text, raw) {
			t.Errorf("rendered scenario source leaked shared cursor plumbing %q:\n%s", raw, text)
		}
	}
	if !strings.Contains(text, "shared cursor plumbing") {
		t.Errorf("missing neutral shared cursor plumbing marker:\n%s", text)
	}
	if !strings.Contains(text, "cur_items") {
		t.Errorf("marker missing cursor group:\n%s", text)
	}
	var ids []string
	for _, q := range f.Queries {
		if q.CursorFlattened {
			ids = append(ids, q.ID)
		}
	}
	for _, id := range ids {
		if !strings.Contains(text, id) {
			t.Errorf("marker/ids missing query %q:\n%s", id, text)
		}
	}
	if len(regions) != 3 {
		t.Fatalf("got %d scenario query regions, want 3: %v\n%s", len(regions), regions, text)
	}
	type span struct {
		id       string
		start, e int
	}
	var spans []span
	for id, r := range regions {
		if r[0] < 1 || r[1] < r[0] || r[1] > len(strings.Split(text, "\n")) {
			t.Errorf("query %s range %v outside rendered text", id, r)
		}
		spans = append(spans, span{id: id, start: r[0], e: r[1]})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	for i := 1; i < len(spans); i++ {
		if spans[i-1].e >= spans[i].start {
			t.Errorf("overlapping scenario regions: %s %d-%d and %s %d-%d",
				spans[i-1].id, spans[i-1].start, spans[i-1].e, spans[i].id, spans[i].start, spans[i].e)
		}
	}
	linesOut := strings.Split(text, "\n")
	for _, sp := range spans {
		chunk := strings.Join(linesOut[sp.start-1:sp.e], "\n")
		if !strings.Contains(chunk, "OPEN :cur_items") {
			t.Errorf("region %s does not cover its own open statement: %q", sp.id, chunk)
		}
	}
	// The post-replacement view must carry every resolved call and no raw SQL.
	queries := make([]*ir.Query, 0, len(regions))
	calls := map[string]budget.DBCall{}
	for _, q := range f.Queries {
		if !q.CursorFlattened {
			continue
		}
		r, ok := regions[q.ID]
		if !ok {
			t.Fatalf("missing region for query %q", q.ID)
		}
		cp := *q
		cp.StartLine, cp.EndLine = r[0], r[1]
		queries = append(queries, &cp)
		calls[q.ID] = budget.DBCall{Receiver: "c.store", Name: "Fetch" + strings.ReplaceAll(q.ID, "_", ""), CtxName: "c"}
	}
	view, err := budget.ReplaceQueries(text, queries, calls)
	if err != nil {
		t.Fatalf("ReplaceQueries after ScenarioSource failed: %v\nsource:\n%s", err, text)
	}
	for _, raw := range []string{"SELECT", "T_SYNTH_A", "T_SYNTH_B", "T_SYNTH_C", ":cur_items", "FETCH"} {
		if strings.Contains(view.Source, raw) {
			t.Errorf("post-replacement view leaked raw SQL token %q:\n%s", raw, view.Source)
		}
	}
	for id, call := range calls {
		if !strings.Contains(view.Source, call.Line()) {
			t.Errorf("post-replacement view missing call for %s (%s):\n%s", id, call.Line(), view.Source)
		}
	}
	if len(view.Report) != 3 {
		t.Errorf("got %d query reports, want 3", len(view.Report))
	}
}

func TestCursorOpenCloseLinesNilQuery(t *testing.T) {
	if open, closeLine := cursorOpenCloseLines(nil, nil); open != 0 || closeLine != 0 {
		t.Fatalf("nil query returned (%d,%d), want (0,0)", open, closeLine)
	}
	f, tree, _ := syntheticCursorFlow(t)
	_ = f
	if open, closeLine := cursorOpenCloseLines(tree, nil); open != 0 || closeLine != 0 {
		t.Fatalf("nil query with tree returned (%d,%d), want (0,0)", open, closeLine)
	}
}

func TestCursorVariantsMetadata(t *testing.T) {
	f, tree, sc := syntheticCursorFlow(t)
	vars := CursorVariants(sc, tree, f)
	if len(vars) != 3 {
		t.Fatalf("got %d cursor variants, want 3: %+v", len(vars), vars)
	}
	var want []string
	for _, q := range f.Queries {
		if q.CursorFlattened {
			want = append(want, q.ID)
		}
	}
	guards := map[string]bool{}
	loopSpan := [2]int{}
	for i, v := range vars {
		if v.QueryID != want[i] {
			t.Errorf("variant %d query id=%q want %q", i, v.QueryID, want[i])
		}
		if v.CursorGroup != "cur_items" {
			t.Errorf("variant %d group=%q", i, v.CursorGroup)
		}
		if v.Variant != i+1 {
			t.Errorf("variant %d number=%d want %d", i, v.Variant, i+1)
		}
		if v.Guard == "" {
			t.Errorf("variant %d has empty guard", i)
		}
		guards[v.Guard] = true
		if v.OpenLine == 0 || v.CloseLine == 0 || v.CloseLine < v.OpenLine {
			t.Errorf("variant %d bad open/close %d/%d", i, v.OpenLine, v.CloseLine)
		}
		if v.FetchLoopStart == 0 || v.FetchLoopEnd < v.FetchLoopStart {
			t.Errorf("variant %d missing fetch loop: %d-%d", i, v.FetchLoopStart, v.FetchLoopEnd)
		}
		span := [2]int{v.FetchLoopStart, v.FetchLoopEnd}
		if i == 0 {
			loopSpan = span
		} else if span != loopSpan {
			t.Errorf("variant %d fetch loop %v != %v", i, span, loopSpan)
		}
		if !v.SharedFetchLoop {
			t.Errorf("variant %d should mark shared fetch loop", i)
		}
		if len(v.Sites) == 0 {
			t.Errorf("variant %d has no sites", i)
		}
	}
	if len(guards) != 3 {
		t.Errorf("expected 3 distinct variant guards, got %v", guards)
	}
	if !strings.Contains(vars[0].Guard, "'A'") || !strings.Contains(vars[1].Guard, "'B'") || vars[2].Guard != "else" {
		t.Errorf("unexpected guards: %q, %q, %q", vars[0].Guard, vars[1].Guard, vars[2].Guard)
	}
	// Method form mirrors the function.
	gotMethod := sc.CursorVariants(tree, f)
	if len(gotMethod) != len(vars) {
		t.Errorf("method form returned %d variants, want %d", len(gotMethod), len(vars))
	}
}

func TestScenarioSourcePerArmSharedCursorReplacesCleanly(t *testing.T) {
	f, tree, _ := syntheticCursorFlow(t)
	axis := tree.DispatchAxisFor([]byte(syntheticCursorFlowSrc))
	if axis == nil {
		t.Fatalf("synthetic fixture did not yield a dispatch axis")
	}
	scens := Scenarios(tree, axis)
	if len(scens) < 2 {
		t.Fatalf("got %d scenarios, want at least 2", len(scens))
	}
	calls := map[string]budget.DBCall{}
	for _, q := range f.Queries {
		if q.CursorFlattened {
			calls[q.ID] = budget.DBCall{Receiver: "c.store", Name: "Fetch" + strings.ReplaceAll(q.ID, "_", ""), CtxName: "c"}
		}
	}
	for _, sc := range scens {
		text, regions := ScenarioSource(sc, tree, []byte(syntheticCursorFlowSrc))
		if strings.Contains(text, "FETCH :cur_items") || strings.Contains(text, "CLOSE :cur_items") {
			t.Errorf("%s: shared plumbing leaked:\n%s", sc.Key, text)
		}
		queries := make([]*ir.Query, 0, len(regions))
		for id, r := range regions {
			q := queryByID(f, id)
			if q == nil {
				t.Fatalf("%s: no IR query %q", sc.Key, id)
			}
			cp := *q
			cp.StartLine, cp.EndLine = r[0], r[1]
			queries = append(queries, &cp)
		}
		view, err := budget.ReplaceQueries(text, queries, calls)
		if err != nil {
			t.Errorf("%s: ReplaceQueries failed: %v\ntext:\n%s\nregions:%v", sc.Key, err, text, regions)
			continue
		}
		for _, raw := range []string{"SELECT", "T_SYNTH_A", "T_SYNTH_B", "T_SYNTH_C", ":cur_items"} {
			if strings.Contains(view.Source, raw) {
				t.Errorf("%s: post-replacement view leaked %q:\n%s", sc.Key, raw, view.Source)
			}
		}
		if len(regions) == 0 {
			t.Errorf("%s: no replaceable variant regions:\n%s", sc.Key, text)
		}
	}
}
