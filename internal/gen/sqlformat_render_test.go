package gen

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
)

const synSQLFormatSrc = `void SVC_FMT(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ID_CD, 0, c_id, 0);
	if (c_id[0] != 0) {
		EXEC SQL UPDATE T_SYN SET V = :c_id, W = :c_id WHERE ID = :c_id;
		EXEC SQL SELECT A, B INTO :sql_a, :sql_b FROM T_SYN, T_SYN2 WHERE ID = :c_id AND FLAG = 'Y' GROUP BY A, B ORDER BY A DESC, B;
		Fadd32(ptr_fml_Obuffer, FML_A_CD, &sql_a, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

// TestDBRenderFormatsQueriesAndOwnsErrorLogging pins the render site:
// DBMethod formats emitted SQL (UPDATE SET host line, FROM/GROUP/ORDER lists)
// and DB templates log their own failures at Error with context.
func TestDBRenderFormatsQueriesAndOwnsErrorLogging(t *testing.T) {
	m := &plan.Mapping{Service: "fmt", Module: "app/fmt",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "FmtA", Route: "/fmt/a"}}}
	svc, p := synDetService(t, synSQLFormatSrc, m)

	var sawUpdate, sawSelect bool
	for _, u := range p.Units {
		if u.Kind != plan.KindDBMethod || len(u.QueryIDs) == 0 {
			continue
		}
		q := svc.Query(u.QueryIDs[0])
		if q == nil {
			continue
		}
		body, _, _, err := svc.DBMethod(u)
		if err != nil {
			t.Fatal(err)
		}
		switch q.Type {
		case ir.QueryUpdate:
			sawUpdate = true
			if !strings.Contains(body, "UPDATE T_SYN SET V = :c_id,\n    W = :c_id\nWHERE ID = :c_id") {
				t.Errorf("UPDATE/SET layout not formatted:\n%s", body)
			}
		case ir.QuerySelectSingle:
			sawSelect = true
			want := "SELECT\n    A,\n    B\nFROM T_SYN,\n    T_SYN2\nWHERE ID = :c_id\n    AND FLAG = 'Y'\nGROUP BY A,\n    B\nORDER BY A DESC,\n    B"
			if !strings.Contains(body, want) {
				t.Errorf("SELECT clause list layout not formatted:\n%s", body)
			}
		}
		if strings.Contains(body, "Debug(fmt.Sprintf") || strings.Contains(body, ".Error(sql.ErrNoRows.Error())") {
			t.Errorf("rendered DB method has non-Error/unstructured failure log:\n%s", body)
		}
	}
	if !sawUpdate || !sawSelect {
		t.Fatalf("synthetics missing update/select units: update=%v select=%v", sawUpdate, sawSelect)
	}
}
