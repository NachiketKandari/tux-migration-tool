package plan

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/ir"
	scanner "tux-migration-tool/internal/tsscan"
)

func findDef(t *testing.T, src, name string) scanner.FunctionDef {
	t.Helper()
	facts, err := scanner.ScanBytes([]byte(src), "sample.pc")
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	for _, d := range facts.Functions {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("function %s not scanned (have %d functions)", name, len(facts.Functions))
	return scanner.FunctionDef{}
}

func TestHelperSignatureStructReturnAndOutParams(t *testing.T) {
	src := `struct st_metric_row fn_fetch_metric(char* c_user_id,long li_session_id,char* c_filter,long l_tenant,char* c_scope,double d_rate,double *d_total,char* c_note)
{
	EXEC SQL SELECT NAV INTO :d_rate FROM T_NAV WHERE USER_ID = :c_user_id;
	return st;
}
`
	def := findDef(t, src, "fn_fetch_metric")
	params, idx, ret, ok := helperSignatureDetailed(def, src)
	if !ok {
		t.Fatalf("struct-return helper declaration was not readable")
	}
	if ret != "*models.StMetricRow" {
		t.Errorf("return = %q, want *models.StMetricRow", ret)
	}
	wantParams := []FnParam{
		{Name: "c_user_id", Type: "string"},
		{Name: "c_filter", Type: "string"},
		{Name: "l_tenant", Type: "int64"},
		{Name: "c_scope", Type: "string"},
		{Name: "d_rate", Type: "float64"},
		{Name: "d_total", Type: "*float64"},
		{Name: "c_note", Type: "string"},
	}
	if len(params) != len(wantParams) {
		t.Fatalf("params = %+v, want %+v", params, wantParams)
	}
	for i := range wantParams {
		if params[i] != wantParams[i] {
			t.Errorf("param[%d] = %+v, want %+v", i, params[i], wantParams[i])
		}
	}
	// li_session_id at declaration index 1 was dropped; the remaining
	// positions stay aligned to the legacy call site.
	wantIdx := []int{0, 2, 3, 4, 5, 6, 7}
	if len(idx) != len(wantIdx) {
		t.Fatalf("indexes = %v, want %v", idx, wantIdx)
	}
	for i := range wantIdx {
		if idx[i] != wantIdx[i] {
			t.Errorf("index[%d] = %d, want %d", i, idx[i], wantIdx[i])
		}
	}
}

func TestHelperSignatureArrayAndStructParams(t *testing.T) {
	src := `int fn_apply(char *c_buf, int i_ids[], const struct st_row *row, double d_vals[4])
{
	return 0;
}
`
	def := findDef(t, src, "fn_apply")
	params, _, ret, ok := helperSignatureDetailed(def, src)
	if !ok {
		t.Fatal("array/struct parameter declaration was not readable")
	}
	if ret != "int" {
		t.Errorf("return = %q, want int", ret)
	}
	want := []FnParam{
		{Name: "c_buf", Type: "string"},
		{Name: "i_ids", Type: "[]int"},
		{Name: "row", Type: "*models.StRow"},
		{Name: "d_vals", Type: "[]float64"},
	}
	if len(params) != len(want) {
		t.Fatalf("params = %+v, want %+v", params, want)
	}
	for i := range want {
		if params[i] != want[i] {
			t.Errorf("param[%d] = %+v, want %+v", i, params[i], want[i])
		}
	}
}

func testQueryFor(id, owner string) *ir.Query {
	return &ir.Query{
		ID:             id,
		Type:           ir.QuerySelectSingle,
		TemplateID:     "db_method_select_single",
		SQL:            "SELECT COL FROM T_SAMPLE WHERE ID = ?",
		StartLine:      3,
		EndLine:        5,
		OwningFunction: owner,
		Tables:         []string{"T_SAMPLE"},
		Binds:          []string{"c_user_id"},
		RowShape:       []string{"sql_col"},
	}
}

func TestBuildAccountsForUnreadableHelperQueries(t *testing.T) {
	src := `void HANDLE(TPSVCINFO *rqst) {
	fn_weird("u");
}

int fn_weird(char *c_name, int (*cb)(char *))
{
	EXEC SQL SELECT COL INTO :sql_col FROM T_SAMPLE WHERE ID = :c_name;
	return 0;
}
`
	f := &ir.File{
		Path:      "sample.pc",
		Entry:     "HANDLE",
		Queries:   []*ir.Query{testQueryFor("q_weird", "fn_weird")},
		Functions: []string{"HANDLE", "fn_weird"},
	}
	p, err := Build(Options{
		Main:   f,
		Source: src,
		Mapping: &Mapping{
			Service: "sample",
			Module:  "app/sample",
		},
		Budget: budget.New(12000, 4000, 4),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	// The helper-owned query must still have a DBMethod unit.
	foundDB := false
	for _, u := range p.Units {
		if u.Kind == KindDBMethod && len(u.QueryIDs) == 1 && u.QueryIDs[0] == "q_weird" {
			foundDB = true
		}
	}
	if !foundDB {
		t.Fatalf("unreadable helper's query was not planned as a DBMethod unit: units=%+v skipped=%+v", p.Units, p.Skipped)
	}
	for _, s := range p.Skipped {
		if s.QueryID == "q_weird" {
			t.Errorf("helper-owned query was silently skipped: %+v", s)
		}
	}
	if len(p.OrphanHelpers) != 1 || p.OrphanHelpers[0].Name != "fn_weird" {
		t.Fatalf("orphan helper record missing: %+v", p.OrphanHelpers)
	}
	if len(p.OrphanHelpers[0].QueryIDs) != 1 || p.OrphanHelpers[0].QueryIDs[0] != "q_weird" {
		t.Errorf("orphan helper record lost query ownership: %+v", p.OrphanHelpers[0])
	}
	hasWarn := false
	for _, w := range p.Warnings {
		if strings.Contains(w, "fn_weird") && strings.Contains(w, "orphan") {
			hasWarn = true
		}
	}
	if !hasWarn {
		t.Errorf("expected explicit warning for unreadable helper; warnings=%v", p.Warnings)
	}
}

func TestBuildReadsStructReturnHelperAndOwnsQuery(t *testing.T) {
	src := `void HANDLE(TPSVCINFO *rqst) {
	fn_fetch_metric("u", 1, "a", 2, "s", 1.5, &d_out, "f");
}

struct st_metric_row fn_fetch_metric(char* c_user_id,long li_session_id,char* c_filter,long l_tenant,char* c_scope,double d_rate,double *d_total,char* c_note)
{
	EXEC SQL SELECT NAV INTO :d_rate FROM T_NAV WHERE USER_ID = :c_user_id;
	return st;
}
`
	f := &ir.File{
		Path:      "sample.pc",
		Entry:     "HANDLE",
		Queries:   []*ir.Query{testQueryFor("q_metric", "fn_fetch_metric")},
		Functions: []string{"HANDLE", "fn_fetch_metric"},
	}
	p, err := Build(Options{
		Main:    f,
		Source:  src,
		Mapping: &Mapping{Service: "sample", Module: "app/sample"},
		Budget:  budget.New(12000, 4000, 4),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(p.OrphanHelpers) != 0 {
		t.Errorf("struct-return helper unexpectedly recorded as orphan: %+v", p.OrphanHelpers)
	}
	foundHelper := false
	for _, h := range p.FnHelpers {
		if h.Name == "fn_fetch_metric" {
			foundHelper = true
			if h.Return != "*models.StMetricRow" {
				t.Errorf("helper return = %q, want *models.StMetricRow", h.Return)
			}
			if len(h.Params) != 7 {
				t.Errorf("helper params = %+v, want 7", h.Params)
			}
		}
	}
	if !foundHelper {
		t.Fatalf("same-file struct-return helper was not planned: %+v", p.FnHelpers)
	}
	foundUnit := false
	for _, u := range p.Units {
		if u.Kind == KindFnHelper && u.Name == "FnFetchMetric" {
			foundUnit = true
			if len(u.QueryIDs) != 1 || u.QueryIDs[0] != "q_metric" {
				t.Errorf("helper unit query IDs = %v, want [q_metric]", u.QueryIDs)
			}
		}
	}
	if !foundUnit {
		t.Errorf("KindFnHelper unit missing")
	}
}

func TestInferStubTypedFromPrototype(t *testing.T) {
	src := `int fn_calc(char *c_name, long li_value);
void HANDLE() {
	fn_calc("x", 7);
}
`
	st := Stub{Fn: "fn_calc", Reason: "undefined"}
	InferStub(&st, src, &ir.File{}, []int{3})
	if !st.Typed {
		t.Fatal("stub not marked typed")
	}
	if st.GoName != "fnCalc" {
		t.Errorf("GoName = %q, want fnCalc", st.GoName)
	}
	if len(st.Params) != 2 || st.Params[0] != (FnParam{Name: "c_name", Type: "string"}) ||
		st.Params[1] != (FnParam{Name: "li_value", Type: "int64"}) {
		t.Errorf("params = %+v", st.Params)
	}
	if st.Return != "int" {
		t.Errorf("return = %q, want int", st.Return)
	}
	if st.Signature != "func fnCalc(c_name string, li_value int64) int" {
		t.Errorf("signature = %q", st.Signature)
	}
	if st.Kind != StubKindPure {
		t.Errorf("kind = %q, want pure", st.Kind)
	}
}

func TestInferStubFromCallsitesDropsSessionArgsAndDefaultsTypes(t *testing.T) {
	src := `void HANDLE() {
	fn_parse(c_user_id, c_payload, li_session_id);
}
`
	main := &ir.File{HostVars: []ir.HostVar{
		{Name: "c_payload", CType: "char", GoHint: "string"},
	}}
	st := Stub{Fn: "fn_parse", Reason: "undefined"}
	InferStub(&st, src, main, []int{2})
	if !st.Typed {
		t.Fatal("stub not marked typed")
	}
	// li_session_id is middleware-owned and dropped, while the user id is a
	// real input and stays (reconciled with helperDropParams).
	if len(st.Params) != 2 || st.Params[0] != (FnParam{Name: "cUserId", Type: "string"}) ||
		st.Params[1] != (FnParam{Name: "cPayload", Type: "string"}) {
		t.Fatalf("params = %+v, want cUserId and cPayload strings", st.Params)
	}
	if st.Signature != "func fnParse(cUserId string, cPayload string) int" {
		t.Errorf("signature = %q", st.Signature)
	}
}

func TestInferStubPrototypeKeepsUserIdAndDropsSession(t *testing.T) {
	src := `int fn_lookup(char *c_user_id, long l_sssn_id, char *c_key);
void HANDLE() {
	fn_lookup(c_user_id, l_sssn_id, c_key);
}
`
	st := Stub{Fn: "fn_lookup", Reason: "undefined"}
	InferStub(&st, src, &ir.File{}, []int{3})
	want := []FnParam{{Name: "c_user_id", Type: "string"}, {Name: "c_key", Type: "string"}}
	if len(st.Params) != len(want) {
		t.Fatalf("params = %+v, want %+v", st.Params, want)
	}
	for i := range want {
		if st.Params[i] != want[i] {
			t.Errorf("param[%d] = %+v, want %+v", i, st.Params[i], want[i])
		}
	}
}

func TestInferStubPartialPrototypeFallsBackToCallsites(t *testing.T) {
	src := `int fn_calc(MYSTERY_TYPE c_weird, char *c_name);
void HANDLE() {
	fn_calc(c_name, "x");
}
`
	st := Stub{Fn: "fn_calc", Reason: "undefined"}
	InferStub(&st, src, &ir.File{}, []int{3})
	if len(st.Params) != 2 {
		t.Fatalf("params = %+v, want callsite-inferred 2 params (partial prototype must not drop one)", st.Params)
	}
	for _, p := range st.Params {
		if p.Name == "c_weird" {
			t.Fatalf("unmappable prototype parameter survived: %+v", st.Params)
		}
	}
	if st.Params[0] != (FnParam{Name: "cName", Type: "string"}) || st.Params[1].Type != "string" {
		t.Errorf("params = %+v, want callsite inference", st.Params)
	}
}

func TestInferStubUnreadablePrototypeFallsBackToCallsites(t *testing.T) {
	src := `MYSTERY_RET fn_emit(char *c_name);
void HANDLE() {
	fn_emit(c_name);
}
`
	st := Stub{Fn: "fn_emit", Reason: "undefined"}
	InferStub(&st, src, &ir.File{}, []int{3})
	if len(st.Params) != 1 || st.Params[0].Name != "cName" || st.Params[0].Type != "string" {
		t.Fatalf("params = %+v, want one callsite-inferred cName string", st.Params)
	}
	if st.Return != "int" {
		t.Errorf("return = %q, want legacy int default", st.Return)
	}
}

func TestBuildFnLibMarksDerivedSignaturesFixed(t *testing.T) {
	src := `int fn_double(int i_val)
{
	return i_val * 2;
}

void HANDLE() {
	int i_x;
	i_x = fn_double(3);
}
`
	f := &ir.File{Path: "fn_sample.pc", Functions: []string{"fn_double", "HANDLE"}}
	p, err := BuildFnLib(Options{Main: f, Source: src, Budget: budget.New(12000, 4000, 4)})
	if err != nil {
		t.Fatalf("BuildFnLib: %v", err)
	}
	found := false
	for _, h := range p.FnHelpers {
		if h.Name == "fn_double" {
			found = true
			if !h.Fixed {
				t.Errorf("fn-lib helper signature not marked Fixed: %+v", h)
			}
			if len(h.Params) != 1 || h.Params[0] != (FnParam{Name: "i_val", Type: "int"}) {
				t.Errorf("params = %+v", h.Params)
			}
		}
	}
	if !found {
		t.Fatalf("fn_double helper missing: %+v", p.FnHelpers)
	}
}

func TestInferStubZeroArgIsZeroArgTyped(t *testing.T) {
	src := `void HANDLE() {
	fn_ping();
}
`
	st := Stub{Fn: "fn_ping"}
	InferStub(&st, src, &ir.File{}, []int{2})
	if !st.Typed || len(st.Params) != 0 {
		t.Fatalf("stub = %+v, want typed zero-arg", st)
	}
	if st.Signature != "func fnPing() int" {
		t.Errorf("signature = %q, want func fnPing() int", st.Signature)
	}
	if st.Return != "int" {
		t.Errorf("return = %q, want int", st.Return)
	}
}

func TestBuildAccountsForHelperQueryEvenWhenDefinitionNotScanned(t *testing.T) {
	// The tree-sitter walker does not expose a pointer-return definition as a
	// FunctionDef; the query it owns must still become a DBMethod unit with an
	// explicit orphan record rather than a silent unmapped skip.
	src := `void HANDLE(TPSVCINFO *rqst) {
	fn_hidden("u");
}
`
	f := &ir.File{
		Path:      "sample.pc",
		Entry:     "HANDLE",
		Queries:   []*ir.Query{testQueryFor("q_hidden", "fn_hidden")},
		Functions: []string{"HANDLE"},
	}
	p, err := Build(Options{
		Main:    f,
		Source:  src,
		Mapping: &Mapping{Service: "sample", Module: "app/sample"},
		Budget:  budget.New(12000, 4000, 4),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	foundDB := false
	for _, u := range p.Units {
		if u.Kind == KindDBMethod && len(u.QueryIDs) == 1 && u.QueryIDs[0] == "q_hidden" {
			foundDB = true
		}
	}
	if !foundDB {
		t.Fatalf("helper-owned query not planned: %+v skipped=%+v", p.Units, p.Skipped)
	}
	if len(p.OrphanHelpers) != 1 || p.OrphanHelpers[0].Name != "fn_hidden" {
		t.Fatalf("orphan record missing: %+v", p.OrphanHelpers)
	}
}
