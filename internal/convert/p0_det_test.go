package convert

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/plan"
)

const p0TxSpanSrc = `void SVC_TXSPAN(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		tpbegin(0, 0);
		EXEC SQL SELECT B INTO :sql_b FROM T_B WHERE ID = :c_id;
		EXEC SQL UPDATE T_A SET V = :sql_b WHERE ID = :c_id;
		Fadd32(ptr_fml_Obuffer, FML_B_VAL, &sql_b, 0);
		tpcommit(0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

const p0ReturningSrc = `void SVC_RET(TPSVCINFO *rqst) {
	char c_name[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_NAME_FLG, 0, c_name, 0);
	if (c_name[0] != 0) {
		EXEC SQL UPDATE T_SYN SET V = :c_name WHERE ID = 1 RETURNING ROWID INTO :out_row;
		Fadd32(ptr_fml_Obuffer, FML_NAME_FLG, &out_row, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

const p0RepeatSrc = `void SVC_REP(TPSVCINFO *rqst) {
	long l_cnt;
	long i;
	char c_item[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEM_CD);
	if (l_cnt > 0) {
		for (i = 0; i < l_cnt; i++) {
			Fget32(ptr_fml_Ibuffer, FML_ITEM_CD, i, c_item, 0);
			Fadd32(ptr_fml_Obuffer, FML_ITEM_CD, c_item, 0);
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

const p0DerivedSrc = `void SVC_DERIVED(TPSVCINFO *rqst) {
	char c_active;
	char c_flag[4];
	long cnt;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ACTIVE_FLG, 0, &c_active, 0);
	if (c_active == 'A') {
		EXEC SQL SELECT COUNT(*) INTO :cnt FROM T_SYN WHERE ACTIVE = :c_active;
		c_flag = cnt > 0 || c_active == 'Y' ? "Y" : "N";
		EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = :c_active;
		Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &c_flag, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestP0DeterministicControllersPassGates(t *testing.T) {
	cases := []struct {
		name string
		src  string
		m    *plan.Mapping
		want []string
	}{
		{name: "TxSpanA", src: p0TxSpanSrc,
			m:    &plan.Mapping{Service: "txspan", Module: "app/txspan", Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxSpanA", Route: "/txspan/a"}}},
			want: []string{"utils.ExecTransaction(", "c.store.GetTB(ctx, tx", "c.store.UpdateTA(ctx, tx"}},
		{name: "RetA", src: p0ReturningSrc,
			m:    &plan.Mapping{Service: "ret", Module: "app/ret", Endpoints: []plan.Endpoint{{Condition: 1, Name: "RetA", Route: "/ret/a"}}},
			want: []string{"outRow"}},
		{name: "RepA", src: p0RepeatSrc,
			m:    &plan.Mapping{Service: "rep", Module: "app/rep", Endpoints: []plan.Endpoint{{Condition: 1, Name: "RepA", Route: "/rep/a"}}},
			want: []string{"for _, v := range request.ItemCd", "append(resp.ItemCd, v)"}},
		{name: "DerivedA", src: p0DerivedSrc,
			m:    &plan.Mapping{Service: "derived", Module: "app/derived", Endpoints: []plan.Endpoint{{Condition: 1, Name: "DerivedA", Route: "/derived/a"}}},
			want: []string{"request.ActiveFlg", "derivedFlag"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, svc, p, _ := detConvertFixture(t, tc.src, tc.m)
			res, err := svc.DeterministicControllerRender(tc.name, p)
			if err != nil {
				t.Fatal(err)
			}
			c := svc.ConditionOf(tc.name)
			_, calls, err := svc.BranchCalls(c, p)
			if err != nil {
				t.Fatal(err)
			}
			// Reflect tx propagation for reads on the gate's call map too:
			// BranchCalls' prompt path votes DML only, the deterministic render
			// carries the span proof in EmittedCalls.
			if errs := detControllerGates(opts, res, c, calls); len(errs) > 0 {
				t.Fatalf("deterministic gates rejected body: %v\n%s", errs, res.Body)
			}
			for _, w := range tc.want {
				if !strings.Contains(res.Body, w) {
					t.Errorf("body missing %q:\n%s", w, res.Body)
				}
			}
			again, err := svc.DeterministicControllerRender(tc.name, p)
			if err != nil {
				t.Fatal(err)
			}
			if again.Body != res.Body {
				t.Errorf("deterministic rerun is not byte-identical")
			}
		})
	}
}

func TestTxGateRejectsEarlyReturnOutsideClosure(t *testing.T) {
	opts, svc, p, _ := detConvertFixture(t, p0TxSpanSrc,
		&plan.Mapping{Service: "txspan", Module: "app/txspan", Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxSpanA", Route: "/txspan/a"}}})
	res, err := svc.DeterministicControllerRender("TxSpanA", p)
	if err != nil {
		t.Fatal(err)
	}
	c := svc.ConditionOf("TxSpanA")
	_, calls, _ := svc.BranchCalls(c, p)
	if errs := detControllerGates(opts, res, c, calls); len(errs) > 0 {
		t.Fatalf("baseline tx fixture failed gates: %v", errs)
	}
	// Hoist the tx read before the closure: early tx call outside the span
	// must be rejected by the containment gate.
	bad := *res
	line := ""
	for _, ln := range strings.Split(bad.Body, "\n") {
		if strings.Contains(ln, "c.store.GetTB(ctx, tx") {
			line = strings.TrimSpace(ln)
			break
		}
	}
	if line == "" {
		t.Fatalf("fixture body lacks tx read call:\n%s", bad.Body)
	}
	bad.Body = strings.Replace(bad.Body, line, "", 1)
	bad.Body = strings.Replace(bad.Body, "data = make([]*models.TxSpanAResponse, 0)", "data = make([]*models.TxSpanAResponse, 0)\n"+line, 1)
	errs := detControllerGates(opts, &bad, c, calls)
	found := false
	for _, e := range errs {
		if strings.Contains(e, "inside the ExecTransaction closure") || strings.Contains(e, "transaction contract") {
			found = true
		}
	}
	if !found {
		t.Errorf("gate accepted tx read outside closure: %v\n%s", errs, bad.Body)
	}
}
