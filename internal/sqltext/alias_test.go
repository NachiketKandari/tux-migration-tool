package sqltext

import (
	"reflect"
	"strings"
	"testing"
)

func TestSelectItemsQuotedAliases(t *testing.T) {
	sql := `SELECT NULL "Total Amt", NVL(COL_A,' ') "Flag Name", COUNT(*) AS "Row Count", BARE_COL, T2."Mixed Name", NVL(COL_B,'x') FROM T`
	items := SelectItems(sql)
	if len(items) != 6 {
		t.Fatalf("SelectItems len=%d items=%#v", len(items), items)
	}
	wantComputed := []bool{false, false, false, false, false, true}
	for i, want := range wantComputed {
		if got := IsComputedItem(items[i]); got != want {
			t.Errorf("IsComputedItem(%q)=%v want %v", items[i], got, want)
		}
	}
	labels := []string{"Total Amt", "Flag Name", "Row Count", "BARE_COL", "Mixed Name", ""}
	for i, want := range labels {
		got, ok := SelectItemLabel(items[i])
		if want == "" {
			if ok {
				t.Errorf("SelectItemLabel(%q)=(%q,true), want unlabelable computed", items[i], got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("SelectItemLabel(%q)=(%q,%v), want (%q,true)", items[i], got, ok, want)
		}
	}
}

func TestInjectAliasesSkipsQuotedAliases(t *testing.T) {
	sql := `SELECT NULL "Total Amt", NVL(COL_A,' ') "Flag Name", COUNT(*) AS "Row Count", COL_B, NVL(COL_C,'y') FROM T WHERE X = 1`
	aliases := map[int]string{0: "TUXC_S_Q_1", 1: "TUXC_S_Q_2", 2: "TUXC_S_Q_3", 4: "TUXC_S_Q_5"}
	got := InjectAliases(sql, aliases)
	for _, forbidden := range []string{`"Total Amt" AS`, `"Flag Name" AS`, `"Row Count" AS`} {
		if strings.Contains(got, forbidden) {
			t.Errorf("double alias %q in:\n%s", forbidden, got)
		}
	}
	if !strings.Contains(got, `NVL(COL_C,'y') AS TUXC_S_Q_5 FROM T`) {
		t.Errorf("missing injected alias on unaliased computed item:\n%s", got)
	}
	// Idempotent: a second pass changes nothing.
	if again := InjectAliases(got, aliases); again != got {
		t.Errorf("InjectAliases not idempotent:\n%s\n---\n%s", got, again)
	}
}

func TestReturningInputBinds(t *testing.T) {
	sql := `UPDATE T SET V = :in_v WHERE ID = : in_id RETURNING ROWID INTO :out_row`
	if got := ReturningInto(sql); !reflect.DeepEqual(got, []string{"out_row"}) {
		t.Fatalf("ReturningInto=%v", got)
	}
	if got := ExecutableBinds(sql); !reflect.DeepEqual(got, []string{"in_v", "in_id", "out_row"}) {
		t.Fatalf("ExecutableBinds=%v", got)
	}
	if got := InputBinds(sql); !reflect.DeepEqual(got, []string{"in_v", "in_id"}) {
		t.Fatalf("InputBinds=%v", got)
	}
	canon := CanonicalSQL(sql)
	if !strings.Contains(canon, "RETURNING") || !strings.Contains(canon, ":out_row") {
		t.Fatalf("CanonicalSQL dropped RETURNING INTO:\n%s", canon)
	}
}
