package gen

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/plan"
)

const synDerivedIfElseSrc = `void SVC_DERIVED_IFELSE(TPSVCINFO *rqst) {
	char c_mode;
	char c_id[12];
	char c_flag[4];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		if (c_mode == 'A') {
			c_flag = 'Y';
		} else {
			c_flag = 'N';
		}
		EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = 1;
		Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &c_flag, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDerivedIfElseAssignmentResolvesConditional(t *testing.T) {
	m := &plan.Mapping{Service: "derivedif", Module: "app/derivedif",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "DerivedIfElse", Route: "/derived/ifelse"}}}
	svc, p := synDetService(t, synDerivedIfElseSrc, m)
	body, err := svc.DeterministicControllerBody("DerivedIfElse", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `request.ModeFlg == "A"`) || !strings.Contains(body, `return "Y"`) || !strings.Contains(body, `return "N"`) {
		t.Errorf("if/else derived assignment did not become a conditional expression:\n%s", body)
	}
	if !strings.Contains(body, "derivedFlag") {
		t.Errorf("derived flag local missing:\n%s", body)
	}
	if strings.Contains(body, `UpdateTSyn(ctx, "N")`) || strings.Contains(body, `UpdateTSyn(ctx, "Y")`) {
		t.Errorf("if/else arm leaked as an unconditional constant argument:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("derived if/else body does not parse: %v\n%s", err, body)
	}
}

const synDerivedSingleSrc = `void SVC_DERIVED_ONE(TPSVCINFO *rqst) {
	char c_id[12];
	char c_flag[4];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		c_flag = 'Y';
		EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = 1;
		Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &c_flag, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDerivedSingleDominatingAssignmentStillResolves(t *testing.T) {
	m := &plan.Mapping{Service: "derivedone", Module: "app/derivedone",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "DerivedOne", Route: "/derived/one"}}}
	svc, p := synDetService(t, synDerivedSingleSrc, m)
	body, err := svc.DeterministicControllerBody("DerivedOne", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `derivedFlag := "Y"`) {
		t.Errorf("single dominating assignment was not resolved:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("derived single body does not parse: %v\n%s", err, body)
	}
}

const synDerivedLoopSrc = `void SVC_DERIVED_LOOP(TPSVCINFO *rqst) {
	char c_id[12];
	char c_flag[4];
	long i;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		c_flag = 'N';
		for (i = 0; i < 3; i++) {
			c_flag = 'Y';
		}
		EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = 1;
		Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &c_flag, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDerivedLoopCarriedAssignmentNeverInventedConstant(t *testing.T) {
	m := &plan.Mapping{Service: "derivedloop", Module: "app/derivedloop",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "DerivedLoop", Route: "/derived/loop"}}}
	svc, p := synDetService(t, synDerivedLoopSrc, m)
	body, err := svc.DeterministicControllerBody("DerivedLoop", p)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`derivedFlag := "Y"`, `derivedFlag := "N"`, `UpdateTSyn(ctx, "Y")`, `UpdateTSyn(ctx, "N")`} {
		if strings.Contains(body, bad) {
			t.Errorf("loop-carried assignment silently flattened to constant %q:\n%s", bad, body)
		}
	}
	if !strings.Contains(body, "loop-carried assignment") {
		t.Errorf("loop-carried assignment lacks explicit unresolved TODO:\n%s", body)
	}
	if !strings.Contains(body, `UpdateTSyn(ctx, tx, "")`) {
		t.Errorf("loop-carried store arg should use an explicit zero placeholder:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("derived loop body does not parse: %v\n%s", err, body)
	}
}

const synDerivedFetchSrc = `void SVC_DERIVED_FETCH(TPSVCINFO *rqst) {
	char c_id[12];
	long l_item;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		l_item = 0;
		EXEC SQL SELECT ITEM_ID INTO :l_item FROM T_SYN WHERE ID = :c_id;
		EXEC SQL UPDATE T_SYN SET ITEM_ID = :l_item WHERE ID = :c_id;
		Fadd32(ptr_fml_Obuffer, FML_ITEM_CD, &l_item, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDerivedFetchedRowHostNotPreQueryZero(t *testing.T) {
	m := &plan.Mapping{Service: "derivedfetch", Module: "app/derivedfetch",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "DerivedFetch", Route: "/derived/fetch"}}}
	svc, p := synDetService(t, synDerivedFetchSrc, m)
	body, err := svc.DeterministicControllerBody("DerivedFetch", p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "derivedItem := 0") || strings.Contains(body, `UpdateTSyn(ctx, "0")`) || strings.Contains(body, `UpdateTSyn(ctx, tx, "0")`) {
		t.Errorf("pre-query zero initializer was used as the fetched row value:\n%s", body)
	}
	if !strings.Contains(body, ".LItem.String") {
		t.Errorf("fetched row host did not resolve through the earlier read producer:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("derived fetch body does not parse: %v\n%s", err, body)
	}
}
