package ledger

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSetOutcomeFailedWithPlaceholderCountsBothAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	l, err := Load(dir, "svc")
	if err != nil {
		t.Fatal(err)
	}
	l.Get("u1", "controller_method", "GetA")
	l.SetOutcome("u1", StatusFailed, "llm rejected", true, "controller/svc.go")
	l.Get("u2", "controller_method", "GetB")
	l.Set("u2", StatusPlaceholder, "deterministic gate failed", "controller/svc.go")
	l.Get("u3", "db_method", "GetOne")
	l.Set("u3", StatusAppended, "", "db/svc.go")
	if err := l.Save(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "svc.ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded Ledger
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if e := decoded.Units["u1"]; e == nil || e.Status != StatusFailed || !e.Placeholder {
		t.Fatalf("failed+placeholder entry did not round-trip: %+v", e)
	}
	if e := decoded.Units["u2"]; e == nil || e.Status != StatusPlaceholder || !e.Placeholder {
		t.Fatalf("placeholder status must imply placeholder flag: %+v", e)
	}
	appended, failed, _, _, placeholders, _ := decoded.Counts()
	if appended != 1 || failed != 1 || placeholders != 2 {
		t.Fatalf("counts appended=%d failed=%d placeholders=%d want 1/1/2", appended, failed, placeholders)
	}
	// A later successful transition clears the placeholder outcome flag.
	decoded.Set("u1", StatusAppended, "", "controller/svc.go")
	_, failed, _, _, placeholders, _ = decoded.Counts()
	if failed != 0 || placeholders != 1 {
		t.Fatalf("successful transition did not clear placeholder: failed=%d placeholders=%d", failed, placeholders)
	}
}
