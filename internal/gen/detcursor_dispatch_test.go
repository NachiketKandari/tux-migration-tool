package gen

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/plan"
)

func synCursorDispatchSrc(guardVar string) string {
	return `void SVC_CURDISP(TPSVCINFO *rqst) {
	char c_id[12];
	char c_mode;
	char ` + guardVar + `;
	long i;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_id[0] != 0) {
		if (` + guardVar + ` == 'A') {
			EXEC SQL EXECUTE BEGIN OPEN :cur_items FOR SELECT ITEM_A INTO :h_a FROM T_SYN_A WHERE K = :c_id; END; END-EXEC;
		} else if (` + guardVar + ` == 'B') {
			EXEC SQL EXECUTE BEGIN OPEN :cur_items FOR SELECT ITEM_B INTO :h_b FROM T_SYN_B WHERE K = :c_id; END; END-EXEC;
		} else {
			EXEC SQL EXECUTE BEGIN OPEN :cur_items FOR SELECT ITEM_C INTO :h_c FROM T_SYN_C WHERE K = :c_id; END; END-EXEC;
		}
		for (i = 0; i < 10; i++) {
			EXEC SQL FETCH :cur_items INTO :h_a;
			if (sqlca.sqlcode != 0) break;
			Fadd32(ptr_fml_Obuffer, FML_ITEM, &h_a, 0);
		}
		EXEC SQL CLOSE :cur_items;
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`
}

func TestDeterministicCursorVariantsEmitGuardedDispatch(t *testing.T) {
	m := &plan.Mapping{Service: "curdisp", Module: "app/curdisp",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "CurDisp", Route: "/cur/disp"}}}
	svc, p := synDetService(t, synCursorDispatchSrc("c_mode"), m)
	res, err := svc.DeterministicControllerRender("CurDisp", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, `if request.ModeFlg == "A"`) {
		t.Errorf("dispatch missing mapped if guard for variant A:\n%s", body)
	}
	if !strings.Contains(body, `} else if request.ModeFlg == "B"`) {
		t.Errorf("dispatch missing mapped else-if guard for variant B:\n%s", body)
	}
	if !strings.Contains(body, "} else {") {
		t.Errorf("dispatch missing else branch for default variant:\n%s", body)
	}
	if strings.Contains(body, "cursor dispatch") && strings.Contains(body, "cannot be mapped") {
		t.Errorf("mappable guards were reported unresolved:\n%s", body)
	}
	// Exactly three variant calls, each inside its branch (not hoisted).
	if got := strings.Count(body, "c.store."); got != 3 {
		t.Errorf("store call count=%d, want 3 variant calls:\n%s", got, body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("cursor dispatch body does not parse: %v\n%s", err, body)
	}
	// Deterministic rerun.
	again, err := svc.DeterministicControllerRender("CurDisp", p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Body != body {
		t.Errorf("cursor dispatch rerun not byte-identical")
	}
}

func TestDeterministicCursorVariantsUnmappableGuardEmitsIfElseTODO(t *testing.T) {
	m := &plan.Mapping{Service: "curdispu", Module: "app/curdispu",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "CurDispU", Route: "/cur/dispu"}}}
	svc, p := synDetService(t, synCursorDispatchSrc("c_flag"), m)
	res, err := svc.DeterministicControllerRender("CurDispU", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "R-CONTROL-FLOW-NOT-RENDERED: cursor dispatch") {
		t.Errorf("unmapped cursor guards lack explicit TODO:\n%s", body)
	}
	if !strings.Contains(body, "if false {") || !strings.Contains(body, "} else if false {") {
		t.Errorf("unmapped cursor dispatch did not emit an if/else branch structure:\n%s", body)
	}
	calls := 0
	for _, line := range strings.Split(body, "\n") {
		tr := strings.TrimSpace(line)
		if strings.HasPrefix(tr, "//") {
			continue
		}
		if strings.Contains(tr, "c.store.") {
			calls++
			if !strings.HasPrefix(line, "\t") {
				t.Errorf("unmapped cursor variant call is not inside a branch (%q):\n%s", line, body)
			}
		}
	}
	if calls != 3 {
		t.Errorf("unmapped cursor dispatch emitted %d branch-guarded calls, want 3:\n%s", calls, body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("unmapped cursor dispatch body does not parse: %v\n%s", err, body)
	}
}
