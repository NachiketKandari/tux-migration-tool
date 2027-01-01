package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/llm"
	"tux-migration-tool/internal/plan"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newFakeLLM(t *testing.T, script ...llm.FakeResponse) (*llm.FakeServer, llm.Client) {
	t.Helper()
	srv := llm.NewFakeServer(script...)
	t.Cleanup(srv.Close)
	client := llm.New(llm.Endpoint{
		ProfileName: "test",
		Model:       "fake",
		APIBase:     srv.URL,
		Timeout:     5 * time.Second,
	})
	return srv, client
}

func syntheticQueries(n int) ([]string, map[string]*ir.Query) {
	ids := make([]string, 0, n)
	byID := make(map[string]*ir.Query, n)
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("q%d", i)
		ids = append(ids, id)
		byID[id] = &ir.Query{
			ID:       id,
			Type:     ir.QuerySelectSingle,
			SQL:      fmt.Sprintf("SELECT COL_%d INTO :sql_col_%d FROM T_SYN_%d WHERE ID = :b1", i, i, i),
			RowShape: []string{fmt.Sprintf("sql_col_%d", i)},
		}
	}
	return ids, byID
}

func namingResponseJSON(name, route string, ids []string, row string) string {
	type method struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Row  string `json:"row,omitempty"`
	}
	ms := make([]method, 0, len(ids))
	for _, id := range ids {
		ms = append(ms, method{ID: id, Name: "M" + strings.ToUpper(strings.TrimPrefix(id, "q")), Row: row})
	}
	b, _ := json.Marshal(map[string]any{
		"name":      name,
		"route":     route,
		"dbMethods": ms,
	})
	return string(b)
}

func promptText(t *testing.T, req map[string]any) string {
	t.Helper()
	return roleMessageText(t, req, "user")
}

func roleMessageText(t *testing.T, req map[string]any, wantRole string) string {
	t.Helper()
	msgs, _ := req["messages"].([]any)
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		if role, _ := m["role"].(string); role == wantRole {
			s, _ := m["content"].(string)
			return s
		}
	}
	t.Fatalf("request has no %s message: %#v", wantRole, req)
	return ""
}

func TestAINameOneBatchesAllQueriesWithStrictCoverage(t *testing.T) {
	ids, byID := syntheticQueries(40)
	script := []llm.FakeResponse{
		{Content: namingResponseJSON("CombinedEndpoint", "/combined", ids[:20], "RowOne")},
		{Content: namingResponseJSON("SecondBatchName", "/other", ids[20:], "RowOne")},
	}
	srv, client := newFakeLLM(t, script...)
	cond := &ir.Condition{Index: 1, StartLine: 1, EndLine: 5, QueryIDs: ids, Expr: "mode == 'A'"}
	lines := []string{"if (strcmp(mode, \"A\") == 0) {"}
	log := testLogger()
	sug, err := aiNameOne(context.Background(), log, client, budget.New(12000, 4000, 4), &ir.File{Entry: "SVC_SYN"}, cond, byID, lines, nil)
	if err != nil {
		t.Fatalf("aiNameOne: %v", err)
	}
	if srv.RequestCount() != 2 {
		t.Fatalf("seam calls = %d, want 2 batches", srv.RequestCount())
	}
	if sug.Name != "CombinedEndpoint" || sug.Route != "/combined" {
		t.Fatalf("merged suggestion name/route = %q %q", sug.Name, sug.Route)
	}
	if len(sug.Methods) != 40 {
		t.Fatalf("merged method pins = %d, want 40", len(sug.Methods))
	}
	for _, id := range ids {
		pin, ok := sug.Methods[id]
		if !ok || pin.Name == "" {
			t.Fatalf("missing method pin for %s: %#v", id, sug.Methods)
		}
		if pin.Row != "" {
			t.Fatalf("default naming kept AI row pin for %s: %q", id, pin.Row)
		}
	}
	p1 := promptText(t, srv.Requests[0])
	p2 := promptText(t, srv.Requests[1])
	if !strings.Contains(p1, "SELECT COL_1 ") || !strings.Contains(p2, "SELECT COL_21 ") {
		t.Fatalf("batch prompts missing SQL:\np1=%s\np2=%s", p1, p2)
	}
	if strings.Contains(p1, "SELECT COL_21 ") || strings.Contains(p2, "SELECT COL_1 ") {
		t.Fatalf("SQL leaked into wrong batch:\np1=%s\np2=%s", p1, p2)
	}
	// Every query id is visible across the batches (compact metadata for the rest).
	for _, id := range ids {
		if !strings.Contains(p1, id) || !strings.Contains(p2, id) {
			t.Fatalf("query id %s not passed in both batch contexts", id)
		}
	}
	sys := roleMessageText(t, srv.Requests[0], "system")
	if !strings.Contains(sys, "union of everything") || !strings.Contains(sys, "raw dispatch-axis") || !strings.Contains(sys, "narrow query") {
		t.Fatalf("system naming prompt lacks union/axis semantics:\n%s", sys)
	}
	if !strings.Contains(p1, "Branch condition:") || !strings.Contains(p1, "Query census (all 40 queries") {
		t.Fatalf("condition prompt lacks census evidence:\n%s", p1)
	}
}

func TestAINameDBMethodsCoversFortyQueriesAndUnknownCoverage(t *testing.T) {
	ids, byID := syntheticQueries(40)
	sortedIDs := append([]string(nil), ids...)
	sort.Strings(sortedIDs)
	batches := partitionQueryBatches(sortedIDs, byID, budget.New(12000, 4000, 4))
	if len(batches) < 2 {
		t.Fatalf("expected multiple batches for 40 queries, got %d", len(batches))
	}
	var script []llm.FakeResponse
	for _, batch := range batches {
		script = append(script, llm.FakeResponse{Content: namingResponseJSON("", "", batch, "")})
	}
	srv, client := newFakeLLM(t, script...)
	sug, err := aiNameDBMethods(context.Background(), testLogger(), client, budget.New(12000, 4000, 4),
		&ir.File{Entry: "SVC_SYN"}, ids, byID, nil)
	if err != nil {
		t.Fatalf("aiNameDBMethods: %v", err)
	}
	if srv.RequestCount() != len(batches) || len(sug.Methods) != 40 {
		t.Fatalf("calls=%d methods=%d, want %d calls and 40 methods", srv.RequestCount(), len(sug.Methods), len(batches))
	}
	for _, id := range ids {
		if pin := sug.Methods[id]; pin.Name == "" {
			t.Fatalf("missing pin for %s", id)
		}
	}
}

func TestParseNameJSONStrictCoverageAndValidation(t *testing.T) {
	if _, err := parseNameJSON(namingResponseJSON("GoodName", "/good", []string{"q1", "q2"}, ""), []string{"q1", "q2"}); err != nil {
		t.Fatalf("valid response rejected: %v", err)
	}
	cases := []struct {
		name    string
		content string
		allowed []string
		want    string
	}{
		{"missing", namingResponseJSON("GoodName", "/good", []string{"q1"}, ""), []string{"q1", "q2"}, "missing query id"},
		{"duplicate", `{"name":"GoodName","route":"/good","dbMethods":[{"id":"q1","name":"One"},{"id":"q1","name":"Two"}]}`, []string{"q1"}, "more than once"},
		{"unknown", namingResponseJSON("GoodName", "/good", []string{"q9"}, ""), []string{"q1"}, "not referenced"},
		{"bad identifier", `{"name":"GoodName","route":"/good","dbMethods":[{"id":"q1","name":"bad_name"}]}`, []string{"q1"}, "not a valid exported Go identifier"},
		{"empty name", `{"name":"","route":"/good","dbMethods":[{"id":"q1","name":"One"}]}`, []string{"q1"}, "missing endpoint name"},
		{"bad route", `{"name":"GoodName","route":"/has space","dbMethods":[{"id":"q1","name":"One"}]}`, []string{"q1"}, "whitespace"},
	}
	for _, tc := range cases {
		_, err := parseNameJSON(tc.content, tc.allowed)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want substring %q", tc.name, err, tc.want)
		}
	}
}

func TestAINameOneRetriesOmittedIDsThenSucceeds(t *testing.T) {
	ids, byID := syntheticQueries(2)
	srv, client := newFakeLLM(t,
		llm.FakeResponse{Content: namingResponseJSON("GoodName", "/good", ids[:1], "")},
		llm.FakeResponse{Content: namingResponseJSON("GoodName", "/good", ids, "")},
	)
	cond := &ir.Condition{Index: 1, StartLine: 1, EndLine: 2, QueryIDs: ids}
	sug, err := aiNameOne(context.Background(), testLogger(), client, budget.New(12000, 4000, 4), &ir.File{Entry: "SVC_SYN"}, cond, byID, []string{"x"}, nil)
	if err != nil {
		t.Fatalf("aiNameOne retry: %v", err)
	}
	if srv.RequestCount() != 2 || len(sug.Methods) != 2 {
		t.Fatalf("calls=%d methods=%d, want retry then full coverage", srv.RequestCount(), len(sug.Methods))
	}

	// Exhausted retries fail (caller takes deterministic fallback).
	_, client2 := newFakeLLM(t,
		llm.FakeResponse{Content: namingResponseJSON("GoodName", "/good", ids[:1], "")},
		llm.FakeResponse{Content: namingResponseJSON("GoodName", "/good", ids[:1], "")},
	)
	if _, err := aiNameOne(context.Background(), testLogger(), client2, budget.New(12000, 4000, 4), &ir.File{Entry: "SVC_SYN"}, cond, byID, []string{"x"}, nil); err == nil {
		t.Fatal("expected error when every attempt omits a query id")
	}
}

func TestAINameOneRowPinsOptIn(t *testing.T) {
	ids, byID := syntheticQueries(1)
	_, client := newFakeLLM(t, llm.FakeResponse{Content: namingResponseJSON("GoodName", "/good", ids, "ProposedRow")})
	cond := &ir.Condition{Index: 1, StartLine: 1, EndLine: 2, QueryIDs: ids}
	defaultSug, err := aiNameOne(context.Background(), testLogger(), client, budget.New(12000, 4000, 4), &ir.File{Entry: "SVC_SYN"}, cond, byID, []string{"x"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if defaultSug.Methods[ids[0]].Row != "" {
		t.Fatalf("default naming kept row pin: %q", defaultSug.Methods[ids[0]].Row)
	}
	_, client2 := newFakeLLM(t, llm.FakeResponse{Content: namingResponseJSON("GoodName", "/good", ids, "ProposedRow")})
	optIn, err := aiNameOneWithOptions(context.Background(), testLogger(), client2, budget.New(12000, 4000, 4),
		&ir.File{Entry: "SVC_SYN"}, cond, byID, []string{"x"}, nil,
		nameOptions{rowPins: true, mapping: &plan.Mapping{Service: "syn"}})
	if err != nil {
		t.Fatal(err)
	}
	if optIn.Methods[ids[0]].Row != "ProposedRow" {
		t.Fatalf("--row-pins did not keep proposed row: %#v", optIn.Methods[ids[0]])
	}
}

func TestDedupeRowNamesUsesGeneratorShapeSignature(t *testing.T) {
	q1 := &ir.Query{
		ID:       "q1",
		Type:     ir.QuerySelectSingle,
		SQL:      "SELECT NVL(A, 0) INTO :sql_x FROM T_SYN WHERE ID = :b1",
		RowShape: []string{"sql_x"},
	}
	q2 := &ir.Query{
		ID:       "q2",
		Type:     ir.QuerySelectSingle,
		SQL:      "SELECT X INTO :sql_x FROM T_SYN WHERE ID = :b1",
		RowShape: []string{"sql_x"},
	}
	byID := map[string]*ir.Query{"q1": q1, "q2": q2}
	sugs := map[string]aiSuggestion{
		"condition:1": {Methods: map[string]methodPinSuggestion{
			"q1": {Name: "GetQ1", Row: "SharedRow"},
			"q2": {Name: "GetQ2", Row: "SharedRow"},
		}},
	}
	dedupeRowNamesWith(&plan.Mapping{Service: "syn"}, sugs, byID, testLogger())
	if sugs["condition:1"].Methods["q1"].Row != "SharedRow" {
		t.Fatalf("first shape lost its row pin: %#v", sugs["condition:1"].Methods["q1"])
	}
	if sugs["condition:1"].Methods["q2"].Row != "" {
		t.Fatalf("same RowShape with different db tag should be dropped, got %q", sugs["condition:1"].Methods["q2"].Row)
	}
}

func TestAINameScenariosPromptCensusAndRouteDedupe(t *testing.T) {
	byID := map[string]*ir.Query{
		"q1": {ID: "q1", Type: ir.QueryUpdate, SQL: "UPDATE T_SYN SET V = :b1 WHERE ID = :b2", RowShape: []string{}},
	}
	srv, client := newFakeLLM(t,
		llm.FakeResponse{Content: namingResponseJSON("SameName", "/same", []string{"q1"}, "")},
		llm.FakeResponse{Content: `{"name":"SameName","route":"/same","dbMethods":[{"id":"q1","name":"UpdateSyn"},{"id":"q1","name":"UpdateSyn"}]}`},
	)
	sc1 := &flow.Scenario{
		Key: "mode=A", Var: "mode", Value: "A",
		Filter:        "mode == 'A' || mode == 'B'",
		FilterMatched: []string{"mode=A"},
		FilterPruned:  []string{"mode=B (empty)"},
		Gets:          []string{"FML_INPUT"},
		Adds:          []string{"FML_OUTPUT"},
		ErrorAdds:     []string{"FML_ERR_MSG"},
		Codes:         []string{"00001"},
		Queries:       []flow.ScenarioQuery{{ID: "q1", DML: true, Tx: true}},
		Body: []*flow.SliceNode{{
			Kind: flow.KindBranch, Line: 3, EndLine: 5,
			Cond: "flag == 'Y'", FoldedCond: "flag == 'Y'", Fold: flow.FoldMixed,
		}},
	}
	sc2 := &flow.Scenario{Key: "mode=B", Var: "mode", Value: "B"}
	// First call succeeds; second response is a duplicate-id rejection, then
	// retry with a valid response (we script the second scenario separately).
	_ = srv
	// Build a scenario-only test with two valid calls so route/name dedupe runs.
	srv.Reset(
		llm.FakeResponse{Content: namingResponseJSON("SameName", "/same", []string{"q1"}, "")},
		llm.FakeResponse{Content: namingResponseJSON("SameName", "/same", []string{"q1"}, "")},
	)
	// Replace the second scenario with one that references q1 too.
	sc2.Queries = []flow.ScenarioQuery{{ID: "q1", DML: true, Tx: true}}
	sugs := aiNameScenarios(context.Background(), testLogger(), client, budget.New(12000, 4000, 4),
		&ir.File{Entry: "SVC_SYN", Queries: []*ir.Query{byID["q1"]}},
		[]*flow.Scenario{sc1, sc2}, nil, []byte("src"), nil)
	prompt := promptText(t, srv.Requests[0])
	for _, want := range []string{
		"Dispatch axis variable: mode", "scenario value: A", "Merged scenarioFilter: mode == 'A' || mode == 'B'",
		"mode=A", "FML_INPUT", "FML_OUTPUT", "flag == 'Y'", "Transaction", "q1",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("scenario prompt missing census evidence %q:\n%s", want, prompt)
		}
	}
	if sugs["mode=A"].Name != "SameName" || sugs["mode=B"].Name != "SameNameB" {
		t.Fatalf("names = %q, %q; want deduped SameName/SameNameB", sugs["mode=A"].Name, sugs["mode=B"].Name)
	}
	if sugs["mode=A"].Route != "/same" || sugs["mode=B"].Route != "/same-b" {
		t.Fatalf("routes = %q, %q; want /same and /same-b", sugs["mode=A"].Route, sugs["mode=B"].Route)
	}
	// Shared query pin resolved deterministically from the first scenario.
	shared := sugs["mode=A"].Methods["q1"]
	second := sugs["mode=B"].Methods["q1"]
	if shared != second || shared.Name == "" {
		t.Fatalf("shared q1 pin not stable: %#v vs %#v", shared, second)
	}
}

// syntheticProcSource is a minimal single-condition service used by the
// ainames integration tests.
const syntheticProcSource = `void SVC_SYN(TPSVCINFO *rqst) {
	char c_flag;
	char c_acc[12];
	FBXR32 *unused;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_FLAG_FLG, 0, &c_flag, 0);
	Fget32(ptr_fml_Ibuffer, FML_MATCH_ACCNT, 0, c_acc, 0);
	if (c_flag == 'A') {
		EXEC SQL SELECT COL_A INTO :sql_a FROM T_SYN_A WHERE ID = :c_acc;
		Fadd32(ptr_fml_Obuffer, FML_PRODUCT_A, &sql_a, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func writeSyntheticRun(t *testing.T, serverURL, mapping string) (dir, pcPath, mappingPath, configPath string) {
	t.Helper()
	dir = t.TempDir()
	pcPath = filepath.Join(dir, "SVC_SYN.pc")
	if err := os.WriteFile(pcPath, []byte(syntheticProcSource), 0o644); err != nil {
		t.Fatal(err)
	}
	mappingPath = filepath.Join(dir, "mapping.yaml")
	if err := os.WriteFile(mappingPath, []byte(mapping), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath = filepath.Join(dir, ".tuxconv.yaml")
	cfg := fmt.Sprintf(`run:
  profile: test
  llm: true
models:
  - name: test
    provider: openai-compatible
    model: fake
    apiBase: %s
    requestOptions:
      timeout: 10s
      retries: 0
`, serverURL)
	if err := os.WriteFile(configPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, pcPath, mappingPath, configPath
}

const syntheticMappingDeterministic = `service: syn
module: app/syn
endpoints:
  - condition: 1                       # lines 1-9 | reads: FML_MATCH_ACCNT | writes: FML_PRODUCT_A
    name: "DraftName"                  # deterministic — edit freely
    route: "/draft-route"              # deterministic — edit freely

dbMethods:                             # deterministic — edit freely; params stay
  q1: {name: DraftPin}   # deterministic — edit freely
`

func loadPatchedMappingForTest(raw string) (*plan.Mapping, error) {
	dir, err := os.MkdirTemp("", "ainames-load-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "mapping.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		return nil, err
	}
	return plan.LoadMapping(path)
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := fn()
	_ = w.Close()
	os.Stdout = old
	b, _ := io.ReadAll(r)
	_ = r.Close()
	return string(b), runErr
}

func TestRunAINamesDefaultNamesDeterministicAndStaysStable(t *testing.T) {
	srv, _ := newFakeLLM(t,
		llm.FakeResponse{Content: namingResponseJSON("AiEndpoint", "/ai-endpoint", []string{"q1"}, "IgnoredRow")},
	)
	dir, pcPath, mappingPath, configPath := writeSyntheticRun(t, srv.URL, syntheticMappingDeterministic)
	// runAINames writes audit artifacts under conversion_logs relative to cwd.
	t.Chdir(dir)
	if err := runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, pcPath}); err != nil {
		t.Fatalf("first runAINames: %v", err)
	}
	first, err := os.ReadFile(mappingPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(first)
	if !strings.Contains(text, `name: "AiEndpoint"`) || !strings.Contains(text, `route: "/ai-endpoint"`) {
		t.Fatalf("first run did not name endpoint:\n%s", text)
	}
	if !strings.Contains(text, `q1: {name: M1}   # ai-suggested`) {
		t.Fatalf("first run did not fill db pin or stripped AI row:\n%s", text)
	}
	if strings.Contains(text, "IgnoredRow") {
		t.Fatalf("default naming wrote AI row pin:\n%s", text)
	}
	if srv.RequestCount() != 1 {
		t.Fatalf("first run seam calls = %d, want 1", srv.RequestCount())
	}
	// Second run: every entry is ai-suggested → nothing to name, no writes.
	out, err := captureStdout(t, func() error {
		return runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, pcPath})
	})
	if err != nil {
		t.Fatalf("second runAINames: %v", err)
	}
	second, _ := os.ReadFile(mappingPath)
	if string(second) != text {
		t.Fatalf("second run changed mapping:\nfirst=%s\nsecond=%s", text, second)
	}
	if srv.RequestCount() != 1 {
		t.Fatalf("second run called seam (%d calls), want stable no-op", srv.RequestCount())
	}
	if !strings.Contains(out, "nothing to name") || !strings.Contains(out, "1/1") {
		t.Fatalf("second run output lacks stable metrics/nothing-to-name: %q", out)
	}
}

func TestRunAINamesAllDoesNotOverwriteAISuggestedButForceDoes(t *testing.T) {
	aiMapping := `service: syn
module: app/syn
endpoints:
  - condition: 1
    name: "AiEndpoint"   # ai-suggested — edit freely
    route: "/ai-endpoint" # ai-suggested — edit freely

dbMethods:
  q1: {name: AiPin}   # ai-suggested — edit freely
`
	srv, _ := newFakeLLM(t, llm.FakeResponse{Content: namingResponseJSON("ShouldNotAppear", "/nope", []string{"q1"}, "")})
	dir, pcPath, mappingPath, configPath := writeSyntheticRun(t, srv.URL, aiMapping)
	t.Chdir(dir)
	out, err := captureStdout(t, func() error {
		return runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, "-all", pcPath})
	})
	if err != nil {
		t.Fatalf("ainames -all: %v", err)
	}
	got, _ := os.ReadFile(mappingPath)
	if string(got) != aiMapping {
		t.Fatalf("-all changed ai-suggested mapping:\n%s", got)
	}
	if srv.RequestCount() != 0 {
		t.Fatalf("-all called seam %d times, want 0", srv.RequestCount())
	}
	if !strings.Contains(out, "nothing to name") {
		t.Fatalf("-all output = %q", out)
	}

	srv.Reset(llm.FakeResponse{Content: namingResponseJSON("ForcedName", "/forced", []string{"q1"}, "")})
	if err := runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, "-force", pcPath}); err != nil {
		t.Fatalf("ainames -force: %v", err)
	}
	forced, _ := os.ReadFile(mappingPath)
	if !strings.Contains(string(forced), `name: "ForcedName"`) || !strings.Contains(string(forced), `route: "/forced"`) {
		t.Fatalf("-force did not re-name endpoint:\n%s", forced)
	}
	if !strings.Contains(string(forced), `q1: {name: M1}   # ai-suggested`) {
		t.Fatalf("-force did not re-name db pin:\n%s", forced)
	}
}

func TestRunAINamesFillsMissingDBPinsForAiNamedEndpoint(t *testing.T) {
	mapping := `service: syn
module: app/syn
endpoints:
  - condition: 1
    name: "AiEndpoint"   # ai-suggested — edit freely
    route: "/ai-endpoint" # ai-suggested — edit freely

dbMethods:
  q1: {name: DraftPin}   # deterministic — edit freely
`
	srv, _ := newFakeLLM(t, llm.FakeResponse{Content: `{"dbMethods":[{"id":"q1","name":"GlobalNamedPin"}]}`})
	dir, pcPath, mappingPath, configPath := writeSyntheticRun(t, srv.URL, mapping)
	t.Chdir(dir)
	if err := runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, pcPath}); err != nil {
		t.Fatalf("ainames fill db pins: %v", err)
	}
	got, _ := os.ReadFile(mappingPath)
	text := string(got)
	if !strings.Contains(text, `name: "AiEndpoint"`) {
		t.Fatalf("ai endpoint name overwritten:\n%s", text)
	}
	if !strings.Contains(text, `q1: {name: GlobalNamedPin}   # ai-suggested`) {
		t.Fatalf("missing db pin not filled:\n%s", text)
	}
	if srv.RequestCount() != 1 {
		t.Fatalf("seam calls = %d, want 1 global db-method batch", srv.RequestCount())
	}
	prompt := promptText(t, srv.Requests[0])
	if !strings.Contains(prompt, "Shared database store method") || !strings.Contains(prompt, "q1") {
		t.Fatalf("global db prompt missing query: %s", prompt)
	}
}

func TestRunAINamesRowPinsFlagWritesValidatedRow(t *testing.T) {
	srv, _ := newFakeLLM(t, llm.FakeResponse{Content: namingResponseJSON("AiEndpoint", "/ai-endpoint", []string{"q1"}, "ProposedRow")})
	dir, pcPath, mappingPath, configPath := writeSyntheticRun(t, srv.URL, syntheticMappingDeterministic)
	t.Chdir(dir)
	if err := runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, "-row-pins", pcPath}); err != nil {
		t.Fatalf("ainames -row-pins: %v", err)
	}
	got, _ := os.ReadFile(mappingPath)
	if !strings.Contains(string(got), `q1: {name: M1, row: ProposedRow}   # ai-suggested`) {
		t.Fatalf("-row-pins did not write validated row pin:\n%s", got)
	}
	if _, err := loadPatchedMappingForTest(string(got)); err != nil {
		t.Fatalf("patched mapping invalid: %v", err)
	}
}

func TestRunAINamesDryRunFailureLeavesOriginalByteIdentical(t *testing.T) {
	mapping := `service: syn
module: app/syn
endpoints:
  - condition: 1
    name: "DraftName"   # deterministic — edit freely
    route: "/draft"     # deterministic — edit freely
  - condition: 99
    name: "BrokenRef"   # ai-suggested — edit freely
    route: "/broken"    # ai-suggested — edit freely

dbMethods:
  q1: {name: DraftPin}   # deterministic — edit freely
`
	original := []byte(mapping)
	srv, _ := newFakeLLM(t, llm.FakeResponse{Content: namingResponseJSON("AiEndpoint", "/ai-endpoint", []string{"q1"}, "")})
	dir, pcPath, mappingPath, configPath := writeSyntheticRun(t, srv.URL, mapping)
	t.Chdir(dir)
	err := runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, pcPath})
	if err == nil {
		t.Fatal("expected dry-run plan build failure for endpoint condition 99")
	}
	if !strings.Contains(err.Error(), "dry-run") || !strings.Contains(err.Error(), "original untouched") {
		t.Fatalf("dry-run error not clear: %v", err)
	}
	if !strings.Contains(err.Error(), "diff") {
		t.Fatalf("dry-run error lacks diff preview: %v", err)
	}
	after, readErr := os.ReadFile(mappingPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(after) != string(original) {
		t.Fatalf("failed dry-run modified mapping:\nwant=%s\ngot=%s", original, after)
	}
}

func TestRunAINamesFallbackProvenanceIsRetriedLater(t *testing.T) {
	// Endpoint naming fails (server errors) -> deterministic fallback must
	// keep deterministic provenance, not ai-suggested, so a later run retries.
	srv, _ := newFakeLLM(t, llm.FakeResponse{Status: 400})
	dir, pcPath, mappingPath, configPath := writeSyntheticRun(t, srv.URL, syntheticMappingDeterministic)
	t.Chdir(dir)
	if err := runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, pcPath}); err != nil {
		t.Fatalf("fallback runAINames: %v", err)
	}
	got, _ := os.ReadFile(mappingPath)
	text := string(got)
	if strings.Contains(text, "ai-suggested") {
		t.Fatalf("LLM fallback was patched as ai-suggested:\n%s", text)
	}
	if !strings.Contains(text, `name: "GetProductA"`) || !strings.Contains(text, "deterministic — edit freely (AI naming fallback)") {
		t.Fatalf("fallback deterministic name/marker missing:\n%s", text)
	}
	// Later run with a working model retries and upgrades the fallback.
	srv.Reset(llm.FakeResponse{Content: namingResponseJSON("AiEndpoint", "/ai-endpoint", []string{"q1"}, "")})
	if err := runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, pcPath}); err != nil {
		t.Fatalf("retry runAINames: %v", err)
	}
	got2, _ := os.ReadFile(mappingPath)
	text2 := string(got2)
	if !strings.Contains(text2, `name: "AiEndpoint"`) || !strings.Contains(text2, `route: "/ai-endpoint"`) || !strings.Contains(text2, `q1: {name: M1}   # ai-suggested`) {
		t.Fatalf("retry did not upgrade fallback endpoint/pin:\n%s", text2)
	}
}

func TestRunAINamesFillsMissingDBMethodForAISuggestedEndpoint(t *testing.T) {
	// q1 is referenced by the ai-named endpoint but absent from dbMethods;
	// the global pass must iterate the query universe and append the pin.
	mapping := `service: syn
module: app/syn
endpoints:
  - condition: 1
    name: "AiEndpoint"   # ai-suggested — edit freely
    route: "/ai-endpoint" # ai-suggested — edit freely
`
	srv, _ := newFakeLLM(t, llm.FakeResponse{Content: `{"dbMethods":[{"id":"q1","name":"GlobalNamedPin"}]}`})
	dir, pcPath, mappingPath, configPath := writeSyntheticRun(t, srv.URL, mapping)
	t.Chdir(dir)
	if err := runAINames(context.Background(), []string{"-mapping", mappingPath, "-config", configPath, pcPath}); err != nil {
		t.Fatalf("ainames missing db pin: %v", err)
	}
	got, _ := os.ReadFile(mappingPath)
	text := string(got)
	if !strings.Contains(text, `name: "AiEndpoint"`) {
		t.Fatalf("ai endpoint name overwritten:\n%s", text)
	}
	if !strings.Contains(text, `q1: {name: GlobalNamedPin}   # ai-suggested`) {
		t.Fatalf("missing dbMethods pin not appended:\n%s", text)
	}
	if srv.RequestCount() != 1 {
		t.Fatalf("seam calls = %d, want 1 global db-method batch", srv.RequestCount())
	}
	if prompt := promptText(t, srv.Requests[0]); !strings.Contains(prompt, "q1") {
		t.Fatalf("global db prompt missing q1: %s", prompt)
	}
	if _, err := loadPatchedMappingForTest(text); err != nil {
		t.Fatalf("patched mapping invalid: %v", err)
	}
}

func TestDropCollidingPreExistingRowPins(t *testing.T) {
	ids, byID := syntheticQueries(2)
	mapping := &plan.Mapping{
		Service: "syn",
		DBMethods: map[string]plan.MethodPin{
			ids[0]: {Name: "GetQ1", Row: "SharedRow"},
			ids[1]: {Name: "GetQ2", Row: "SharedRow"},
		},
	}
	raw := `service: syn
dbMethods:
  q1: {name: GetQ1, row: SharedRow}   # ai-suggested — edit freely
  q2: {name: GetQ2, row: SharedRow}   # deterministic — edit freely
`
	droppedRaw, dropped := dropCollidingRowPins(mapping, byID, raw, testLogger())
	if len(dropped) != 1 || dropped[0] != "q2" {
		t.Fatalf("dropped = %v, want [q2]", dropped)
	}
	if mapping.DBMethods["q1"].Row != "SharedRow" || mapping.DBMethods["q2"].Row != "" {
		t.Fatalf("mapping pins after drop: %+v", mapping.DBMethods)
	}
	if !strings.Contains(droppedRaw, `q1: {name: GetQ1, row: SharedRow}`) {
		t.Fatalf("first row pin should be kept:\n%s", droppedRaw)
	}
	if !strings.Contains(droppedRaw, `q2: {name: GetQ2}   # deterministic — edit freely`) {
		t.Fatalf("colliding row pin not removed cleanly:\n%s", droppedRaw)
	}
}
