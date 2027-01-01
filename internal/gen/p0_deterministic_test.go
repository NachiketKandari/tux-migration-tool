package gen

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/sqlchk"
)

const synAliasSrc = `void SVC_ALIAS(TPSVCINFO *rqst) {
	char c_mode;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		EXEC SQL SELECT NULL "Total Amt", NVL(COL_A,' ') "Flag Name", COUNT(*) AS "Row Count", BARE_COL, NVL(COL_B,'x') INTO :sql_amt, :sql_flag, :sql_cnt, :sql_bare, :sql_nvl FROM T_SYN WHERE X = 1;
		Fadd32(ptr_fml_Obuffer, FML_TOTAL_AMT, &sql_amt, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestAliasQuotedLabelsAndModelTags(t *testing.T) {
	m := &plan.Mapping{Service: "alias", Module: "app/alias",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "AliasA", Route: "/alias/a"}}}
	svc, p := synDetService(t, synAliasSrc, m)
	var dbUnit plan.Unit
	for _, u := range p.Units {
		if u.Kind == plan.KindDBMethod {
			dbUnit = u
		}
	}
	if dbUnit.Name == "" {
		t.Fatal("no db unit in plan")
	}
	q := svc.Query(dbUnit.QueryIDs[0])
	if q == nil {
		t.Fatal("db unit query missing")
	}
	aliases, warn := svc.columnAliases(dbUnit.QueryIDs[0], q)
	if warn != "" {
		t.Fatalf("unexpected alias warning: %s", warn)
	}
	// Only the unaliased computed item (position 4) is aliased.
	if len(aliases) != 1 {
		t.Fatalf("aliases=%v want only position 4", aliases)
	}
	if _, ok := aliases[4]; !ok {
		t.Fatalf("aliases=%v want only position 4", aliases)
	}
	body, _, _, err := svc.DBMethod(dbUnit)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`"Total Amt" AS`, `"Flag Name" AS`, `"Row Count" AS`} {
		if strings.Contains(body, bad) {
			t.Errorf("double alias %q in db method:\n%s", bad, body)
		}
	}
	if !strings.Contains(body, `NULL "Total Amt"`) || !strings.Contains(body, `AS TUXC_`) {
		t.Errorf("db method lost quoted alias or inject failed:\n%s", body)
	}
	model, err := svc.ModelFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{`db:"Total Amt"`, `db:"Flag Name"`, `db:"Row Count"`, `db:"BARE_COL"`, `db:"TUXC_`} {
		if !strings.Contains(model, tag) {
			t.Errorf("model missing aligned tag %s:\n%s", tag, model)
		}
	}
	// Mismatch audit flags host tags that differ from the SQL labels.
	_, warns := svc.ResultTagReport(p)
	if len(warns) < 3 {
		t.Errorf("ResultTagReport warnings=%v want at least 3 label mismatches", warns)
	}
	// SQL fidelity: generated SQL matches source (alias stripping tolerant).
	dbFile, err := svc.DBMethodsFile(p)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "sync.go")
	if err := os.WriteFile(path, []byte(dbFile), 0o644); err != nil {
		t.Fatal(err)
	}
	targets := []sqlchk.Target{{Method: dbUnit.Name, QueryID: dbUnit.QueryIDs[0], Source: q.SQL}}
	results, err := sqlchk.CheckDBFile(path, targets)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != sqlchk.StatusMatch {
		t.Fatalf("sql fidelity mismatch: %+v\n%s", results, dbFile)
	}
}

const synReturningSrc = `void SVC_RET(TPSVCINFO *rqst) {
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

func TestReturningIntoMethodAndController(t *testing.T) {
	m := &plan.Mapping{Service: "ret", Module: "app/ret",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "RetA", Route: "/ret/a"}}}
	svc, p := synDetService(t, synReturningSrc, m)
	var dbUnit plan.Unit
	for _, u := range p.Units {
		if u.Kind == plan.KindDBMethod {
			dbUnit = u
		}
	}
	q := svc.Query(dbUnit.QueryIDs[0])
	if q == nil {
		t.Fatal("returning query missing")
	}
	if len(q.ReturningInto) != 1 || strings.ToLower(q.ReturningInto[0]) != "out_row" {
		t.Fatalf("ReturningInto=%v", q.ReturningInto)
	}
	body, sig, _, err := svc.DBMethod(dbUnit)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sig, "outRow string, err error") {
		t.Errorf("returning signature missing named out result: %s", sig)
	}
	if strings.Contains(sig, "outRow string,") && strings.Contains(sig, ", outRow string)") {
		t.Errorf("out bind leaked as input param: %s", sig)
	}
	if !strings.Contains(body, "sql.Out{Dest: &outRow}") {
		t.Errorf("returning body missing sql.Out binding:\n%s", body)
	}
	if strings.Contains(body, "ExecContext(ctx, query, request") {
		t.Errorf("unexpected plain arg in returning body:\n%s", body)
	}
	if !strings.Contains(body, "RETURNING ROWID INTO :out_row") {
		t.Errorf("returning SQL clause dropped:\n%s", body)
	}
	// Controller captures the output and binds response from it.
	res, err := svc.DeterministicControllerRender("RetA", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Body, "outRow") {
		t.Errorf("controller did not consume returning output:\n%s", res.Body)
	}
	if !strings.Contains(res.Body, "NameFlg: outRow") && !strings.Contains(res.Body, "outRow.String") {
		t.Errorf("controller did not shape response from returning output:\n%s", res.Body)
	}
	if err := parseMethodBody(res.Body); err != nil {
		t.Errorf("returning controller body does not parse: %v\n%s", err, res.Body)
	}
	dbFile, err := svc.DBMethodsFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dbFile, `"database/sql"`) {
		t.Errorf("returning db file missing database/sql import:\n%s", dbFile)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "ret.go")
	if err := os.WriteFile(path, []byte(dbFile), 0o644); err != nil {
		t.Fatal(err)
	}
	targets := []sqlchk.Target{{Method: dbUnit.Name, QueryID: dbUnit.QueryIDs[0], Source: q.SQL}}
	results, err := sqlchk.CheckDBFile(path, targets)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != sqlchk.StatusMatch {
		t.Fatalf("returning sql fidelity mismatch: %+v\n%s", results, dbFile)
	}
}

const synTxSpanSrc = `void SVC_TXSPAN(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE ID = :c_id;
		tpbegin(0, 0);
		EXEC SQL SELECT B INTO :sql_b FROM T_B WHERE ID = :c_id;
		EXEC SQL UPDATE T_A SET V = :sql_b WHERE ID = :c_id;
		Fadd32(ptr_fml_Obuffer, FML_B_VAL, &sql_b, 0);
		tpcommit(0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestTxSpanMarksReadsAndWrites(t *testing.T) {
	m := &plan.Mapping{Service: "txspan", Module: "app/txspan",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxSpanA", Route: "/txspan/a"}}}
	svc, p := synDetService(t, synTxSpanSrc, m)
	// The inner SELECT B unit must take tx and render the tx read template.
	var foundSelectTx bool
	for _, u := range p.Units {
		if u.Kind != plan.KindDBMethod {
			continue
		}
		q := svc.Query(u.QueryIDs[0])
		if q == nil || q.Type != ir.QuerySelectSingle {
			continue
		}
		if strings.Contains(q.SQL, "T_B") {
			body, sig, _, err := svc.DBMethod(u)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(sig, "tx *sqlx.Tx") {
				t.Errorf("in-span read signature missing tx: %s", sig)
			}
			if !strings.Contains(body, "tx.GetContext(") {
				t.Errorf("in-span read did not use tx template:\n%s", body)
			}
			foundSelectTx = true
		}
	}
	if !foundSelectTx {
		t.Fatal("no inner tx read unit found")
	}
	res, err := svc.DeterministicControllerRender("TxSpanA", p)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TxWrapped || !strings.Contains(res.Body, "utils.ExecTransaction(") {
		t.Fatalf("controller missing ExecTransaction wrapper:\n%s", res.Body)
	}
	if !strings.Contains(res.Body, "c.store.GetTB(ctx, tx") {
		t.Errorf("in-span read call missing tx arg:\n%s", res.Body)
	}
	// SQL fidelity stays a match for every tx-variant method (the tx handle
	// changes execution, never the SQL text).
	dbFile, err := svc.DBMethodsFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var targets []sqlchk.Target
	for _, u := range p.Units {
		if u.Kind != plan.KindDBMethod || len(u.QueryIDs) == 0 {
			continue
		}
		q := svc.Query(u.QueryIDs[0])
		if q == nil {
			continue
		}
		targets = append(targets, sqlchk.Target{Method: u.Name, QueryID: u.QueryIDs[0], Source: q.SQL})
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "tx.go")
	if err := os.WriteFile(path, []byte(dbFile), 0o644); err != nil {
		t.Fatal(err)
	}
	results, err := sqlchk.CheckDBFile(path, targets)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Status != sqlchk.StatusMatch {
			t.Errorf("tx SQL fidelity not match for %s: %+v", r.Method, r)
		}
	}
	if !strings.Contains(res.Body, "c.store.UpdateTA(ctx, tx") {
		t.Errorf("in-span write call missing tx arg:\n%s", res.Body)
	}
	if err := parseMethodBody(res.Body); err != nil {
		t.Errorf("tx controller body does not parse: %v\n%s", err, res.Body)
	}
	method, err := svc.RenderControllerMethod("TxSpanA", res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(method, "func (c *txspanController) TxSpanA(ctx context.Context, request *models.TxSpanARequest) (data []*models.TxSpanAResponse, err error)") {
		t.Errorf("controller_method_tx not wired / response-slice incompatible:\n%s", method)
	}
	if !strings.Contains(method, "utils.ExecTransaction(") {
		t.Errorf("tx controller template dropped wrapper:\n%s", method)
	}
	if err := parseMethodFile(method); err != nil {
		t.Errorf("tx controller method does not parse: %v\n%s", err, method)
	}
}

const synRepeatSrc = `void SVC_REP(TPSVCINFO *rqst) {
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

func TestRepeatedOccurrenceModelsAndControllerLoop(t *testing.T) {
	m := &plan.Mapping{Service: "rep", Module: "app/rep",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "RepA", Route: "/rep/a"}}}
	svc, p := synDetService(t, synRepeatSrc, m)
	occ := ir.InferOccurrences(svc.Main, svc.source)
	o, ok := occ["FML_ITEM_CD"]
	if !ok || !o.Repeated {
		t.Fatalf("occurrence inference missed repeated field: %+v", occ)
	}
	model, err := svc.ModelFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(model, "ItemCd []string") {
		t.Errorf("models did not project repeated field as slice:\n%s", model)
	}
	res, err := svc.DeterministicControllerRender("RepA", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Body, "for _, v := range request.ItemCd") {
		t.Errorf("controller missing occurrence loop:\n%s", res.Body)
	}
	if !strings.Contains(res.Body, "resp.ItemCd = append(resp.ItemCd, v)") {
		t.Errorf("controller loop does not produce repeated slice:\n%s", res.Body)
	}
	if err := parseMethodBody(res.Body); err != nil {
		t.Errorf("repeated controller body does not parse: %v\n%s", err, res.Body)
	}
}

const synDerivedSrc = `void SVC_DERIVED(TPSVCINFO *rqst) {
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

func TestDerivedLocalFeedsStoreArgAndResponse(t *testing.T) {
	m := &plan.Mapping{Service: "derived", Module: "app/derived",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "DerivedA", Route: "/derived/a"}}}
	svc, p := synDetService(t, synDerivedSrc, m)
	res, err := svc.DeterministicControllerRender("DerivedA", p)
	if err != nil {
		t.Fatal(err)
	}
	body := res.Body
	if !strings.Contains(body, "request.ActiveFlg") || !strings.Contains(body, `"Y"`) || !strings.Contains(body, `"N"`) {
		t.Errorf("derived expression not resolved from request/count ternary:\n%s", body)
	}
	if !strings.Contains(body, "derivedFlag") {
		t.Errorf("derived local missing:\n%s", body)
	}
	if strings.Contains(body, `UpdateTSyn(ctx, tx, "")`) || strings.Contains(body, `UpdateTSyn(ctx, "")`) {
		t.Errorf("store call still passes zero value for derived local:\n%s", body)
	}
	if err := parseMethodBody(body); err != nil {
		t.Errorf("derived controller body does not parse: %v\n%s", err, body)
	}
}

func parseMethodBody(body string) error {
	src := "package controller\n\nfunc (c *xController) method(ctx context.Context, request *models.R) (data []*models.S, err error) {\n" + body + "\n}\n"
	_, err := parser.ParseFile(token.NewFileSet(), "body.go", src, 0)
	return err
}

func parseMethodFile(src string) error {
	_, err := parser.ParseFile(token.NewFileSet(), "method.go", "package controller\n\n"+src, 0)
	return err
}
