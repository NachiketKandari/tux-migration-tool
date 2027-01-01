package gen

import (
	"testing"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
)

func TestRowShapeSignatureIncludesComputedAliases(t *testing.T) {
	m := &plan.Mapping{Service: "syn"}
	computed := &ir.Query{
		ID:       "q1",
		Type:     ir.QuerySelectSingle,
		SQL:      "SELECT NVL(A, 0) INTO :sql_x FROM T_SYN WHERE ID = :b1",
		RowShape: []string{"sql_x"},
	}
	bare := &ir.Query{
		ID:       "q2",
		Type:     ir.QuerySelectSingle,
		SQL:      "SELECT X INTO :sql_x FROM T_SYN WHERE ID = :b1",
		RowShape: []string{"sql_x"},
	}
	svc := &Service{Mapping: m}
	sigComputed, err := svc.RowShapeSignature("q1", computed)
	if err != nil {
		t.Fatalf("computed signature: %v", err)
	}
	sigBare, err := svc.RowShapeSignature("q2", bare)
	if err != nil {
		t.Fatalf("bare signature: %v", err)
	}
	if sigComputed == sigBare {
		t.Fatalf("same RowShape with different db tags produced identical signatures: %q", sigComputed)
	}

	again, err := RowShapeSignatureFor(m, "q1", computed)
	if err != nil || again != sigComputed {
		t.Fatalf("RowShapeSignatureFor = %q, %v; want %q", again, err, sigComputed)
	}

	// Identical SQL/shape under the same key yields the same signature.
	same := &ir.Query{
		ID:       "q1",
		Type:     ir.QuerySelectSingle,
		SQL:      "SELECT NVL(A, 0) INTO :sql_x FROM T_SYN WHERE ID = :b1",
		RowShape: []string{"sql_x"},
	}
	sigSame, err := RowShapeSignatureFor(m, "q1", same)
	if err != nil || sigSame != sigComputed {
		t.Fatalf("identical query signature = %q, %v; want %q", sigSame, err, sigComputed)
	}
}

func TestRowShapeSignatureEmptyShapeErrors(t *testing.T) {
	q := &ir.Query{ID: "q1", Type: ir.QuerySelectSingle, SQL: "SELECT A FROM T"}
	if _, err := RowShapeSignatureFor(&plan.Mapping{Service: "syn"}, "q1", q); err == nil {
		t.Fatal("expected error for empty row shape")
	}
}
