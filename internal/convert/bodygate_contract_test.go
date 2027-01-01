package convert

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/plan"
)

func hasNote(errs []string, sub string) bool {
	for _, e := range errs {
		if strings.Contains(e, sub) {
			return true
		}
	}
	return false
}

func TestPlaceholderAndPanicGatesRejectMarkers(t *testing.T) {
	body := "x := 1\n// tuxconv:TODO map this\n_ = x\n"
	if errs := placeholderMarkerErrs(body); !hasNote(errs, "[placeholder]") {
		t.Errorf("TODO marker not rejected: %v", errs)
	}
	if errs := placeholderMarkerErrs("x := 1\n_ = x\n"); len(errs) != 0 {
		t.Errorf("clean body rejected: %v", errs)
	}
	if errs := panicErrs("panic(\"not implemented\")"); !hasNote(errs, "[panic]") {
		t.Errorf("panic not rejected: %v", errs)
	}
	if errs := panicErrs("x := 1\n_ = x\n"); len(errs) != 0 {
		t.Errorf("panic-free body rejected: %v", errs)
	}
}

func TestSwallowedErrorGate(t *testing.T) {
	recv := "c.store."
	cases := []struct {
		name string
		body string
	}{
		{"blank-err", "err = s.store.Update(ctx, tx, a)\n_ = err\n"},
		{"blank-store-results", "_, _ = s.store.GetA(ctx, id)\n"},
		{"bare-store-call", "s.store.Update(ctx, tx, a)\n"},
	}
	for _, tc := range cases {
		if errs := swallowedErrorErrs(tc.body, recv); !hasNote(errs, "[swallowed-error]") {
			t.Errorf("%s: swallowed error not rejected: %v", tc.name, errs)
		}
	}
	ok := "rows, err := s.store.GetA(ctx, id)\nif err != nil {\n\treturn nil, err\n}\n_ = rows\n"
	if errs := swallowedErrorErrs(ok, recv); len(errs) != 0 {
		t.Errorf("valid error handling rejected: %v", errs)
	}
}

func TestIgnoredParamGate(t *testing.T) {
	params := []plan.FnParam{{Name: "cName", Type: "string"}, {Name: "b", Type: "int"}}
	body := "func fnCalc(cName string, b int) int {\n\treturn len(cName)\n}"
	errs := ignoredParamErrs(body, params)
	if !hasNote(errs, "[ignored-param]") || !strings.Contains(strings.Join(errs, "\n"), "b") {
		t.Errorf("ignored param not rejected: %v", errs)
	}
	ok := "func fnCalc(cName string, b int) int {\n\tif b > 0 {\n\t\treturn len(cName) + b\n\t}\n\treturn len(cName)\n}"
	if errs := ignoredParamErrs(ok, params); len(errs) != 0 {
		t.Errorf("used params rejected: %v", errs)
	}
}

func TestNoOpAndConstantReturnGate(t *testing.T) {
	if errs := noOpConstantErrs("func fnCalc(a int) int { return -1 }", true); !hasNote(errs, "[constant-return]") {
		t.Errorf("constant return not rejected: %v", errs)
	}
	if errs := noOpConstantErrs("func fnCalc(a int) int {}", true); !hasNote(errs, "[noop]") {
		t.Errorf("empty body not rejected: %v", errs)
	}
	if errs := noOpConstantErrs("func fnCalc(a int) int { return a * 2 }", true); len(errs) != 0 {
		t.Errorf("real logic body rejected: %v", errs)
	}
}

func TestEmptyAndUnconditionalBranchGate(t *testing.T) {
	if errs := emptyBranchErrs("if request.Flag == \"Y\" {\n}\n"); !hasNote(errs, "[empty-branch]") {
		t.Errorf("empty if not rejected: %v", errs)
	}
	if errs := emptyBranchErrs("if request.Flag != \"\" {\n\tx++\n} else {\n}\n"); !hasNote(errs, "[empty-branch]") {
		t.Errorf("empty else not rejected: %v", errs)
	}
	if errs := emptyBranchErrs("if true {\n\treturn nil, err\n}\n"); !hasNote(errs, "[unconditional-branch]") {
		t.Errorf("unconditional branch not rejected: %v", errs)
	}
}

func TestResponseCompletenessGate(t *testing.T) {
	body := "row, err := s.store.GetA(ctx, id)\n_ = row\nreturn data, err\n"
	errs := responseCompletenessErrs(body, []string{"Name", "Code"})
	if len(errs) < 2 || !hasNote(errs, "Name") || !hasNote(errs, "Code") {
		t.Errorf("missing response fields not reported: %v", errs)
	}
	constBody := "data = append(data, &models.Resp{Name: row.Name.String, Code: \"\"})\nreturn data, err\n"
	errs = responseCompletenessErrs(constBody, []string{"Name", "Code"})
	if !hasNote(errs, "Code") || !hasNote(errs, "constant") {
		t.Errorf("constant response field not rejected: %v", errs)
	}
	ok := "data = append(data, &models.Resp{Name: row.Name.String, Code: row.Code.String})\nreturn data, err\n"
	if errs := responseCompletenessErrs(ok, []string{"Name", "Code"}); len(errs) != 0 {
		t.Errorf("shaped response rejected: %v", errs)
	}
}

func TestContractParityErrs(t *testing.T) {
	body := "if request.Flag == \"Y\" {\n\treturn nil, errors.New(\"S99001\")\n}\nreturn data, err\n"
	errs := contractParityErrs("", body, []string{"S99001", "S99002"}, []string{`request.Flag == "Y"`}, []string{"Name"})
	if !hasNote(errs, "S99002") || !hasNote(errs, "[error-parity]") {
		t.Errorf("missing error code not reported: %v", errs)
	}
	if !hasNote(errs, "[response-completeness]") || !hasNote(errs, "Name") {
		t.Errorf("missing response field not reported: %v", errs)
	}
	errs = contractParityErrs("", body, []string{"S99001"}, []string{`request.Other == "N"`}, nil)
	if !hasNote(errs, "[guard-parity]") || !hasNote(errs, "request.Other") {
		t.Errorf("missing guard not reported: %v", errs)
	}
	// View-extracted presence guard (FNOTPRES fallback rewrite shape).
	view := "if request.Flag == \"\" {\n\tflag = \"Y\"\n}\n"
	bodyNoGuard := "flag := \"Y\"\n_ = flag\nreturn data, err\n"
	errs = contractParityErrs(view, bodyNoGuard, nil, nil, nil)
	if !hasNote(errs, "[guard-parity]") {
		t.Errorf("view-extracted FNOTPRES guard not enforced: %v", errs)
	}
	okBody := "if request.Flag == \"\" {\n\tflag = \"Y\"\n}\nif request.Flag == \"Y\" {\n\treturn nil, errors.New(\"S99001\")\n}\ndata = append(data, &models.Resp{Name: row.Name.String})\nreturn data, err\n"
	if errs := contractParityErrs(view, okBody, []string{"S99001"}, []string{`request.Flag == "Y"`}, []string{"Name"}); len(errs) != 0 {
		t.Errorf("valid parity body rejected: %v", errs)
	}
}

func TestDynamicSelectorGate(t *testing.T) {
	contract := SelectorContract{
		Selector:    "request.Mode",
		RequireLoop: true,
		Variants: []SelectorVariantContract{
			{Name: "A", Guard: `request.Mode == "A"`, Method: "GetA", Fields: []string{"ColA"}, MultiRow: true},
			{Name: "B", Guard: `request.Mode == "B"`, Method: "GetB", Fields: []string{"ColB"}, MultiRow: true},
		},
	}
	valid := `var rows []*models.Row
var err error
switch request.Mode {
case "A":
	rows, err = s.store.GetA(ctx, request.Id)
	if err != nil {
		return nil, err
	}
case "B":
	rows, err = s.store.GetB(ctx, request.Id)
	if err != nil {
		return nil, err
	}
}
for _, row := range rows {
	_ = row.ColA
	_ = row.ColB
}
return data, err
`
	if errs := dynamicSelectorErrs(valid, contract); len(errs) != 0 {
		t.Errorf("valid selector body rejected: %v", errs)
	}
	hoisted := `rowsA, err := s.store.GetA(ctx, request.Id)
if err != nil {
	return nil, err
}
rowsB, err2 := s.store.GetB(ctx, request.Id)
_ = err2
for _, row := range rowsA {
	_ = row.ColA
	_ = row.ColB
}
_ = rowsB
return data, err
`
	errs := dynamicSelectorErrs(hoisted, contract)
	if !hasNote(errs, "[selector]") {
		t.Errorf("hoisted variants not rejected: %v", errs)
	}
	if !hasNote(errs, "never tested") && !hasNote(errs, "unconditionally") && !hasNote(errs, "not selected") {
		t.Errorf("hoisting notes missing explicit cause: %v", errs)
	}
	// Guard token present in some unrelated condition is not the guard.
	anyIf := `var rows []*models.Row
if request.Mode != "" {
	rows, err = s.store.GetA(ctx, request.Id)
	if err != nil {
		return nil, err
	}
	rows, err = s.store.GetB(ctx, request.Id)
	if err != nil {
		return nil, err
	}
}
for _, row := range rows {
	_ = row.ColA
	_ = row.ColB
}
return data, err
`
	if errs := dynamicSelectorErrs(anyIf, contract); !hasNote(errs, "unconditionally") && !hasNote(errs, "outside its guard") {
		t.Errorf("guards hoisted under any-if not rejected: %v", errs)
	}
	// Else/default arm must be explicit, not unconditional.
	defContract := SelectorContract{
		Selector:    "request.Mode",
		RequireLoop: true,
		Variants: []SelectorVariantContract{
			{Name: "A", Guard: `request.Mode == "A"`, Method: "GetA", Fields: []string{"ColA"}, MultiRow: true},
			{Name: "C", RawGuard: "else", Default: true, Method: "GetC", Fields: []string{"ColC"}, MultiRow: true},
		},
	}
	validDefault := `var rows []*models.Row
switch request.Mode {
case "A":
	rows, err = s.store.GetA(ctx, request.Id)
default:
	rows, err = s.store.GetC(ctx, request.Id)
}
for _, row := range rows {
	_ = row.ColA
	_ = row.ColC
}
return data, err
`
	if errs := dynamicSelectorErrs(validDefault, defContract); len(errs) != 0 {
		t.Errorf("valid default-arm selector body rejected: %v", errs)
	}
	unconditionalDefault := `var rows []*models.Row
switch request.Mode {
case "A":
	rows, err = s.store.GetA(ctx, request.Id)
}
rows, err = s.store.GetC(ctx, request.Id)
for _, row := range rows {
	_ = row.ColA
	_ = row.ColC
}
return data, err
`
	if errs := dynamicSelectorErrs(unconditionalDefault, defContract); !hasNote(errs, "default/else arm") {
		t.Errorf("unconditional default variant not rejected: %v", errs)
	}
	noLoop := `switch request.Mode {
case "A":
	rows, err = s.store.GetA(ctx, request.Id)
	if err != nil {
		return nil, err
	}
case "B":
	rows, err = s.store.GetB(ctx, request.Id)
	if err != nil {
		return nil, err
	}
}
_ = rows
_ = ColA
_ = ColB
return data, err
`
	if errs := dynamicSelectorErrs(noLoop, contract); !hasNote(errs, "iterate fetched rows") {
		t.Errorf("missing row iterator not rejected: %v", errs)
	}
	missingB := `var rows []*models.Row
switch request.Mode {
case "A":
	rows, err = s.store.GetA(ctx, request.Id)
	if err != nil {
		return nil, err
	}
}
for _, row := range rows {
	_ = row.ColA
	_ = row.ColB
}
return data, err
`
	errs = dynamicSelectorErrs(missingB, contract)
	if !hasNote(errs, "never called") || !hasNote(errs, "not selected") {
		t.Errorf("missing variant not reported: %v", errs)
	}
	// Unresolved method variant is an explicit failure, never silently dropped.
	unresolved := contract
	unresolved.Variants = append([]SelectorVariantContract{}, contract.Variants...)
	unresolved.Variants = append(unresolved.Variants, SelectorVariantContract{Name: "D", RawGuard: "c_other == 'D'", Unresolved: true})
	if errs := dynamicSelectorErrs(valid, unresolved); !hasNote(errs, "no resolved store method") && !hasNote(errs, "not a normalized Go request predicate") {
		t.Errorf("unresolved selector variant not reported: %v", errs)
	}
}

func TestUnexpectedCallGate(t *testing.T) {
	body := "rows, err := s.store.Invented(ctx, id)\nif err != nil {\n\treturn nil, err\n}\n_ = rows\n"
	errs := unexpectedCallErrs(body, map[string]bool{"GetA": true}, nil)
	if !hasNote(errs, "[undeclared-call]") || !hasNote(errs, "Invented") {
		t.Errorf("invented store call not rejected: %v", errs)
	}
	ok := "rows, err := s.store.GetA(ctx, id)\nif err != nil {\n\treturn nil, err\n}\n_ = rows\n"
	if errs := unexpectedCallErrs(ok, map[string]bool{"GetA": true}, nil); len(errs) != 0 {
		t.Errorf("allowed store call rejected: %v", errs)
	}
}

func TestStubSynthGateTypedSignedAndBodyGates(t *testing.T) {
	ev := stubEvidence{
		fn:         "fn_calc",
		goName:     "fnCalc",
		params:     []plan.FnParam{{Name: "cName", Type: "string"}},
		returnType: "int",
		typed:      true,
		signature:  "func fnCalc(cName string) int",
	}
	valid := "func fnCalc(cName string) int {\n\tif cName == \"\" {\n\t\treturn -1\n\t}\n\treturn len(cName)\n}"
	if errs := stubSynthGateTyped(valid, ev); len(errs) != 0 {
		t.Errorf("valid synthesized body rejected: %v", errs)
	}
	badSig := "func fnCalc(name string) int {\n\treturn len(name)\n}"
	if errs := stubSynthGateTyped(badSig, ev); !hasNote(errs, "[signature]") {
		t.Errorf("signature mismatch not rejected: %v", errs)
	}
	todo := "func fnCalc(cName string) int {\n\t// tuxconv:TODO implement\n\treturn len(cName)\n}"
	if errs := stubSynthGateTyped(todo, ev); !hasNote(errs, "[placeholder]") {
		t.Errorf("TODO body not rejected: %v", errs)
	}
	constRet := "func fnCalc(cName string) int {\n\treturn -1\n}"
	if errs := stubSynthGateTyped(constRet, ev); !hasNote(errs, "[constant-return]") {
		t.Errorf("constant return not rejected: %v", errs)
	}
	panicBody := "func fnCalc(cName string) int {\n\tif len(cName) == 0 {\n\t\tpanic(\"bad\")\n\t}\n\treturn len(cName)\n}"
	if errs := stubSynthGateTyped(panicBody, ev); !hasNote(errs, "[panic]") {
		t.Errorf("panic not rejected: %v", errs)
	}
	ev2 := ev
	ev2.params = []plan.FnParam{{Name: "cName", Type: "string"}, {Name: "b", Type: "int"}}
	ev2.signature = "func fnCalc(cName string, b int) int"
	ignored := "func fnCalc(cName string, b int) int {\n\tif cName == \"\" {\n\t\treturn -1\n\t}\n\treturn len(cName)\n}"
	if errs := stubSynthGateTyped(ignored, ev2); !hasNote(errs, "[ignored-param]") {
		t.Errorf("ignored param not rejected: %v", errs)
	}
	swallowed := "func fnCalc(cName string) int {\n\tvar err error\n\terr = errors.New(\"x\")\n\t_ = err\n\treturn len(cName)\n}"
	if errs := stubSynthGateTyped(swallowed, ev); !hasNote(errs, "[swallowed-error]") {
		t.Errorf("swallowed error not rejected: %v", errs)
	}
}

func TestWriteStubEntriesTypedNotVariadic(t *testing.T) {
	var sb strings.Builder
	writeStubEntries(&sb, []plan.Stub{{
		Fn: "fn_calc", GoName: "fnCalc", Typed: true, Return: "int",
		Params:    []plan.FnParam{{Name: "cName", Type: "string"}},
		Signature: "func fnCalc(cName string) int",
		Kind:      plan.StubKindPure,
	}})
	out := sb.String()
	if !strings.Contains(out, "func fnCalc(cName string) int") {
		t.Errorf("typed signature missing from stub entry: %s", out)
	}
	if strings.Contains(out, "...any") || strings.Contains(out, "args ...") {
		t.Errorf("stub entry still claims variadic: %s", out)
	}
	if !strings.Contains(out, "typed seam") {
		t.Errorf("stub entry does not identify typed seam: %s", out)
	}
}

func TestWriteDeterministicBaselineHook(t *testing.T) {
	method := "func (c *sampleController) Op(ctx context.Context, request *models.OpRequest) (data []*models.OpResponse, err error) {\n\t// tuxconv:TODO fill\n\treturn data, err\n}"
	var sb strings.Builder
	if !writeDeterministicBaseline(&sb, method) {
		t.Fatal("deterministic baseline hook wrote nothing")
	}
	if !strings.Contains(sb.String(), "Deterministic baseline") {
		t.Errorf("baseline section missing: %s", sb.String())
	}
	if got := appendDeterministicBaseline("BASE", method); !strings.HasPrefix(got, "BASE") || !strings.Contains(got, "Deterministic baseline") {
		t.Errorf("appendDeterministicBaseline did not append section")
	}
}

func TestErrorCodeParitySemanticNotCommentsOrInertStrings(t *testing.T) {
	commentOnly := "// legacy S99001 path simplified\nreturn data, err\n"
	if errs := contractParityErrs("", commentOnly, []string{"S99001"}, nil, nil); !hasNote(errs, "[error-parity]") {
		t.Errorf("comment-only legacy code accepted: %v", errs)
	}
	inertString := "msg := \"S99001\"\n_ = msg\nreturn data, err\n"
	if errs := contractParityErrs("", inertString, []string{"S99001"}, nil, nil); !hasNote(errs, "[error-parity]") {
		t.Errorf("inert string legacy code accepted: %v", errs)
	}
	noCode := "data = append(data, &models.Resp{Name: row.Name.String})\nreturn data, err\n"
	if errs := contractParityErrs("", noCode, []string{"S99001"}, nil, nil); !hasNote(errs, "[error-parity]") {
		t.Errorf("body without legacy code accepted: %v", errs)
	}
	okErrorsNew := "if request.Flag == \"Y\" {\n\treturn nil, errors.New(\"S99001: failed\")\n}\nreturn data, err\n"
	if errs := contractParityErrs("", okErrorsNew, []string{"S99001"}, []string{`request.Flag == "Y"`}, nil); len(errs) != 0 {
		t.Errorf("errors.New legacy code rejected: %v", errs)
	}
	okErrorf := "if request.Flag == \"Y\" {\n\treturn nil, fmt.Errorf(\"S99001: %s\", request.Id)\n}\nreturn data, err\n"
	if errs := contractParityErrs("", okErrorf, []string{"S99001"}, []string{`request.Flag == "Y"`}, nil); len(errs) != 0 {
		t.Errorf("fmt.Errorf legacy code rejected: %v", errs)
	}
	okMsgVar := "msg := \"\"\nif request.Flag == \"Y\" {\n\tmsg = \"failed S99001\"\n\treturn nil, errors.New(msg)\n}\nreturn data, err\n"
	if errs := contractParityErrs("", okMsgVar, []string{"S99001"}, []string{`request.Flag == "Y"`}, nil); len(errs) != 0 {
		t.Errorf("error-message variable legacy code rejected: %v", errs)
	}
	okErrField := "resp.ErrMsg = \"S99001\"\nreturn data, errors.New(resp.ErrMsg)\n"
	if errs := contractParityErrs("", okErrField, []string{"S99001"}, nil, nil); len(errs) != 0 {
		t.Errorf("error-field legacy code rejected: %v", errs)
	}
}

func TestGuardParityRequiresConditionPredicateNotRead(t *testing.T) {
	// Read without any condition guard.
	readOnly := "flag := request.Flag\n_ = flag\nreturn data, err\n"
	if errs := contractParityErrs("", readOnly, nil, []string{"request.Flag"}, nil); !hasNote(errs, "[guard-parity]") {
		t.Errorf("field read without guard accepted: %v", errs)
	}
	// An unrelated if whose body merely reads the field must not satisfy it.
	anyIf := "if request.Other == \"Y\" {\n\t_ = request.Flag\n}\nreturn data, err\n"
	if errs := contractParityErrs("", anyIf, nil, []string{"request.Flag"}, nil); !hasNote(errs, "[guard-parity]") {
		t.Errorf("read inside unrelated if accepted: %v", errs)
	}
	// Presence/FNOTPRES-style condition on the field satisfies a field guard.
	guarded := "if request.Flag == \"\" {\n\tflag := \"Y\"\n\t_ = flag\n}\nreturn data, err\n"
	if errs := contractParityErrs("", guarded, nil, []string{"request.Flag"}, nil); len(errs) != 0 {
		t.Errorf("field guard condition rejected: %v", errs)
	}
	// Expression guard must structurally match a condition, not merely
	// contain the same tokens/identifiers.
	exprGuard := `request.Flag == "Y"`
	if errs := contractParityErrs("", guarded, nil, []string{exprGuard}, nil); !hasNote(errs, "[guard-parity]") {
		t.Errorf("unrelated field condition satisfied expression guard: %v", errs)
	}
	exprOK := "if request.Flag == \"Y\" {\n\treturn nil, errors.New(\"S99001\")\n}\nreturn data, err\n"
	if errs := contractParityErrs("", exprOK, nil, []string{exprGuard}, nil); len(errs) != 0 {
		t.Errorf("matching expression guard rejected: %v", errs)
	}
	// Switch dispatch is a real predicate match.
	switchOK := "switch request.Flag {\ncase \"Y\":\n\treturn nil, errors.New(\"S99001\")\n}\nreturn data, err\n"
	if errs := contractParityErrs("", switchOK, nil, []string{exprGuard}, nil); len(errs) != 0 {
		t.Errorf("switch predicate guard rejected: %v", errs)
	}
	// tokenInText must not split qualified selectors or match substrings.
	if tokenInText("request.FlagExtra", "request.Flag") {
		t.Errorf("tokenInText matched qualified token as substring")
	}
	if tokenInText("other.Flag == \"Y\"", "request.Flag") {
		t.Errorf("tokenInText split qualified token on '.'")
	}
	if !tokenInText("if request.Flag == \"Y\"", "request.Flag") {
		t.Errorf("tokenInText missed exact qualified token")
	}
}

func TestNoOpConstantBypassesRejected(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"const-var-return", "func fnCalc(p int) int {\n\tx := 0\n\treturn x\n}"},
		{"blank-param-noop", "func fnCalc(p int) int {\n\t_ = p\n\treturn -1\n}"},
		{"branch-const-returns", "func fnCalc(cond bool) int {\n\tif cond {\n\t\treturn 1\n\t}\n\treturn 2\n}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := noOpConstantErrs(tc.body, true)
			if !hasNote(errs, "[constant-return]") && !hasNote(errs, "[noop]") {
				t.Errorf("%s: trivial body accepted: %v", tc.name, errs)
			}
		})
	}
	realWork := "func fnCalc(p int, cond bool) int {\n\tif cond {\n\t\treturn p * 2\n\t}\n\treturn p + 1\n}"
	if errs := noOpConstantErrs(realWork, true); len(errs) != 0 {
		t.Errorf("real implementation rejected: %v", errs)
	}
}

func TestResponseCompletenessStrengthened(t *testing.T) {
	// Local variable with same name as field is not response shaping.
	local := "Name := \"x\"\n_ = Name\nreturn data, err\n"
	if errs := responseCompletenessErrs(local, []string{"Name"}); !hasNote(errs, "never assigned") {
		t.Errorf("bare local satisfied response field: %v", errs)
	}
	// Unrelated struct literal is not response shaping.
	other := "o := &Other{Name: row.Name.String}\n_ = o\nreturn data, err\n"
	if errs := responseCompletenessErrs(other, []string{"Name"}); !hasNote(errs, "never assigned") {
		t.Errorf("unrelated composite literal satisfied response field: %v", errs)
	}
	// Constant assignment to a response selector is rejected.
	constAssign := "resp := &models.Resp{}\nresp.Code = \"\"\nreturn data, err\n"
	if errs := responseCompletenessErrs(constAssign, []string{"Code"}); !hasNote(errs, "constant") {
		t.Errorf("constant selector assignment accepted: %v", errs)
	}
	constVar := "resp := &models.Resp{}\nz := \"\"\nresp.Code = z\nreturn data, err\n"
	if errs := responseCompletenessErrs(constVar, []string{"Code"}); !hasNote(errs, "constant") {
		t.Errorf("const-var selector assignment accepted: %v", errs)
	}
	// Field shaped only on one branch of an explicit if/else is incomplete.
	oneBranch := "if request.Flag == \"Y\" {\n\tresp := &models.Resp{}\n\tresp.Name = row.Name.String\n\t_ = resp\n} else {\n\t_ = row\n}\nreturn data, err\n"
	if errs := responseCompletenessErrs(oneBranch, []string{"Name"}); !hasNote(errs, "only on one branch") {
		t.Errorf("one-branch shaping accepted: %v", errs)
	}
	bothBranches := "if request.Flag == \"Y\" {\n\tresp := &models.Resp{}\n\tresp.Name = row.Name.String\n\t_ = resp\n} else {\n\tresp := &models.Resp{}\n\tresp.Name = row.Other.String\n\t_ = resp\n}\nreturn data, err\n"
	if errs := responseCompletenessErrs(bothBranches, []string{"Name"}); len(errs) != 0 {
		t.Errorf("both-branch shaping rejected: %v", errs)
	}
	errBranch := "if request.Flag == \"Y\" {\n\tresp := &models.Resp{}\n\tresp.Name = row.Name.String\n\t_ = resp\n} else {\n\treturn nil, errors.New(\"bad\")\n}\nreturn data, err\n"
	if errs := responseCompletenessErrs(errBranch, []string{"Name"}); len(errs) != 0 {
		t.Errorf("terminating alternate branch rejected: %v", errs)
	}
}

func TestIgnoredParamOptionalAndBlankPseudoUse(t *testing.T) {
	params := []plan.FnParam{{Name: "cName", Type: "string"}, {Name: "b", Type: "int"}}
	blankUse := "func fnCalc(cName string, b int) int {\n\t_ = b\n\treturn len(cName)\n}"
	if errs := ignoredParamErrs(blankUse, params); !hasNote(errs, "[ignored-param]") {
		t.Errorf("`_ = b` pseudo-use accepted: %v", errs)
	}
	optional := map[string]bool{"b": true}
	if errs := ignoredParamErrsWithOptions(blankUse, params, optional); len(errs) != 0 {
		t.Errorf("optional param rejected: %v", errs)
	}
	// Optional param absent from a non-fixed signature is not reported.
	omitted := "func fnCalc(cName string) int {\n\treturn len(cName)\n}"
	if errs := ignoredParamErrsWithOptions(omitted, params, optional); len(errs) != 0 {
		t.Errorf("omitted optional param rejected: %v", errs)
	}
	// A declared non-optional param omitted from params slice still caught.
	extra := "func fnCalc(cName string, extra int) int {\n\treturn len(cName)\n}"
	if errs := ignoredParamErrsWithOptions(extra, params, nil); !hasNote(errs, "[ignored-param]") || !hasNote(errs, "extra") {
		t.Errorf("declared extra unused param not caught: %v", errs)
	}
}

func TestControllerSQLStringGate(t *testing.T) {
	bad := "q := \"SELECT * FROM T_SAMPLE WHERE ID = ?\"\n_ = q\nreturn data, err\n"
	if errs := controllerSQLErrs(bad); !hasNote(errs, "[sql]") {
		t.Errorf("SQL string literal accepted: %v", errs)
	}
	msg := "msg := \"select an option from the list\"\n_ = msg\nreturn data, err\n"
	if errs := controllerSQLErrs(msg); len(errs) != 0 {
		t.Errorf("ordinary message rejected as SQL: %v", errs)
	}
	comment := "// SELECT * FROM T_SAMPLE\nreturn data, err\n"
	if errs := controllerSQLErrs(comment); len(errs) != 0 {
		t.Errorf("comment with SQL rejected: %v", errs)
	}
}

func TestStubSynthGateRejectsExtraDeclarations(t *testing.T) {
	ev := stubEvidence{
		fn: "fn_calc", goName: "fnCalc",
		params:     []plan.FnParam{{Name: "cName", Type: "string"}},
		returnType: "int", typed: true, signature: "func fnCalc(cName string) int",
	}
	extraFunc := "func fnCalc(cName string) int {\n\tif cName == \"\" {\n\t\treturn -1\n\t}\n\treturn len(cName)\n}\n\nfunc sneaky() int {\n\tpanic(\"boom\")\n}"
	if errs := stubSynthGateTyped(extraFunc, ev); !hasNote(errs, "[signature]") {
		t.Errorf("extra top-level func accepted: %v", errs)
	}
	extraType := "func fnCalc(cName string) int {\n\tif cName == \"\" {\n\t\treturn -1\n\t}\n\treturn len(cName)\n}\n\ntype helperType struct{}"
	if errs := stubSynthGateTyped(extraType, ev); !hasNote(errs, "[signature]") {
		t.Errorf("extra top-level type accepted: %v", errs)
	}
	wrongName := "func other(cName string) int {\n\tif cName == \"\" {\n\t\treturn -1\n\t}\n\treturn len(cName)\n}"
	if errs := stubSynthGateTyped(wrongName, ev); !hasNote(errs, "[signature]") {
		t.Errorf("wrong function name accepted: %v", errs)
	}
}
