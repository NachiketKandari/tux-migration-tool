package convert

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
)

const prodSelectorSrc = `void PICK_ENTRY(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		EXEC SQL EXECUTE BEGIN OPEN :cur_pick FOR SELECT ITEM_A, ITEM_B INTO :h_a, :h_b FROM T_PICK_A WHERE K = :h_key; END; END-EXEC;
	} else if (c_mode == 'B') {
		EXEC SQL EXECUTE BEGIN OPEN :cur_pick FOR SELECT ITEM_C INTO :h_c FROM T_PICK_B WHERE K = :h_key; END; END-EXEC;
	} else {
		EXEC SQL EXECUTE BEGIN OPEN :cur_pick FOR SELECT ITEM_D INTO :h_d FROM T_PICK_C WHERE K = :h_key; END; END-EXEC;
	}
	for (i = 0; i < 10; i++) {
		EXEC SQL FETCH :cur_pick INTO :h_a, :h_b;
		if (sqlca.sqlcode != 0) break;
		Fadd32(ptr_fml_Obuffer, FML_ITEM, &h_a, 0);
	}
	EXEC SQL CLOSE :cur_pick;
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestBuildSelectorContractsProductionShaped(t *testing.T) {
	f, err := ir.ExtractSourceOpts([]byte(prodSelectorSrc), "synthetic.pc", ir.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := flow.TreeFor(prodSelectorSrc, f)
	if err != nil {
		t.Fatal(err)
	}
	variants := flow.CursorVariants(nil, tree, f)
	if len(variants) != 3 {
		t.Fatalf("got %d cursor variants, want 3: %+v", len(variants), variants)
	}
	// Synthetic condition carries the host-var → request-field derivation the
	// production condition has for the dispatch flag.
	f.Conditions = append(f.Conditions, ir.Condition{
		Index:     99,
		Kind:      "branch",
		Expr:      "c_mode == 'A'",
		StartLine: 1,
		EndLine:   len(strings.Split(prodSelectorSrc, "\n")),
		FmlOps: []ir.FmlOp{{
			Kind: ir.FmlGet, Field: "FML_MODE_FLG", Target: "c_mode",
		}},
	})
	m := &plan.Mapping{
		Service:   "pick",
		Module:    "app/pick",
		Endpoints: []plan.Endpoint{{Condition: 99, Name: "Pick", Route: "/pick"}},
	}
	p := &plan.Plan{Service: "pick", Module: "app/pick", Mapping: m}
	calls := map[string]budget.DBCall{}
	names := []string{"GetA", "GetB", "GetC"}
	for i, v := range variants {
		calls[v.QueryID] = budget.DBCall{Receiver: "c.store", Name: names[i], CtxName: "c"}
	}
	svc, err := gen.NewService(gen.Options{Plan: p, Main: f, Source: prodSelectorSrc})
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{Plan: p, Main: f, Source: prodSelectorSrc}
	facts, gate := buildSelectorContracts(opts, svc, "Pick", calls, variants)
	if gate == nil || len(facts) == 0 {
		t.Fatalf("production selector builder returned no contract: facts=%+v gate=%+v", facts, gate)
	}
	if gate.Selector != "request.ModeFlg" {
		t.Errorf("selector = %q, want request.ModeFlg", gate.Selector)
	}
	if len(gate.Variants) != 3 {
		t.Fatalf("gate variants = %+v, want 3 (unresolved variants must not be dropped)", gate.Variants)
	}
	if gate.Variants[0].Guard != `request.ModeFlg == "A"` || gate.Variants[0].RawGuard != "c_mode == 'A'" || gate.Variants[0].Method != "GetA" {
		t.Errorf("variant A not normalized: %+v", gate.Variants[0])
	}
	if gate.Variants[1].Guard != `request.ModeFlg == "B"` || gate.Variants[1].Method != "GetB" {
		t.Errorf("variant B not normalized: %+v", gate.Variants[1])
	}
	if !gate.Variants[2].Default || gate.Variants[2].RawGuard != "else" || gate.Variants[2].Method != "GetC" {
		t.Errorf("else arm not explicit default: %+v", gate.Variants[2])
	}
	if len(facts[0].Variants) != 3 || facts[0].Variants[2].Default != true {
		t.Errorf("selector facts missing variants/default: %+v", facts[0])
	}
	// The production-shaped contract accepts a guarded switch body and
	// rejects an unconditional/hoisted one.
	valid := `var rows []*models.PickRow
switch request.ModeFlg {
case "A":
	rows, err = c.store.GetA(ctx, request.Key)
case "B":
	rows, err = c.store.GetB(ctx, request.Key)
default:
	rows, err = c.store.GetC(ctx, request.Key)
}
for _, row := range rows {
	use(row.ColA)
	use(row.ColB)
	use(row.ColC)
	use(row.ColD)
}
return data, err
`
	// Fields are populated from the flow/row-shape derivation; ensure the
	// body can pass when an empty field list is supplied, then verify the
	// hoisted body is rejected under the real contract.
	gated := *gate
	gated.Variants = append([]SelectorVariantContract(nil), gate.Variants...)
	for i := range gated.Variants {
		gated.Variants[i].Fields = nil
	}
	if errs := dynamicSelectorErrs(valid, gated); len(errs) != 0 {
		t.Errorf("valid production-shaped selector body rejected: %v", errs)
	}
	hoisted := `var rows []*models.PickRow
rows, err = c.store.GetA(ctx, request.Key)
rows, err = c.store.GetB(ctx, request.Key)
rows, err = c.store.GetC(ctx, request.Key)
for _, row := range rows {
	use(row.ColA)
	use(row.ColB)
	use(row.ColC)
	use(row.ColD)
}
return data, err
`
	errs := dynamicSelectorErrs(hoisted, gated)
	if len(errs) == 0 {
		t.Errorf("unconditional/hoisted production selector body passed the gate")
	}
	if !hasNote(errs, "[selector]") {
		t.Errorf("hoisted notes lack [selector] category: %v", errs)
	}
}

func TestBuildSelectorContractsUnresolvedMethodExplicit(t *testing.T) {
	f, err := ir.ExtractSourceOpts([]byte(prodSelectorSrc), "synthetic.pc", ir.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := flow.TreeFor(prodSelectorSrc, f)
	if err != nil {
		t.Fatal(err)
	}
	variants := flow.CursorVariants(nil, tree, f)
	f.Conditions = append(f.Conditions, ir.Condition{
		Index: 99, Kind: "branch", StartLine: 1, EndLine: 1,
		FmlOps: []ir.FmlOp{{Kind: ir.FmlGet, Field: "FML_MODE_FLG", Target: "c_mode"}},
	})
	m := &plan.Mapping{Service: "pick", Module: "app/pick",
		Endpoints: []plan.Endpoint{{Condition: 99, Name: "Pick", Route: "/pick"}}}
	p := &plan.Plan{Service: "pick", Module: "app/pick", Mapping: m}
	// Only one method resolved; the other variants must still enter the gate
	// explicitly as unresolved.
	calls := map[string]budget.DBCall{variants[0].QueryID: {Receiver: "c.store", Name: "GetA", CtxName: "c"}}
	svc, err := gen.NewService(gen.Options{Plan: p, Main: f, Source: prodSelectorSrc})
	if err != nil {
		t.Fatal(err)
	}
	_, gate := buildSelectorContracts(Options{Plan: p, Main: f, Source: prodSelectorSrc}, svc, "Pick", calls, variants)
	if gate == nil || len(gate.Variants) != 3 {
		t.Fatalf("unresolved variants dropped from contract: %+v", gate)
	}
	unresolved := 0
	for _, v := range gate.Variants {
		if v.Method == "" {
			unresolved++
		}
	}
	if unresolved != 2 {
		t.Fatalf("unresolved variants = %d, want 2: %+v", unresolved, gate.Variants)
	}
	errs := dynamicSelectorErrs("switch request.ModeFlg { case \"A\": c.store.GetA(ctx, request.Key) }\nfor _, row := range rows { _ = row }\nreturn data, err\n", *gate)
	if !hasNote(errs, "no resolved store method") {
		t.Errorf("unresolved selector variants not reported explicitly: %v", errs)
	}
}
