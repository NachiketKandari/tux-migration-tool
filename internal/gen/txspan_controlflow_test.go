package gen

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
)

const synTxEarlyCommitSrc = `void SVC_TXEARLY(TPSVCINFO *rqst) {
	char c_mode;
	long l_x;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode != 0) {
		tpbegin(0);
		EXEC SQL SELECT A INTO :l_x FROM T_A WHERE ID = 1;
		if (c_mode == 'A') {
			tpcommit(0);
			tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
		}
		EXEC SQL UPDATE T_B SET V = :l_x WHERE ID = 1;
		tpcommit(0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestSourceTxSpansEarlyCommitCoversSurvivingPath(t *testing.T) {
	m := &plan.Mapping{Service: "txearly", Module: "app/txearly",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxEarly", Route: "/tx/early"}}}
	svc, p := synDetService(t, synTxEarlyCommitSrc, m)
	spans := svc.sourceTxSpans(1, 0)
	if len(spans) != 1 {
		t.Fatalf("spans=%v, want one conservative early-commit span", spans)
	}
	if spans[0][0] >= spans[0][1] {
		t.Fatalf("invalid span %v", spans[0])
	}
	// Both the in-span read and the post-early-commit write must take tx.
	for _, u := range p.Units {
		if u.Kind != plan.KindDBMethod {
			continue
		}
		q := svc.Query(u.QueryIDs[0])
		if q == nil {
			continue
		}
		if !strings.Contains(q.SQL, "T_A") && !strings.Contains(q.SQL, "T_B") {
			continue
		}
		_, sig, _, err := svc.DBMethod(u)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sig, "tx *sqlx.Tx") {
			t.Errorf("query %s (line %d) missing tx handle after early commit: %s", q.ID, q.StartLine, sig)
		}
	}
	body, err := svc.DeterministicControllerBody("TxEarly", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "utils.ExecTransaction(") {
		t.Errorf("controller missing ExecTransaction wrapper:\n%s", body)
	}
	if !strings.Contains(body, "UpdateTB(ctx, tx") {
		t.Errorf("post-early-commit write call missing tx arg:\n%s", body)
	}
}

const synTxMultiSpanSrc = `void SVC_TXMULTI(TPSVCINFO *rqst) {
	char c_mode;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode != 0) {
		if (c_mode == 'A') {
			tpbegin(0);
			EXEC SQL UPDATE T_A SET V = 1 WHERE X = 1;
			tpcommit(0);
		} else {
			tpbegin(0);
			EXEC SQL UPDATE T_B SET V = 1 WHERE X = 1;
			tpcommit(0);
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestSourceTxSpansBranchSeparatePairs(t *testing.T) {
	m := &plan.Mapping{Service: "txmulti", Module: "app/txmulti",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxMulti", Route: "/tx/multi"}}}
	svc, _ := synDetService(t, synTxMultiSpanSrc, m)
	spans := svc.sourceTxSpans(1, 0)
	if len(spans) != 2 {
		t.Fatalf("spans=%v, want two branch-local begin→commit spans", spans)
	}
	if spans[0][1] >= spans[1][0] {
		t.Fatalf("branch spans overlap: %v", spans)
	}
	for _, sp := range spans {
		if sp[0]+1 >= sp[1] {
			t.Errorf("branch span too short: %v", sp)
		}
	}
}

const synTxSequentialSrc = `void SVC_TXSEQ(TPSVCINFO *rqst) {
	char c_mode;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode != 0) {
		tpbegin(0);
		EXEC SQL UPDATE T_A SET V = 1 WHERE X = 1;
		tpcommit(0);
		tpbegin(0);
		EXEC SQL UPDATE T_B SET V = 1 WHERE X = 1;
		tpcommit(0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestSourceTxSpansSequentialTransactionsNotBridged(t *testing.T) {
	m := &plan.Mapping{Service: "txseq", Module: "app/txseq",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxSeq", Route: "/tx/seq"}}}
	svc, p := synDetService(t, synTxSequentialSrc, m)
	spans := svc.sourceTxSpans(1, 0)
	if len(spans) != 2 {
		t.Fatalf("spans=%v, want two sequential spans", spans)
	}
	if spans[0][1] >= spans[1][0] {
		t.Fatalf("sequential spans merged: %v", spans)
	}
	// Both updates sit inside their own begin→commit span.
	for _, u := range p.Units {
		if u.Kind != plan.KindDBMethod {
			continue
		}
		q := svc.Query(u.QueryIDs[0])
		if q == nil || q.Type != ir.QueryUpdate {
			continue
		}
		_, sig, _, err := svc.DBMethod(u)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sig, "tx *sqlx.Tx") {
			t.Errorf("update %s not tx: %s", q.ID, sig)
		}
	}
}

const synTxBlockCommentSrc = `void SVC_TXCMT(TPSVCINFO *rqst) {
	char c_mode;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode != 0) {
		/*
		   tpbegin(0);
		   tpcommit(0);
		*/
		/* tpbegin(0); */ /* tpcommit(0); */
		EXEC SQL UPDATE T_A SET V = 1 WHERE X = 1;
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestSourceTxSpansIgnoreBlockComments(t *testing.T) {
	m := &plan.Mapping{Service: "txcmt", Module: "app/txcmt",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxCmt", Route: "/tx/cmt"}}}
	svc, p := synDetService(t, synTxBlockCommentSrc, m)
	if spans := svc.sourceTxSpans(1, 0); len(spans) != 0 {
		t.Fatalf("block-commented tx calls produced spans: %v", spans)
	}
	for _, u := range p.Units {
		if u.Kind != plan.KindDBMethod {
			continue
		}
		q := svc.Query(u.QueryIDs[0])
		if q == nil || q.Type != ir.QueryUpdate {
			continue
		}
		if svc.QueryUsesTx(u.QueryIDs[0], q, false) {
			t.Errorf("commented tx call marked update as tx (query %s)", q.ID)
		}
	}
}
