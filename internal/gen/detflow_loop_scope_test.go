package gen

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/plan"
)

func synLoopScopeMapping(endpoint string) *plan.Mapping {
	return &plan.Mapping{
		Service: "loopscope",
		Module:  "app/loopscope",
		Endpoints: []plan.Endpoint{{
			Condition: 1,
			Name:      endpoint,
			Route:     "/loopscope/a",
		}},
	}
}

const synLoopScopeItemsSrc = `void SVC_LOOPITEM(TPSVCINFO *rqst) {
	long l_cnt;
	long i;
	char c_item[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEMS);
	if (l_cnt > 0) {
		for (i = 0; i < l_cnt; i++) {
			Fget32(ptr_fml_Ibuffer, FML_ITEMS, i, c_item, 0);
			if (strcmp(c_item, "A") == 0) {
				EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
			}
		}
		Fadd32(ptr_fml_Obuffer, FML_DONE_FLG, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestOccurrenceLoopScopeResolvesRepeatedFieldElement(t *testing.T) {
	svc, p := synDetService(t, synLoopScopeItemsSrc, synLoopScopeMapping("LoopItem"))
	model, err := svc.ModelFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(model, "Items []string") {
		t.Fatalf("fixture did not produce repeated request field:\n%s", model)
	}
	res, err := svc.DeterministicControllerRender("LoopItem", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "for i := 0; i < len(request.Items); i++ {") {
		t.Errorf("occurrence loop bound missing:\n%s", body)
	}
	if !strings.Contains(body, `if request.Items[i] == "A" {`) {
		t.Errorf("loop-scoped repeated field element predicate missing:\n%s", body)
	}
	if !strings.Contains(body, "c.store.UpdateTA(ctx") {
		t.Errorf("call inside loop-scoped branch missing:\n%s", body)
	}
	if strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("rendered loop scope reported an unrendered construct:\n%s", body)
	}
	if len(res.EmittedCalls) != 1 || len(res.OmittedCalls) != 0 {
		t.Errorf("emitted=%d omitted=%d, want 1/0:\n%s",
			len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
	again, err := svc.DeterministicControllerRender("LoopItem", p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Body != body {
		t.Errorf("rerun not byte-identical")
	}
}

func TestOccurrenceLoopScopeRefusesUnprovenRepeatedFieldPredicates(t *testing.T) {
	cases := []struct {
		name string
		src  string
		bad  []string
	}{
		{
			name: "different repeated field in same loop",
			src: `void SVC_LOOPMISM(TPSVCINFO *rqst) {
	long l_cnt;
	long l_cnt2;
	long i;
	char c_item[16];
	char c_other[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEMS);
	l_cnt2 = Foccur32(ptr_fml_Ibuffer, FML_OTHER);
	if (l_cnt > 0) {
		for (i = 0; i < l_cnt; i++) {
			Fget32(ptr_fml_Ibuffer, FML_ITEMS, i, c_item, 0);
			Fget32(ptr_fml_Ibuffer, FML_OTHER, i, c_other, 0);
			if (strcmp(c_other, "A") == 0) {
				EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
			}
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`,
			bad: []string{"request.Other[i]", `request.Other == "A"`},
		},
		{
			name: "same field mismatched occurrence index",
			src: `void SVC_LOOPIDX(TPSVCINFO *rqst) {
	long l_cnt;
	long i;
	char c_item[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEMS);
	if (l_cnt > 0) {
		for (i = 0; i < l_cnt; i++) {
			Fget32(ptr_fml_Ibuffer, FML_ITEMS, 0, c_item, 0);
			if (strcmp(c_item, "A") == 0) {
				EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
			}
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`,
			bad: []string{"request.Items[i]", "request.Items[0]", `request.Items == "A"`},
		},
		{
			name: "literal bound loop",
			src: `void SVC_LOOPLIT(TPSVCINFO *rqst) {
	long l_cnt;
	long i;
	char c_item[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEMS);
	if (l_cnt > 0) {
		for (i = 0; i < 3; i++) {
			Fget32(ptr_fml_Ibuffer, FML_ITEMS, i, c_item, 0);
			if (strcmp(c_item, "A") == 0) {
				EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
			}
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`,
			bad: []string{"request.Items[i]", "request.Items[0]", `request.Items == "A"`},
		},
		{
			name: "host read before loop",
			src: `void SVC_LOOPPRE(TPSVCINFO *rqst) {
	long l_cnt;
	long i;
	char c_item[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEMS);
	if (l_cnt > 0) {
		Fget32(ptr_fml_Ibuffer, FML_ITEMS, 0, c_item, 0);
		for (i = 0; i < l_cnt; i++) {
			if (strcmp(c_item, "A") == 0) {
				EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
			}
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`,
			bad: []string{"request.Items[i]", "request.Items[0]", `request.Items == "A"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, p := synDetService(t, tc.src, synLoopScopeMapping("LoopRefuse"))
			model, err := svc.ModelFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(model, "Items []string") {
				t.Fatalf("fixture did not produce repeated request field:\n%s", model)
			}
			res, err := svc.DeterministicControllerRender("LoopRefuse", p)
			if err != nil {
				t.Fatal(err)
			}
			body := res.Body
			for _, bad := range tc.bad {
				if strings.Contains(body, bad) {
					t.Errorf("unproven repeated field predicate emitted %q:\n%s", bad, body)
				}
			}
			if !strings.Contains(body, ControlFlowNotRendered+":") || !strings.Contains(body, "branch at line") {
				t.Errorf("refused predicate lacks a branch gap:\n%s", body)
			}
			if !strings.Contains(body, CallNotRenderedMark+": store call c.store.UpdateTA at line") {
				t.Errorf("guarded call not accounted as omitted:\n%s", body)
			}
			if len(res.EmittedCalls) != 0 || len(res.OmittedCalls) != 1 {
				t.Errorf("emitted=%d omitted=%d, want 0/1:\n%s",
					len(res.EmittedCalls), len(res.OmittedCalls), body)
			}
			if err := parseMethodBody(body); err != nil {
				t.Errorf("body does not parse: %v\n%s", err, body)
			}
			assertDetTODOClassified(t, body)
		})
	}
}

const synLoopScopeNestedSrc = `void SVC_LOOPNEST(TPSVCINFO *rqst) {
	long l_cnt;
	long l_cnt2;
	long i;
	long j;
	char c_item[16];
	char c_other[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEMS);
	l_cnt2 = Foccur32(ptr_fml_Ibuffer, FML_OTHER);
	if (l_cnt > 0) {
		for (i = 0; i < l_cnt; i++) {
			Fget32(ptr_fml_Ibuffer, FML_ITEMS, i, c_item, 0);
			for (j = 0; j < l_cnt2; j++) {
				Fget32(ptr_fml_Ibuffer, FML_OTHER, j, c_other, 0);
				if (strcmp(c_other, "B") == 0) {
					EXEC SQL UPDATE T_B SET V = 2 WHERE ID = 2;
				}
			}
			if (strcmp(c_item, "A") == 0) {
				EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
			}
			if (strcmp(c_other, "B") == 0) {
				EXEC SQL UPDATE T_C SET V = 3 WHERE ID = 3;
			}
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestOccurrenceLoopScopesNestedRestore(t *testing.T) {
	svc, p := synDetService(t, synLoopScopeNestedSrc, synLoopScopeMapping("LoopNest"))
	model, err := svc.ModelFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(model, "Items []string") || !strings.Contains(model, "Other []string") {
		t.Fatalf("fixture did not produce both repeated request fields:\n%s", model)
	}
	res, err := svc.DeterministicControllerRender("LoopNest", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "for i := 0; i < len(request.Items); i++ {") {
		t.Errorf("outer loop bound missing:\n%s", body)
	}
	if !strings.Contains(body, "for j := 0; j < len(request.Other); j++ {") {
		t.Errorf("inner loop bound missing:\n%s", body)
	}
	if !strings.Contains(body, `if request.Other[j] == "B" {`) {
		t.Errorf("inner loop-scoped predicate missing:\n%s", body)
	}
	if !strings.Contains(body, `if request.Items[i] == "A" {`) {
		t.Errorf("outer scope was not restored after inner loop:\n%s", body)
	}
	if strings.Contains(body, `request.Other[j] == "B" &&`) {
		t.Errorf("unexpected merged predicate:\n%s", body)
	}
	if strings.Count(body, "request.Other[") != 1 {
		t.Errorf("inner loop scope leaked into outer sibling:\n%s", body)
	}
	if !strings.Contains(body, "c.store.UpdateTB(ctx") || !strings.Contains(body, "c.store.UpdateTA(ctx") {
		t.Errorf("scoped calls missing:\n%s", body)
	}
	if strings.Contains(body, "c.store.UpdateTC(ctx") {
		t.Errorf("outer sibling call under unproven predicate was emitted:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark+": store call c.store.UpdateTC at line") {
		t.Errorf("outer sibling call not accounted as omitted:\n%s", body)
	}
	if len(res.EmittedCalls) != 2 || len(res.OmittedCalls) != 1 {
		t.Errorf("emitted=%d omitted=%d, want 2/1:\n%s",
			len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
	again, err := svc.DeterministicControllerRender("LoopNest", p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Body != body {
		t.Errorf("rerun not byte-identical")
	}
}
