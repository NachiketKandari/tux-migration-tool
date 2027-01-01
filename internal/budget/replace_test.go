package budget

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/ir"
)

func q(id string, start, end int) *ir.Query {
	return &ir.Query{ID: id, Type: ir.QuerySelectMulti, StartLine: start, EndLine: end}
}

func callsFor(ids ...string) map[string]DBCall {
	out := map[string]DBCall{}
	for _, id := range ids {
		out[id] = DBCall{Receiver: "c.store", Name: "Get" + strings.ReplaceAll(id, "_", ""), CtxName: "c"}
	}
	return out
}

func TestReplaceQueriesAcceptsIdenticalRangeOverlap(t *testing.T) {
	src := "void f() {\n\tEXEC SQL SELECT A FROM T_A;\n\tEXEC SQL SELECT A FROM T_A;\n\tkeep();\n}"
	qs := []*ir.Query{q("q_b", 2, 3), q("q_a", 2, 3)}
	view, err := ReplaceQueries(src, qs, callsFor("q_a", "q_b"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(view.Source, "SELECT") {
		t.Fatalf("raw SQL leaked:\n%s", view.Source)
	}
	wantOrder := []string{"c.store.Getqa(c)", "c.store.Getqb(c)"}
	idxA := strings.Index(view.Source, wantOrder[0])
	idxB := strings.Index(view.Source, wantOrder[1])
	if idxA < 0 || idxB < 0 || idxA >= idxB {
		t.Fatalf("grouped calls not deterministic/ordered:\n%s", view.Source)
	}
	if !strings.Contains(view.Source, "\tkeep();") {
		t.Fatalf("surrounding source lost:\n%s", view.Source)
	}
	if len(view.Report) != 2 {
		t.Fatalf("got %d reports, want 2", len(view.Report))
	}
	if view.Report[0].ViewLine == view.Report[1].ViewLine {
		t.Fatalf("reports share view line: %+v", view.Report)
	}
}

func TestReplaceQueriesAcceptsNestedOverlap(t *testing.T) {
	src := "top();\nEXEC SQL DECLARE c CURSOR FOR SELECT A FROM T_A;\nloop();\nEXEC SQL FETCH c INTO :a;\nEXEC SQL CLOSE c;\nend();"
	qs := []*ir.Query{q("outer", 2, 5), q("inner", 3, 3)}
	view, err := ReplaceQueries(src, qs, callsFor("outer", "inner"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(view.Source, "EXEC SQL") || strings.Contains(view.Source, "SELECT") || strings.Contains(view.Source, "loop()") {
		t.Fatalf("nested region not fully replaced:\n%s", view.Source)
	}
	for _, call := range []string{"c.store.Getouter(c)", "c.store.Getinner(c)"} {
		if !strings.Contains(view.Source, call) {
			t.Errorf("missing call %q:\n%s", call, view.Source)
		}
	}
	if !strings.Contains(view.Source, "top();") || !strings.Contains(view.Source, "end();") {
		t.Errorf("surrounding source lost:\n%s", view.Source)
	}
	if len(view.Report) != 2 {
		t.Fatalf("got %d reports, want 2", len(view.Report))
	}
}

func TestReplaceQueriesAcceptsPartialOverlapAndKeepsDisjointRegion(t *testing.T) {
	src := "a();\nEXEC SQL SELECT A INTO :a FROM T_A;\nEXEC SQL SELECT B INTO :b FROM T_B;\nEXEC SQL SELECT C INTO :c FROM T_C;\nEXEC SQL SELECT D INTO :d FROM T_D;\nb();"
	qs := []*ir.Query{q("q1", 2, 3), q("q2", 3, 4), q("q3", 5, 5)}
	view, err := ReplaceQueries(src, qs, callsFor("q1", "q2", "q3"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(view.Source, "SELECT") {
		t.Fatalf("raw SQL leaked:\n%s", view.Source)
	}
	for _, call := range []string{"c.store.Getq1(c)", "c.store.Getq2(c)", "c.store.Getq3(c)"} {
		if !strings.Contains(view.Source, call) {
			t.Errorf("missing call %q:\n%s", call, view.Source)
		}
	}
	if !strings.Contains(view.Source, "a();") || !strings.Contains(view.Source, "b();") {
		t.Errorf("surrounding source lost:\n%s", view.Source)
	}
	if len(view.Report) != 3 {
		t.Fatalf("got %d reports, want 3", len(view.Report))
	}
	// Deterministic repeated run.
	view2, err := ReplaceQueries(src, qs, callsFor("q1", "q2", "q3"))
	if err != nil {
		t.Fatal(err)
	}
	if view.Source != view2.Source {
		t.Fatalf("non-deterministic output:\n%s\n---\n%s", view.Source, view2.Source)
	}
}

func TestReplaceQueriesKeepsFatalValidationErrors(t *testing.T) {
	src := "line1\nline2\nline3"
	base := callsFor("q1")
	cases := []struct {
		name string
		q    *ir.Query
		call map[string]DBCall
		want string
	}{
		{"out of range", q("q1", 2, 99), base, "outside src"},
		{"missing call", q("q_missing", 2, 2), base, "no resolved DB call"},
		{"empty name", q("q1", 2, 2), map[string]DBCall{"q1": {CtxName: "c"}}, "empty DB call name"},
		{"empty ctx", q("q1", 2, 2), map[string]DBCall{"q1": {Name: "Get"}}, "empty context name"},
	}
	for _, tc := range cases {
		_, err := ReplaceQueries(src, []*ir.Query{tc.q}, tc.call)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err=%v, want containing %q", tc.name, err, tc.want)
		}
	}
}
