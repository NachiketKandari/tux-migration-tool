package gen

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/plan"
)

const synDeclInitSrc = `void SVC_DECL_INIT(TPSVCINFO *rqst) {
	char c_id[12];
	char c_flag = 'N';
	long l_count = 0;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &c_flag, 0);
		EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = :c_id;
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDeclarationInitializerResolvesStoreBind(t *testing.T) {
	m := &plan.Mapping{Service: "declinit", Module: "app/declinit",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "DeclInit", Route: "/decl/init"}}}
	svc, p := synDetService(t, synDeclInitSrc, m)
	body, err := svc.DeterministicControllerBody("DeclInit", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `derivedFlag := "N"`) {
		t.Errorf("declaration initializer did not resolve as dominating assignment:\n%s", body)
	}
	if strings.Contains(body, `UpdateTSyn(ctx, tx, "")`) || strings.Contains(body, `UpdateTSyn(ctx, "")`) {
		t.Errorf("store bind using declaration initializer fell back to zero value:\n%s", body)
	}
	if !strings.Contains(body, "derivedFlag") || strings.Contains(body, `UpdateTSyn(ctx, tx, "N")`) || strings.Contains(body, `UpdateTSyn(ctx, "N")`) {
		t.Errorf("declaration initializer was flattened directly into the call instead of a derived local:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("declaration init body does not parse: %v\n%s", err, body)
	}
}

const synDeclBranchSrc = `void SVC_DECL_BRANCH(TPSVCINFO *rqst) {
	char c_mode;
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		if (c_mode == 'A') {
			char c_flag = 'Y';
		}
		if (c_mode == 'B') {
			EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = 1;
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDeclarationInitializerInsideBranchDoesNotDominateOutside(t *testing.T) {
	m := &plan.Mapping{Service: "declbranch", Module: "app/declbranch",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "DeclBranch", Route: "/decl/branch"}}}
	svc, p := synDetService(t, synDeclBranchSrc, m)
	body, err := svc.DeterministicControllerBody("DeclBranch", p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, `derivedFlag := "Y"`) {
		t.Errorf("branch-scoped declaration initializer was flattened as a dominating value outside the branch:\n%s", body)
	}
	if !strings.Contains(body, `c_flag`) || !strings.Contains(body, "zero value passed") {
		t.Errorf("out-of-scope declaration initializer lacks an explicit unresolved bind TODO:\n%s", body)
	}
	if !strings.Contains(body, "UpdateTSyn") {
		t.Errorf("sibling branch store call was dropped:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("declaration branch body does not parse: %v\n%s", err, body)
	}
}

const synDerivedPredSrc = `void SVC_DERIVED_PRED(TPSVCINFO *rqst) {
	char c_mode;
	char c_flag = 'N';
	char c_id[12];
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
		if (c_flag == 'Y') {
			EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = :c_id;
			Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &c_flag, 0);
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDerivedLocalInBranchPredicateRendersGoGuard(t *testing.T) {
	m := &plan.Mapping{Service: "derivedpred", Module: "app/derivedpred",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "DerivedPred", Route: "/derived/pred"}}}
	svc, p := synDetService(t, synDerivedPredSrc, m)
	body, err := svc.DeterministicControllerBody("DerivedPred", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `if func() string { if request.ModeFlg == "A" { return "Y" }; return "N" }() == "Y" {`) {
		t.Errorf("predicate over derived local did not render a real Go guard:\n%s", body)
	}
	if !strings.Contains(body, "UpdateTSyn") {
		t.Errorf("guarded store call was dropped:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("derived predicate body does not parse: %v\n%s", err, body)
	}
}

func TestDerivedLocalInFnHelperPredicateRendersGoGuard(t *testing.T) {
	src := `void SVC_FN_PRED(TPSVCINFO *rqst) {
	char c_mode;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	i_ret = fn_pred(c_service, c_mode);
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}

int fn_pred(char *c_mode)
{
	char c_flag = 'N';
	if (c_mode == 'A') {
		c_flag = 'Y';
	}
	if (c_flag == 'Y') {
		EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = 1;
	}
	return 0;
}
`
	svc, p := synDetService(t, src, &plan.Mapping{Service: "fnpred", Module: "app/fnpred"})
	var h *plan.FnHelper
	for i := range p.FnHelpers {
		if p.FnHelpers[i].Name == "fn_pred" {
			h = &p.FnHelpers[i]
		}
	}
	if h == nil {
		t.Fatal("fn_pred not in plan helpers")
	}
	body, err := svc.DeterministicFnHelperBody(h.GoName, p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `if c_mode == "A"`) {
		t.Errorf("helper predicate did not resolve its derived local condition from the helper parameter:\n%s", body)
	}
	if !strings.Contains(body, `== "Y" {`) || !strings.Contains(body, "UpdateTSyn") {
		t.Errorf("helper branch predicate over derived local did not render a real Go guard:\n%s", body)
	}
	if err := synParseFnHelper(body); err != nil {
		t.Errorf("derived fn-helper predicate body does not parse: %v\n%s", err, body)
	}
}

const synIncompletePredSrc = `void SVC_INCOMPLETE_PRED(TPSVCINFO *rqst) {
	char c_mode;
	char c_flag;
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		if (c_mode == 'A') {
			c_flag = 'Y';
		}
		if (c_flag == 'Y') {
			EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = :c_id;
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestBranchDependentPredicateNotInventedConstant(t *testing.T) {
	m := &plan.Mapping{Service: "incompletepred", Module: "app/incompletepred",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "IncompletePred", Route: "/incomplete/pred"}}}
	svc, p := synDetService(t, synIncompletePredSrc, m)
	body, err := svc.DeterministicControllerBody("IncompletePred", p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, `== "Y" {`) && strings.Contains(body, "UpdateTSyn") && !strings.Contains(body, "R-CALL-NOT-RENDERED") {
		t.Errorf("incomplete branch-dependent predicate was flattened into a rendered guard:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark) {
		t.Errorf("omitted guarded call was not accounted explicitly:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("incomplete predicate body does not parse: %v\n%s", err, body)
	}
}

const synScalarPredSrc = `void SVC_SCALAR_PRED(TPSVCINFO *rqst) {
	char c_id[12];
	long l_count;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		EXEC SQL SELECT COUNT(*) INTO :l_count FROM T_SYN WHERE ID = :c_id;
		if (l_count > 0) {
			EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = :c_id;
			Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &l_count, 0);
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestNumericScalarProducerPredicate(t *testing.T) {
	m := &plan.Mapping{Service: "scalarpred", Module: "app/scalarpred",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "ScalarPred", Route: "/scalar/pred"}}}
	svc, p := synDetService(t, synScalarPredSrc, m)
	body, err := svc.DeterministicControllerBody("ScalarPred", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "> 0 {") || !strings.Contains(body, "UpdateTSyn") {
		t.Errorf("numeric scalar predicate did not render a real Go guard:\n%s", body)
	}
	if strings.Contains(body, CallNotRenderedMark) || strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("numeric scalar producer predicate was left unresolved:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("numeric scalar predicate body does not parse: %v\n%s", err, body)
	}
}

const synRowNumericPredSrc = `void SVC_ROW_NUM_PRED(TPSVCINFO *rqst) {
	char c_id[12];
	long l_qty;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		EXEC SQL SELECT QTY INTO :l_qty FROM T_SYN WHERE ID = :c_id;
		if (l_qty > 5) {
			EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = :c_id;
			Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &l_qty, 0);
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestNumericRowProducerPredicate(t *testing.T) {
	m := &plan.Mapping{Service: "rownumpred", Module: "app/rownumpred",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "RowNumPred", Route: "/row/num"}}}
	svc, p := synDetService(t, synRowNumericPredSrc, m)
	body, err := svc.DeterministicControllerBody("RowNumPred", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "strconv.ParseInt(") || !strings.Contains(body, ".String, 10, 64)") || !strings.Contains(body, "> 5 {") {
		t.Errorf("numeric row producer did not compare with its numeric type:\n%s", body)
	}
	if !strings.Contains(body, "UpdateTSyn") {
		t.Errorf("guarded store call was dropped:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("numeric row predicate body does not parse: %v\n%s", err, body)
	}
}

const synRowFloatPredSrc = `void SVC_ROW_FLOAT_PRED(TPSVCINFO *rqst) {
	char c_id[12];
	double d_amt;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		EXEC SQL SELECT AMT INTO :d_amt FROM T_SYN WHERE ID = :c_id;
		if (d_amt >= 1.5) {
			EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = :c_id;
			Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &d_amt, 0);
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestFloatRowProducerPredicate(t *testing.T) {
	m := &plan.Mapping{Service: "rowfloatpred", Module: "app/rowfloatpred",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "RowFloatPred", Route: "/row/float"}}}
	svc, p := synDetService(t, synRowFloatPredSrc, m)
	body, err := svc.DeterministicControllerBody("RowFloatPred", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "strconv.ParseFloat(") || !strings.Contains(body, ">= 1.5 {") {
		t.Errorf("float row producer did not compare with its numeric type:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("float row predicate body does not parse: %v\n%s", err, body)
	}
}

const synRowStringPredSrc = `void SVC_ROW_STR_PRED(TPSVCINFO *rqst) {
	char c_id[12];
	char l_code[8];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		EXEC SQL SELECT CODE INTO :l_code FROM T_SYN WHERE ID = :c_id;
		if (strcmp(l_code, "A") == 0) {
			EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = :c_id;
			Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &l_code, 0);
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestStringRowProducerPredicate(t *testing.T) {
	m := &plan.Mapping{Service: "rowstrpred", Module: "app/rowstrpred",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "RowStrPred", Route: "/row/str"}}}
	svc, p := synDetService(t, synRowStringPredSrc, m)
	body, err := svc.DeterministicControllerBody("RowStrPred", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `.String == "A"`) || !strings.Contains(body, "UpdateTSyn") {
		t.Errorf("string row producer did not render string equality:\n%s", body)
	}
	if strings.Contains(body, "strconv.Parse") {
		t.Errorf("string row producer was treated as numeric:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("string row predicate body does not parse: %v\n%s", err, body)
	}
}

const synTypeMismatchPredSrc = `void SVC_TYPE_MISMATCH(TPSVCINFO *rqst) {
	char c_id[12];
	char c_flag[4];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	Fget32(ptr_fml_Ibuffer, FML_FLAG_FLG, 0, c_flag, 0);
	if (c_id[0] != 0) {
		if (c_flag > 5) {
			EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = :c_id;
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestTypeMismatchPredicateRefused(t *testing.T) {
	m := &plan.Mapping{Service: "typemismatch", Module: "app/typemismatch",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TypeMismatch", Route: "/type/mismatch"}}}
	svc, p := synDetService(t, synTypeMismatchPredSrc, m)
	body, err := svc.DeterministicControllerBody("TypeMismatch", p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "> 5 {") {
		t.Errorf("string/number type-mismatch predicate was rendered:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark) {
		t.Errorf("type-mismatch guarded call was not accounted as omitted:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("type-mismatch body does not parse: %v\n%s", err, body)
	}
}

func TestStrcmpStrncmpAndNullPolicy(t *testing.T) {
	ctx := detCondCtx{reqByHost: map[string]string{
		normHost("c_acc"):   "AccRef",
		normHost("c_match"): "MatchAcc",
		normHost("c_other"): "OtherRef",
		normHost("c_mode"):  "ModeFlg",
		normHost("c_flag"):  "FlagFlg",
	}}
	cases := []struct {
		cond string
		want string
		ok   bool
	}{
		{`strcmp(c_acc, "A") == 0`, `request.AccRef == "A"`, true},
		{`strcmp(c_acc, "") != 0`, `request.AccRef != ""`, true},
		{`strncmp(c_acc, "NA", 2) == 0`, `strings.HasPrefix(request.AccRef, "NA")`, true},
		{`strncmp(c_acc, "NA", 2) != 0`, `!strings.HasPrefix(request.AccRef, "NA")`, true},
		{`strncmp("NA", c_acc, 2) == 0`, `strings.HasPrefix(request.AccRef, "NA")`, true},
		{`!strncmp(c_acc, "NA", 2)`, `strings.HasPrefix(request.AccRef, "NA")`, true},
		{`Foccur32(ptr, FML_ACC_FLG) > 0`, `request.AccFlg != ""`, true},
		{`Foccur32(ptr, FML_ACC_FLG) == 0`, `request.AccFlg == ""`, true},
		// Unsupported length-bounded and NULL shapes stay explicit refusals.
		{`strncmp(c_acc, "NA", 1) == 0`, ``, false},
		{`strncmp(c_acc, "NA", 3) == 0`, ``, false},
		{`strncmp(c_acc, c_other, 2) == 0`, ``, false},
		{`strcmp(c_match, NULL) != 0`, ``, false},
		{`strcmp(c_match, NULL) == 0`, ``, false},
		{`strcmp(NULL, c_match) != 0`, ``, false},
		{`c_match == NULL`, ``, false},
		{`c_match != NULL`, ``, false},
	}
	for _, tc := range cases {
		e := parseDetCond(tc.cond)
		got, ok := detGoCond(&e, ctx)
		if ok != tc.ok {
			t.Errorf("detGoCond(%q) ok=%v want %v (got %q)", tc.cond, ok, tc.ok, got)
			continue
		}
		if tc.ok && got != tc.want {
			t.Errorf("detGoCond(%q) = %q, want %q", tc.cond, got, tc.want)
		}
	}
}

const synStrncmpSrc = `void SVC_STRNCMP(TPSVCINFO *rqst) {
	char c_id[12];
	char c_acc[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	Fget32(ptr_fml_Ibuffer, FML_ACCT_REF, 0, c_acc, 0);
	if (c_id[0] != 0) {
		if (strncmp(c_acc, "NA", 2) == 0) {
			EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = 1;
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestStrncmpEqualityRendersHasPrefix(t *testing.T) {
	m := &plan.Mapping{Service: "strncmp", Module: "app/strncmp",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "Strncmp", Route: "/strncmp"}}}
	svc, p := synDetService(t, synStrncmpSrc, m)
	body, err := svc.DeterministicControllerBody("Strncmp", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `strings.HasPrefix(request.AcctRef, "NA")`) {
		t.Errorf("strncmp(s, literal, len(literal)) == 0 did not render HasPrefix:\n%s", body)
	}
	if !strings.Contains(body, "UpdateTSyn") {
		t.Errorf("guarded call was dropped:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("strncmp body does not parse: %v\n%s", err, body)
	}
}

const synStrncmpBadSrc = `void SVC_STRNCMP_BAD(TPSVCINFO *rqst) {
	char c_id[12];
	char c_acc[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	Fget32(ptr_fml_Ibuffer, FML_ACCT_REF, 0, c_acc, 0);
	if (c_id[0] != 0) {
		if (strncmp(c_acc, "NA", 1) == 0) {
			EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = 1;
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestUnsupportedStrncmpShapeStaysUnrendered(t *testing.T) {
	m := &plan.Mapping{Service: "strncmpbad", Module: "app/strncmpbad",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "StrncmpBad", Route: "/strncmpbad"}}}
	svc, p := synDetService(t, synStrncmpBadSrc, m)
	body, err := svc.DeterministicControllerBody("StrncmpBad", p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "strings.HasPrefix") || strings.Contains(body, "== 0 {") {
		t.Errorf("unsupported strncmp length was miscompiled:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark) {
		t.Errorf("unsupported strncmp guarded call was not accounted:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("unsupported strncmp body does not parse: %v\n%s", err, body)
	}
}

const synSQLPolicySrc = `void SVC_SQL_POLICY(TPSVCINFO *rqst) {
	char c_id[12];
	long l_count;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		EXEC SQL SELECT COUNT(*) INTO :l_count FROM T_SYN WHERE ID = :c_id;
		if (SQLCODE != 0 && SQLCODE != NO_DATA_FOUND) {
			errlog(c_ServiceName, "S31001", SQLMSG, c_user_id, c_errmsg);
			tpreturn(TPFAIL, 0, (char *)ptr_fml_Ibuffer, 0L, 0);
		}
		if (SQLCODE == NO_DATA_FOUND) {
			l_count = 0;
		}
		if (SQLCODE != 0) {
			errlog(c_ServiceName, "S31002", SQLMSG, c_user_id, c_errmsg);
			tpreturn(TPFAIL, 0, (char *)ptr_fml_Ibuffer, 0L, 0);
		}
		EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = :c_id;
		Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &l_count, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestSQLCodePolicyArmsNotReportedAsUnrendered(t *testing.T) {
	m := &plan.Mapping{Service: "sqlpolicy", Module: "app/sqlpolicy",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "SQLPolicy", Route: "/sql/policy"}}}
	svc, p := synDetService(t, synSQLPolicySrc, m)
	body, err := svc.DeterministicControllerBody("SQLPolicy", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "UpdateTSyn") {
		t.Errorf("call after SQLCODE policy arms was dropped:\n%s", body)
	}
	if strings.Contains(body, ControlFlowNotRendered) && strings.Contains(body, "SQLCODE") {
		t.Errorf("SQLCODE policy arms were reported as unrendered predicates:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("SQLCODE policy body does not parse: %v\n%s", err, body)
	}
}

const synCompleteChainSrc = `void SVC_COMPLETE_CHAIN(TPSVCINFO *rqst) {
	char c_mode;
	char c_flag;
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		c_flag = unknown_seed;
		if (c_mode == 'A') {
			c_flag = 'Y';
		} else {
			c_flag = 'N';
		}
		EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = :c_id;
		Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &c_flag, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestCompleteChainIgnoresUnresolvablePreAssignment(t *testing.T) {
	m := &plan.Mapping{Service: "completechain", Module: "app/completechain",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "CompleteChain", Route: "/complete/chain"}}}
	svc, p := synDetService(t, synCompleteChainSrc, m)
	body, err := svc.DeterministicControllerBody("CompleteChain", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `if request.ModeFlg == "A" { return "Y" }`) || !strings.Contains(body, `return "N"`) {
		t.Errorf("complete if/else chain was vetoed by its unresolvable pre-assignment:\n%s", body)
	}
	if strings.Contains(body, "derivedFlag := \"Y\"") || strings.Contains(body, "derivedFlag := \"N\"") {
		t.Errorf("complete chain was flattened to a constant:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("complete chain body does not parse: %v\n%s", err, body)
	}
}

const synEscapedInitSrc = `void SVC_ESCAPED_INIT(TPSVCINFO *rqst) {
	char c_mode;
	char c_flag = 'N';
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		fn_touch(&c_flag);
		if (c_flag == 'Y') {
			EXEC SQL UPDATE T_SYN SET FLAG = :c_flag WHERE ID = :c_id;
		}
		Fadd32(ptr_fml_Obuffer, FML_FLAG_FLG, &c_flag, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestAddressEscapedDeclarationInitializerNotInventedConstant(t *testing.T) {
	m := &plan.Mapping{Service: "escapedinit", Module: "app/escapedinit",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "EscapedInit", Route: "/escaped/init"}}}
	svc, p := synDetService(t, synEscapedInitSrc, m)
	body, err := svc.DeterministicControllerBody("EscapedInit", p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, `if "N" == "Y"`) || strings.Contains(body, `derivedFlag := "N"`) {
		t.Errorf("address-escaped declaration initializer was used as a constant provenance:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark) {
		t.Errorf("escaped guard was not accounted as omitted:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("escaped init body does not parse: %v\n%s", err, body)
	}
}

const synStrncmpNullSrc = `void SVC_STRNCMP_NULL(TPSVCINFO *rqst) {
	char c_id[12];
	char c_acc[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	Fget32(ptr_fml_Ibuffer, FML_ACCT_REF, 0, c_acc, 0);
	if (c_id[0] != 0) {
		if (strcmp(c_acc, NULL) != 0) {
			EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = 1;
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestStrcmpNullStaysUnrendered(t *testing.T) {
	m := &plan.Mapping{Service: "strcmpnull", Module: "app/strcmpnull",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "StrcmpNull", Route: "/strcmp/null"}}}
	svc, p := synDetService(t, synStrncmpNullSrc, m)
	body, err := svc.DeterministicControllerBody("StrcmpNull", p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, `request.AcctRef != ""`) || strings.Contains(body, "c.store.UpdateTSyn(") {
		t.Errorf("strcmp(host, NULL) was miscompiled as a presence/equality guard:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark) {
		t.Errorf("unsupported strcmp NULL guard was not accounted:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("strcmp NULL body does not parse: %v\n%s", err, body)
	}
}

const synSQLPolicyFnSrc = `void SVC_SQL_POLICY_FN(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	i_ret = fn_sqlpolicy(c_service, c_id);
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}

int fn_sqlpolicy(char *c_id)
{
	long l_count;
	EXEC SQL SELECT COUNT(*) INTO :l_count FROM T_SYN WHERE ID = :c_id;
	if (SQLCODE == NO_DATA_FOUND) {
		l_count = 0;
	} else if (SQLCODE != 0) {
		errlog(c_ServiceName, "S31003", SQLMSG, c_errmsg);
		return -1;
	}
	EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = :c_id;
	return 0;
}
`

func TestSQLCodePolicyArmsFnHelperNotReportedAsUnrendered(t *testing.T) {
	svc, p := synDetService(t, synSQLPolicyFnSrc, &plan.Mapping{Service: "sqlpolicyfn", Module: "app/sqlpolicyfn"})
	var h *plan.FnHelper
	for i := range p.FnHelpers {
		if p.FnHelpers[i].Name == "fn_sqlpolicy" {
			h = &p.FnHelpers[i]
		}
	}
	if h == nil {
		t.Fatal("fn_sqlpolicy not in plan helpers")
	}
	body, err := svc.DeterministicFnHelperBody(h.GoName, p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "UpdateTSyn") {
		t.Errorf("call after SQLCODE policy arms was dropped:\n%s", body)
	}
	if strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("SQLCODE policy arms were reported as unrendered control flow:\n%s", body)
	}
	if err := synParseFnHelper(body); err != nil {
		t.Errorf("fn-helper SQLCODE policy body does not parse: %v\n%s", err, body)
	}
}

func TestRepeatedRequestFieldInPredicateRefused(t *testing.T) {
	ctx := detCondCtx{
		reqByHost: map[string]string{normHost("c_item"): "ItemCd"},
		reqTypes:  map[string]string{"itemcd": "[]string"},
	}
	for _, cond := range []string{
		`strcmp(c_item, "A") == 0`,
		`c_item == 'A'`,
		`c_item != ""`,
		`c_item > 0`,
	} {
		e := parseDetCond(cond)
		if got, ok := detGoCond(&e, ctx); ok {
			t.Errorf("repeated request field predicate %q rendered invalid Go %q", cond, got)
		}
	}
	for cond, want := range map[string]string{
		`Foccur32(ptr, FML_ITEM_CD) > 0`:  `len(request.ItemCd) != 0`,
		`Foccur32(ptr, FML_ITEM_CD) == 0`: `len(request.ItemCd) == 0`,
	} {
		e := parseDetCond(cond)
		got, ok := detGoCond(&e, ctx)
		if !ok || got != want {
			t.Errorf("repeated request field presence %q = %q (ok=%v), want %q", cond, got, ok, want)
		}
	}
}

const synRepeatedPredSrc = `void SVC_REPEAT_PRED(TPSVCINFO *rqst) {
	char c_id[12];
	char c_item[16];
	long l_cnt;
	long i;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEM_CD);
	if (c_id[0] != 0) {
		for (i = 0; i < l_cnt; i++) {
			Fget32(ptr_fml_Ibuffer, FML_ITEM_CD, i, c_item, 0);
			Fadd32(ptr_fml_Obuffer, FML_ITEM_CD, c_item, 0);
		}
		if (strcmp(c_item, "A") == 0) {
			EXEC SQL UPDATE T_SYN SET FLAG = :c_item WHERE ID = :c_id;
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDisjunctiveComparisonTautologyIsSimplified(t *testing.T) {
	ctx := detCondCtx{
		reqByHost: map[string]string{normHost("c_ord"): "OrdTyp"},
		reqTypes:  map[string]string{"ordtyp": "string"},
	}
	for _, cond := range []string{
		`strcmp(c_ord, "P") == 0 || strcmp(c_ord, "NS") || strcmp(c_ord, "NF")`,
		`strcmp(c_ord, "NS") || strcmp(c_ord, "NF")`,
		`c_ord != 'A' || c_ord != 'B'`,
		`c_ord == 'A' || c_ord != 'A'`,
	} {
		e := parseDetCond(cond)
		got, ok := detGoCond(&e, ctx)
		if !ok || got != "true" {
			t.Errorf("tautological predicate %q = %q (ok=%v), want true", cond, got, ok)
		}
	}
	for _, cond := range []string{
		`strcmp(c_ord, "P") == 0 || strcmp(c_ord, "NF")`,
		`strcmp(c_ord, "A") == 0 || strcmp(c_ord, "B") == 0`,
		`c_ord == 'A' || c_ord != 'B'`,
	} {
		e := parseDetCond(cond)
		got, ok := detGoCond(&e, ctx)
		if !ok || got == "true" {
			t.Errorf("non-tautological predicate %q = %q (ok=%v), must not be simplified to true", cond, got, ok)
		}
	}
	if got := detSQLExprNumericType(`NVL(CNT_COL, 0)`); got != "int64" {
		t.Errorf("NVL(...,0) numeric type = %q, want int64", got)
	}
	if got := detSQLExprNumericType(`NVL(AMT_COL, 0.0)`); got != "float64" {
		t.Errorf("NVL(...,0.0) numeric type = %q, want float64", got)
	}
	if got := detSQLExprNumericType(`NVL(NAME_COL, '0')`); got != "" {
		t.Errorf("string-default NVL was inferred numeric: %q", got)
	}
	if got := detSQLExprNumericType(`SUBSTR(NAME_COL, 1, 4)`); got != "" {
		t.Errorf("SUBSTR with numeric args was inferred numeric: %q", got)
	}
}

const synHeaderNumericPredSrc = `void SVC_NUM_PRED(TPSVCINFO *rqst) {
	char c_id[12];
	char c_mode;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		EXEC SQL SELECT NVL(DONE_CNT, 0) INTO :sql_done_cnt FROM T_A WHERE ID = :c_id;
		sql_done_cnt = sql_done_cnt + 1;
		EXEC SQL SELECT NVL(TOTAL_CNT, 0) INTO :sql_total_cnt FROM T_A WHERE ID = :c_id;
		if (sql_done_cnt < sql_total_cnt) {
			EXEC SQL UPDATE T_SYN SET FLAG = 'Y' WHERE ID = :c_id;
		} else {
			EXEC SQL UPDATE T_SYN SET FLAG = 'N' WHERE ID = :c_id;
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestNumericHeaderHostsResolveIncrementPredicateAndElse(t *testing.T) {
	m := &plan.Mapping{Service: "numpred", Module: "app/numpred",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "NumPred", Route: "/num/pred"}}}
	svc, p := synDetService(t, synHeaderNumericPredSrc, m)
	body, err := svc.DeterministicControllerBody("NumPred", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "strconv.ParseInt") || !strings.Contains(body, " + 1") {
		t.Errorf("numeric fetched counter increment did not resolve:\n%s", body)
	}
	if !strings.Contains(body, " < ") {
		t.Errorf("numeric comparison predicate did not render:\n%s", body)
	}
	if !strings.Contains(body, "} else {") {
		t.Errorf("else arm after numeric comparison was not rendered:\n%s", body)
	}
	if strings.Contains(body, ControlFlowNotRendered) {
		t.Errorf("numeric comparison branch was left as unrendered:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("numeric predicate body does not parse: %v\n%s", err, body)
	}
}

func TestRepeatedRequestFieldPredicateGapNotInvalidGo(t *testing.T) {
	m := &plan.Mapping{Service: "repeatpred", Module: "app/repeatpred",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "RepeatPred", Route: "/repeat/pred"}}}
	svc, p := synDetService(t, synRepeatedPredSrc, m)
	model, err := svc.ModelFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(model, "ItemCd []string") {
		t.Fatalf("fixture did not produce repeated request field:\n%s", model)
	}
	res, err := svc.DeterministicControllerRender("RepeatPred", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	for _, bad := range []string{
		`request.ItemCd == "A"`,
		`request.ItemCd != "A"`,
		`request.ItemCd == 'A'`,
		`request.ItemCd > 0`,
	} {
		if strings.Contains(body, bad) {
			t.Errorf("repeated request slice was compared as a scalar (%q):\n%s", bad, body)
		}
	}
	if !strings.Contains(body, ControlFlowNotRendered) && !strings.Contains(body, CallNotRenderedMark) {
		t.Errorf("unrenderable repeated-field predicate lacks an explicit gap:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("repeat predicate body does not parse: %v\n%s", err, body)
	}
}
