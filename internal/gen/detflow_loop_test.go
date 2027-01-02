package gen

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/walkreport"
)

func assertDetTODOClassified(t *testing.T, body string) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if i := strings.Index(line, "tuxconv:TODO"); i >= 0 {
			if code := walkreport.Classify(strings.TrimSpace(line[i+len("tuxconv:TODO"):])); code == walkreport.ReasonUnclassified {
				t.Errorf("unclassified TODO: %s", line)
			}
		}
	}
}

const synForLiteralSrc = `void SVC_FORLIT(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		for (i = 0; i < 3; i++) {
			EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE X = 1;
		}
		Fadd32(ptr_fml_Obuffer, FML_PRODUCT_B, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestCForLiteralLoopRendersCallInside(t *testing.T) {
	m := &plan.Mapping{Service: "forlit", Module: "app/forlit",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "ForLit", Route: "/forlit/a"}}}
	svc, p := synDetService(t, synForLiteralSrc, m)
	res, err := svc.DeterministicControllerRender("ForLit", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "for i := 0; i < 3; i++ {") {
		t.Errorf("literal for loop was not rendered:\n%s", body)
	}
	call := "c.store.GetTA(ctx)"
	if !strings.Contains(body, call) {
		t.Errorf("store call inside literal for loop missing:\n%s", body)
	}
	loopIdx := strings.Index(body, "for i := 0; i < 3; i++ {")
	callIdx := strings.Index(body, call)
	closeIdx := strings.Index(body, "\n\t}\n")
	if loopIdx < 0 || callIdx < loopIdx || (closeIdx >= 0 && callIdx > loopIdx+len("for i := 0; i < 3; i++ {\n")+200) {
		t.Errorf("store call not inside rendered loop (loop=%d call=%d):\n%s", loopIdx, callIdx, body)
	}
	if len(res.OmittedCalls) != 0 || len(res.EmittedCalls) != 1 {
		t.Errorf("emitted=%d omitted=%d, want 1/0:\n%s", len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	if strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("literal for loop reported unrendered:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
	again, err := svc.DeterministicControllerRender("ForLit", p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Body != body {
		t.Errorf("rerun not byte-identical")
	}
}

func synForUnparseableSrc(header string) string {
	return `void SVC_FORBAD(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	long l_count;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		for (` + header + `) {
			EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE X = 1;
		}
		Fadd32(ptr_fml_Obuffer, FML_PRODUCT_B, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`
}

func TestCForUnparseableLoopRecordsGapAndOmitsCall(t *testing.T) {
	cases := []struct {
		name   string
		header string
	}{
		{name: "unknown bound", header: "i = 0; i < l_count; i++"},
		{name: "unsupported step", header: "i = 0; i < 3; i += 2"},
		{name: "opaque bound call", header: "i = 0; i < Fsizeof32(ptr_fml_Ibuffer); i++"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &plan.Mapping{Service: "forbad", Module: "app/forbad",
				Endpoints: []plan.Endpoint{{Condition: 1, Name: "ForBad", Route: "/forbad/a"}}}
			svc, p := synDetService(t, synForUnparseableSrc(tc.header), m)
			res, err := svc.DeterministicControllerRender("ForBad", p)
			if err != nil {
				t.Fatal(err)
			}
			body := res.Body
			if !strings.Contains(body, ControlFlowNotRendered+":") || !strings.Contains(body, "loop at line") {
				t.Errorf("unparseable for loop lacks control-flow gap:\n%s", body)
			}
			if !strings.Contains(body, CallNotRenderedMark+": store call c.store.GetTA at line") {
				t.Errorf("omitted callback not accounted:\n%s", body)
			}
			if strings.Contains(body, "c.store.GetTA(ctx") {
				t.Errorf("call inside unrenderable loop was hoisted:\n%s", body)
			}
			if len(res.EmittedCalls) != 0 || len(res.OmittedCalls) != 1 {
				t.Errorf("emitted=%d omitted=%d, want 0/1:\n%s", len(res.EmittedCalls), len(res.OmittedCalls), body)
			}
			if err := parseMethodBody(body); err != nil {
				t.Errorf("body does not parse: %v\n%s", err, body)
			}
			assertDetTODOClassified(t, body)
			again, err := svc.DeterministicControllerRender("ForBad", p)
			if err != nil {
				t.Fatal(err)
			}
			if again.Body != body {
				t.Errorf("rerun not byte-identical")
			}
		})
	}
}

const synForOccurrenceSrc = `void SVC_FOROCC(TPSVCINFO *rqst) {
	long l_cnt;
	long i;
	char c_item[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEM_CD);
	if (l_cnt > 0) {
		for (i = 0; i < l_cnt; i++) {
			Fget32(ptr_fml_Ibuffer, FML_ITEM_CD, i, c_item, 0);
			EXEC SQL UPDATE T_A SET V = :c_item WHERE ID = 1;
		}
		Fadd32(ptr_fml_Obuffer, FML_DONE_FLG, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestCForOccurrenceLoopRendersRequestLenBound(t *testing.T) {
	m := &plan.Mapping{Service: "forocc", Module: "app/forocc",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "ForOcc", Route: "/forocc/a"}}}
	svc, p := synDetService(t, synForOccurrenceSrc, m)
	res, err := svc.DeterministicControllerRender("ForOcc", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "for i := 0; i < len(request.ItemCd); i++ {") {
		t.Errorf("occurrence loop did not render with request slice length bound:\n%s", body)
	}
	if !strings.Contains(body, "c.store.UpdateTA(ctx, tx") {
		t.Errorf("store call inside occurrence loop missing:\n%s", body)
	}
	if strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("occurrence loop reported unrendered:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
	again, err := svc.DeterministicControllerRender("ForOcc", p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Body != body {
		t.Errorf("rerun not byte-identical")
	}
}

const synForOccurrenceGapSrc = `void SVC_FOROCCGAP(TPSVCINFO *rqst) {
	long l_cnt;
	long i;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEM_CD);
	if (l_cnt > 0) {
		for (i = 0; i < l_cnt; i++) {
			EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE X = 1;
		}
		Fadd32(ptr_fml_Obuffer, FML_DONE_FLG, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestCForOccurrenceLoopUnresolvedBoundRecordsGap(t *testing.T) {
	m := &plan.Mapping{Service: "foroccgap", Module: "app/foroccgap",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "ForOccGap", Route: "/foroccgap/a"}}}
	svc, p := synDetService(t, synForOccurrenceGapSrc, m)
	res, err := svc.DeterministicControllerRender("ForOccGap", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, ControlFlowNotRendered+":") || !strings.Contains(body, "loop at line") {
		t.Errorf("unresolved occurrence loop lacks control-flow gap:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark+": store call c.store.GetTA at line") {
		t.Errorf("omitted occurrence-loop call not accounted:\n%s", body)
	}
	if strings.Contains(body, "c.store.GetTA(ctx") {
		t.Errorf("call inside unresolved occurrence loop was hoisted:\n%s", body)
	}
	if strings.Contains(body, "len(request.") {
		t.Errorf("unresolved occurrence bound invented a request slice length:\n%s", body)
	}
	if len(res.EmittedCalls) != 0 || len(res.OmittedCalls) != 1 {
		t.Errorf("emitted=%d omitted=%d, want 0/1:\n%s", len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
}

const synForDirectOccurrenceSrc = `void SVC_FORDIRECT(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	char c_item[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		for (i = 0; i < Foccur32(ptr_fml_Ibuffer, FML_ITEM_CD); i++) {
			Fget32(ptr_fml_Ibuffer, FML_ITEM_CD, i, c_item, 0);
			EXEC SQL UPDATE T_A SET V = :c_item WHERE ID = 1;
		}
		Fadd32(ptr_fml_Obuffer, FML_DONE_FLG, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestHintOccDecodeDoesNotDropPlannedCall(t *testing.T) {
	m := &plan.Mapping{Service: "fordirect", Module: "app/fordirect",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "ForDirect", Route: "/fordirect/a"}}}
	svc, p := synDetService(t, synForDirectOccurrenceSrc, m)
	tree := svc.treeFor()
	if tree == nil {
		t.Fatal("fixture produced no flow tree")
	}
	loopLine := 0
	for _, h := range flow.Match(tree) {
		if h.Kind == flow.HintOccDecode {
			loopLine = h.Line
		}
	}
	if loopLine == 0 {
		t.Fatal("fixture did not expose HintOccDecode")
	}
	res, err := svc.DeterministicControllerRender("ForDirect", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "for i := 0; i < len(request.ItemCd); i++ {") {
		t.Errorf("occurrence loop carrying a planned call was not rendered:\n%s", body)
	}
	if !strings.Contains(body, "c.store.UpdateTA(ctx, tx") || len(res.EmittedCalls) != 1 {
		t.Errorf("planned call inside occurrence loop was dropped (emitted=%d omitted=%d):\n%s",
			len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
}

const synHintedRequestGuardSrc = `void SVC_HINTBR(TPSVCINFO *rqst) {
	char c_mode;
	char c_id[12];
	char c_err_msg[64];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		if (Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0) == -1) {
			Fadd32(ptr_fml_Ibuffer, FML_ERR_MSG, c_err_msg, 0);
			EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
			tpreturn(TPFAIL, 0L, ptr_fml_Ibuffer, 0L, 0);
		}
		Fadd32(ptr_fml_Obuffer, FML_DONE_FLG, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestHintedBranchNeverDropsPlannedCall(t *testing.T) {
	m := &plan.Mapping{Service: "hintbr", Module: "app/hintbr",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "HintBr", Route: "/hintbr/a"}}}
	svc, p := synDetService(t, synHintedRequestGuardSrc, m)
	tree := svc.treeFor()
	if tree == nil {
		t.Fatal("fixture produced no flow tree")
	}
	hintLine := 0
	for _, h := range flow.Match(tree) {
		if h.Kind == flow.HintRequestGuard {
			hintLine = h.Line
		}
	}
	if hintLine == 0 {
		t.Fatal("fixture did not expose HintRequestGuard")
	}
	res, err := svc.DeterministicControllerRender("HintBr", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, ControlFlowNotRendered+":") || !strings.Contains(body, "branch at line") {
		t.Errorf("hinted branch carrying a planned call recorded no gap:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark+": store call c.store.UpdateTA at line") {
		t.Errorf("hinted branch's planned call not accounted as omitted:\n%s", body)
	}
	if strings.Contains(body, "c.store.UpdateTA(ctx") {
		t.Errorf("call from hinted branch was hoisted:\n%s", body)
	}
	if len(res.EmittedCalls) != 0 || len(res.OmittedCalls) != 1 {
		t.Errorf("emitted=%d omitted=%d, want 0/1:\n%s", len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
}

const synHintedErrLoopSrc = `void SVC_HINTLOOP(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	long i_err[4];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		for (i = 0; i < 4; i++) {
			if (i_err[i] == -1) {
				Fadd32(ptr_fml_Ibuffer, FML_ERR_MSG, c_err_msg, 0);
				EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
			}
		}
		Fadd32(ptr_fml_Obuffer, FML_DONE_FLG, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestHintedErrLoopNeverDropsPlannedCall(t *testing.T) {
	m := &plan.Mapping{Service: "hintloop", Module: "app/hintloop",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "HintLoop", Route: "/hintloop/a"}}}
	svc, p := synDetService(t, synHintedErrLoopSrc, m)
	tree := svc.treeFor()
	if tree == nil {
		t.Fatal("fixture produced no flow tree")
	}
	loopLine := 0
	for _, h := range flow.Match(tree) {
		if h.Kind == flow.HintErrOpLoop {
			loopLine = h.Line
		}
	}
	if loopLine == 0 {
		t.Fatal("fixture did not expose HintErrOpLoop")
	}
	res, err := svc.DeterministicControllerRender("HintLoop", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, ControlFlowNotRendered+":") {
		t.Errorf("hinted err loop carrying a planned call recorded no gap:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark+": store call c.store.UpdateTA at line") {
		t.Errorf("hinted err loop's planned call not accounted as omitted:\n%s", body)
	}
	if strings.Contains(body, "c.store.UpdateTA(ctx") {
		t.Errorf("call from hinted err loop was hoisted:\n%s", body)
	}
	if len(res.EmittedCalls) != 0 || len(res.OmittedCalls) != 1 {
		t.Errorf("emitted=%d omitted=%d, want 0/1:\n%s", len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
}

const synOuterBusinessLoopSrc = `void SVC_OUTER(TPSVCINFO *rqst) {
	char c_mode;
	char c_flag;
	long i;
	long i_err[4];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	Fget32(ptr_fml_Ibuffer, FML_FLAG_FLG, 0, &c_flag, 0);
	if (c_mode == 'A') {
		for (i = 0; i < 3; i++) {
			if (c_flag == 'A') {
				EXEC SQL UPDATE T_B SET V = 2 WHERE ID = 2;
				if (i_err[i] == -1) {
					EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
				}
			}
		}
		Fadd32(ptr_fml_Obuffer, FML_DONE_FLG, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestOuterBusinessLoopWithDeepErrBranchNotElided(t *testing.T) {
	m := &plan.Mapping{Service: "outer", Module: "app/outer",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "Outer", Route: "/outer/a"}}}
	svc, p := synDetService(t, synOuterBusinessLoopSrc, m)
	tree := svc.treeFor()
	if tree == nil {
		t.Fatal("fixture produced no flow tree")
	}
	for _, h := range flow.Match(tree) {
		if h.Kind == flow.HintErrOpLoop {
			t.Errorf("outer business loop at line %d misclassified with HintErrOpLoop", h.Line)
		}
	}
	res, err := svc.DeterministicControllerRender("Outer", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "for i := 0; i < 3; i++ {") {
		t.Errorf("outer business loop was elided instead of rendered:\n%s", body)
	}
	if !strings.Contains(body, `if request.FlagFlg == "A"`) {
		t.Errorf("business branch inside loop not rendered:\n%s", body)
	}
	if !strings.Contains(body, ControlFlowNotRendered+":") || !strings.Contains(body, "branch at line") {
		t.Errorf("deep err-index branch gap missing:\n%s", body)
	}
	if !strings.Contains(body, "c.store.UpdateTB(ctx") {
		t.Errorf("business call inside outer loop was not emitted in place:\n%s", body)
	}
	if strings.Contains(body, "c.store.UpdateTA(ctx") {
		t.Errorf("deep guarded call was hoisted:\n%s", body)
	}
	if len(res.EmittedCalls) != 1 || len(res.OmittedCalls) != 1 {
		t.Errorf("emitted=%d omitted=%d, want 1/1:\n%s", len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
}

const synFnForLoopSrc = `void SVC_FORFN(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	i_ret = fn_forloop(c_id);
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}

int fn_forloop(char *c_id)
{
	long i;
	EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE ID = :c_id;
	for (i = 0; i < 3; i++) {
		EXEC SQL UPDATE T_A SET V = :sql_a WHERE ID = :c_id;
	}
	EXEC SQL DELETE FROM T_B WHERE ID = :c_id;
	return 0;
}
`

func TestFnHelperCForLoopRenderedAndAccounted(t *testing.T) {
	svc, p := synDetService(t, synFnForLoopSrc, &plan.Mapping{Service: "forfn", Module: "app/forfn"})
	var h *plan.FnHelper
	for i := range p.FnHelpers {
		if p.FnHelpers[i].Name == "fn_forloop" {
			h = &p.FnHelpers[i]
		}
	}
	if h == nil {
		t.Fatal("fn_forloop not exposed as a plan helper")
	}
	res, err := svc.DeterministicFnHelperRender(h.GoName, p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "for i := 0; i < 3; i++ {") {
		t.Errorf("fn helper literal for loop not rendered:\n%s", body)
	}
	if !strings.Contains(body, "UpdateTA(ctx") {
		t.Errorf("fn helper update inside loop missing:\n%s", body)
	}
	if strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("rendered for loop reported as unrendered:\n%s", body)
	}
	if err := synParseFnHelper(body); err != nil {
		t.Errorf("fn helper body does not parse: %v\n%s", err, body)
	}
	if len(res.OmittedCalls) != 0 || len(res.EmittedCalls) != len(res.PlannedCalls) {
		t.Errorf("calls not partitioned (planned=%d emitted=%d omitted=%d):\n%s",
			len(res.PlannedCalls), len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	assertDetTODOClassified(t, body)
	again, err := svc.DeterministicFnHelperRender(h.GoName, p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Body != body {
		t.Errorf("fn helper rerun not byte-identical")
	}
}

const synFnHintedLoopSrc = `void SVC_FNHINT(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	i_ret = fn_hintloop(c_id);
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}

int fn_hintloop(char *c_id)
{
	long i;
	long i_err[4];
	for (i = 0; i < 4; i++) {
		if (i_err[i] == -1) {
			EXEC SQL UPDATE T_A SET V = 1 WHERE ID = 1;
		}
		EXEC SQL DELETE FROM T_B WHERE ID = :c_id;
	}
	return 0;
}
`

func TestFnHelperHintedLoopWithPlannedCallNotElided(t *testing.T) {
	svc, p := synDetService(t, synFnHintedLoopSrc, &plan.Mapping{Service: "fnhint", Module: "app/fnhint"})
	var h *plan.FnHelper
	for i := range p.FnHelpers {
		if p.FnHelpers[i].Name == "fn_hintloop" {
			h = &p.FnHelpers[i]
		}
	}
	if h == nil {
		t.Fatal("fn_hintloop not exposed as a plan helper")
	}
	res, err := svc.DeterministicFnHelperRender(h.GoName, p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "for i := 0; i < 4; i++ {") {
		t.Errorf("hinted loop carrying planned calls was elided:\n%s", body)
	}
	if !strings.Contains(body, "DeleteTB(ctx") {
		t.Errorf("planned call inside hinted loop was dropped:\n%s", body)
	}
	if strings.Contains(body, "UpdateTA(ctx") {
		t.Errorf("guarded call inside inner err branch was hoisted:\n%s", body)
	}
	if !strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("unrenderable inner branch lacks gap:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark) {
		t.Errorf("omitted guarded call not accounted:\n%s", body)
	}
	if err := synParseFnHelper(body); err != nil {
		t.Errorf("fn helper body does not parse: %v\n%s", err, body)
	}
	if len(res.EmittedCalls)+len(res.OmittedCalls) != len(res.PlannedCalls) {
		t.Errorf("calls not partitioned (planned=%d emitted=%d omitted=%d):\n%s",
			len(res.PlannedCalls), len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	assertDetTODOClassified(t, body)
}

func synForHeaderSrc(header string) string {
	return `void SVC_FORHDR(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		for (` + header + `) {
			EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE X = 1;
		}
		Fadd32(ptr_fml_Obuffer, FML_PRODUCT_B, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`
}

func TestCForAlternateCountedHeadersRender(t *testing.T) {
	cases := []struct {
		name   string
		header string
		want   string
	}{
		{name: "spaced", header: "i = 0; i <= 2; i += 1", want: "for i := 0; i <= 2; i++ {"},
		{name: "compact", header: "i=0;i<2;i++", want: "for i := 0; i < 2; i++ {"},
		{name: "prefix inc", header: "i = 0; i < 2; ++i", want: "for i := 0; i < 2; i++ {"},
		{name: "assign step", header: "i = 0; i < 2; i = i + 1", want: "for i := 0; i < 2; i++ {"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &plan.Mapping{Service: "forhdr", Module: "app/forhdr",
				Endpoints: []plan.Endpoint{{Condition: 1, Name: "ForHdr", Route: "/forhdr/a"}}}
			svc, p := synDetService(t, synForHeaderSrc(tc.header), m)
			res, err := svc.DeterministicControllerRender("ForHdr", p)
			if err != nil {
				t.Fatal(err)
			}
			body := res.Body
			if !strings.Contains(body, tc.want) {
				t.Errorf("header %q did not render as %q:\n%s", tc.header, tc.want, body)
			}
			if !strings.Contains(body, "c.store.GetTA(ctx)") || len(res.EmittedCalls) != 1 {
				t.Errorf("call inside loop missing (emitted=%d omitted=%d):\n%s",
					len(res.EmittedCalls), len(res.OmittedCalls), body)
			}
			if err := parseMethodBody(body); err != nil {
				t.Errorf("body does not parse: %v\n%s", err, body)
			}
			assertDetTODOClassified(t, body)
		})
	}
}

func TestCForInfiniteLoopRendersCallInside(t *testing.T) {
	m := &plan.Mapping{Service: "forever", Module: "app/forever",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "ForEver", Route: "/forever/a"}}}
	svc, p := synDetService(t, synForHeaderSrc(";;"), m)
	res, err := svc.DeterministicControllerRender("ForEver", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "for {\n") {
		t.Errorf("empty-header for loop was not rendered as bare for:\n%s", body)
	}
	if !strings.Contains(body, "c.store.GetTA(ctx)") || len(res.EmittedCalls) != 1 {
		t.Errorf("call inside empty-header loop missing (emitted=%d omitted=%d):\n%s",
			len(res.EmittedCalls), len(res.OmittedCalls), body)
	}
	if strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("empty-header loop reported unrendered:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("body does not parse: %v\n%s", err, body)
	}
	assertDetTODOClassified(t, body)
	again, err := svc.DeterministicControllerRender("ForEver", p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Body != body {
		t.Errorf("rerun not byte-identical")
	}
}

const synElseAfterStandaloneIfSrc = `void SVC_ELSE_CHAIN(TPSVCINFO *rqst) {
	char c_mode;
	char c_kind;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	Fget32(ptr_fml_Ibuffer, FML_KIND_FLG, 0, &c_kind, 0);
	if (c_mode == 'A') {
		if (c_kind == 'X') {
			EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE K = 1;
		}
		if (c_kind == 'Y') {
			userlog("no store work in this arm");
		} else {
			EXEC SQL SELECT C INTO :sql_c FROM T_C WHERE K = 1;
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestElseChainStartsAtItsOwningIfNotEarlierSibling(t *testing.T) {
	m := &plan.Mapping{Service: "elsechain", Module: "app/elsechain",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "ElseChain", Route: "/else/chain"}}}
	svc, p := synDetService(t, synElseAfterStandaloneIfSrc, m)
	body, err := svc.DeterministicControllerBody("ElseChain", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "GetTA(") || !strings.Contains(body, "GetTC(") {
		t.Errorf("if/else arms after an unrelated standalone if were not rendered:\n%s", body)
	}
	if strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("else arm reported unrendered:\n%s", body)
	}
	// The else condition must negate only its own if guard, not the earlier
	// unrelated request check.
	if strings.Contains(body, `!(request.KindFlg == "X")`) {
		t.Errorf("unrelated preceding if leaked into else condition:\n%s", body)
	}
	if !strings.Contains(body, `!(request.KindFlg == "Y")`) {
		t.Errorf("else condition does not synthesize its own if guard:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("else-chain body does not parse: %v\n%s", err, body)
	}
}

func TestFetchCaptureUsesNamedCursorNotFirstOverlappingQuery(t *testing.T) {
	n := &flow.Node{
		Kind: flow.KindLoop, Sub: "while", Line: 1, EndLine: 20,
		QueryIDs: []string{"q_other", "cur_rows"},
		Children: []*flow.Node{
			{Kind: flow.KindSQL, Sub: "SELECT", Text: "SELECT A INTO :x FROM T"},
			{Kind: flow.KindSQL, Sub: "FETCH", Text: "FETCH :cur_rows INTO :x"},
		},
	}
	r := &detFlowRenderer{
		s: &Service{Main: &ir.File{Queries: []*ir.Query{
			{ID: "q_other", StartLine: 2},
			{ID: "cur_rows", CursorName: "cur_rows"},
		}}},
		captureByQID: map[string]string{"q_other": "innerRead", "cur_rows": "rows"},
	}
	if got := r.fetchCapture(n); got != "rows" {
		t.Errorf("fetchCapture = %q, want cursor capture rows (not first overlapping query)", got)
	}
	// Two variants of one cursor with different captures are ambiguous: never
	// range over an arbitrary one.
	r.captureByQID["cur_rows_2"] = "otherRows"
	r.s.Main.Queries = append(r.s.Main.Queries, &ir.Query{ID: "cur_rows_2", CursorName: "cur_rows"})
	if got := r.fetchCapture(n); got != "" {
		t.Errorf("ambiguous multi-variant cursor capture = %q, want empty gap", got)
	}
}
