package gen

import (
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/templates"
)

func TestCharLiteralEscapingOctalAndHex(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`'\012'`, strconv.Quote("\n")},
		{`'\101'`, strconv.Quote("A")},
		{`'\0'`, strconv.Quote("\x00")},
		{`'\377'`, strconv.Quote("\xff")},
		{`'\x41'`, strconv.Quote("A")},
		{`'\x0a'`, strconv.Quote("\n")},
		{`'\x4142'`, strconv.Quote("B")},
		{`'\n'`, strconv.Quote("\n")},
		{`'\\'`, strconv.Quote("\\")},
		{`'\''`, strconv.Quote("'")},
	}
	for _, tc := range cases {
		got, ok := charLitToGoDet(tc.in)
		if !ok {
			t.Errorf("charLitToGoDet(%s) not ok", tc.in)
			continue
		}
		if got != tc.want {
			t.Errorf("charLitToGoDet(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, lit := range []string{`'\012'`, `'\101'`, `'\0'`, `'\377'`, `'\x41'`, `'\x4142'`, `'\\'`, `'\''`} {
		got, ok := charLitToGoDet(lit)
		if !ok {
			t.Fatalf("charLitToGoDet(%s) not ok", lit)
		}
		if _, err := strconv.Unquote(got); err != nil {
			t.Errorf("charLitToGoDet(%s) produced invalid Go literal %q: %v", lit, got, err)
		}
	}
}

func TestHelperStructModelsDeterministicValidFieldsAndTags(t *testing.T) {
	src := `
struct foo_bar {
	long first_field;
	char bad$name[4];
};
struct foo__bar {
	long second_field;
};
struct st_item {
	long item_cd;
	char ok_name[8];
};
`
	svc := &Service{source: src}
	defs := parseCStructDefs(src)
	if len(defs) != 3 || defs[0].name != "foo_bar" || defs[1].name != "foo__bar" {
		t.Fatalf("parseCStructDefs lost deterministic source order: %+v", defs)
	}
	p := &plan.Plan{FnHelpers: []plan.FnHelper{{Return: "*models.FooBar"}, {Return: "models.StItem"}}}
	a := svc.helperStructModels(p, map[string]bool{})
	b := svc.helperStructModels(p, map[string]bool{})
	if len(a) != 2 || len(b) != 2 {
		t.Fatalf("helper structs = %+v / %+v, want 2 each", a, b)
	}
	for i := range a {
		if a[i].Name != b[i].Name || len(a[i].Fields) != len(b[i].Fields) {
			t.Fatalf("helper struct rendering not deterministic at %d", i)
		}
		for j := range a[i].Fields {
			if a[i].Fields[j] != b[i].Fields[j] {
				t.Fatalf("helper field order not deterministic: %+v vs %+v", a[i], b[i])
			}
		}
	}
	if a[0].Name != "FooBar" || len(a[0].Fields) != 1 || a[0].Fields[0].Name != "FirstField" {
		t.Errorf("colliding C struct names did not pick first definition deterministically: %+v", a[0])
	}
	if a[1].Name != "StItem" || len(a[1].Fields) != 2 {
		t.Errorf("invalid C field name was not filtered: %+v", a[1])
	}
	// Model rendering omits empty struct tags (no bare ``).
	p2 := templates.NewEmbeddedProvider()
	out, err := p2.Render(templates.ModelFile, templates.ModelFileData{Package: "models", Structs: a})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "``") {
		t.Errorf("model file rendered an empty struct tag:\n%s", out)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "models.go", out, 0); err != nil {
		t.Errorf("helper struct model does not parse: %v\n%s", err, out)
	}
}

func TestRepeatedShapingUnmatchedDoesNotPickArbitraryRequestField(t *testing.T) {
	var sb strings.Builder
	ctx := &detShapeCtx{reqFields: map[string]templates.FieldSpec{
		"FML_ALPHA": {Name: "Alpha", Type: "[]string", Repeated: true, JSONTag: "FML_ALPHA"},
		"FML_ZETA":  {Name: "Zeta", Type: "[]string", Repeated: true, JSONTag: "FML_ZETA"},
	}}
	resp := []templates.FieldSpec{
		{Name: "Unmatched", Type: "[]string", Repeated: true, JSONTag: "FML_UNMATCHED"},
		{Name: "Matched", Type: "[]string", Repeated: true, JSONTag: "FML_ZETA"},
	}
	if !detEmitRepeatedShaping(&sb, resp, "Resp", ctx, nil, nil, nil) {
		t.Fatal("repeated shaping not emitted")
	}
	out := sb.String()
	if strings.Contains(out, "request.Alpha") {
		t.Errorf("unmatched repeated field picked arbitrary alphabetical request field:\n%s", out)
	}
	if !strings.Contains(out, "request.Zeta") {
		t.Errorf("matched repeated field did not copy same-tag request slice:\n%s", out)
	}
	if !strings.Contains(out, "repeated response field FML_UNMATCHED") {
		t.Errorf("unmatched repeated field lacks TODO:\n%s", out)
	}
}

func TestAsymmetricOccurrenceProjectsPerSide(t *testing.T) {
	src := `void SVC_ASYM(TPSVCINFO *rqst) {
	long l_cnt;
	long i;
	char c_m[16];
	char c_m2[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEM_CD);
	for (i = 0; i < l_cnt; i++) {
		Fadd32(ptr_fml_Obuffer, FML_MIXED_A, c_m, 0);
		Fget32(ptr_fml_Ibuffer, FML_MIXED_B, i, c_m2, 0);
	}
	Fget32(ptr_fml_Ibuffer, FML_MIXED_A, 0, c_m, 0);
	Fadd32(ptr_fml_Obuffer, FML_MIXED_B, c_m2, 0);
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`
	f, err := ir.ExtractSourceOpts([]byte(src), "SVC_ASYM.pc", ir.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	occ := ir.InferOccurrences(f, src)
	a := occ["FML_MIXED_A"]
	if a.GetRepeated || !a.AddRepeated {
		t.Errorf("MIXED_A occurrence=%+v want scalar request + repeated response", a)
	}
	b := occ["FML_MIXED_B"]
	if !b.GetRepeated || b.AddRepeated {
		t.Errorf("MIXED_B occurrence=%+v want repeated request + scalar response", b)
	}
	ops := []ir.FmlOp{
		{Kind: ir.FmlGet, Field: "FML_MIXED_A", Target: "c_m"},
		{Kind: ir.FmlGet, Field: "FML_MIXED_B", Target: "c_m2"},
		{Kind: ir.FmlAdd, Field: "FML_MIXED_A", Target: "c_m"},
		{Kind: ir.FmlAdd, Field: "FML_MIXED_B", Target: "c_m2"},
	}
	req := contractFieldsOcc(ops, ir.FmlGet, occ)
	resp := contractFieldsOcc(ops, ir.FmlAdd, occ)
	if len(req) != 2 || len(resp) != 2 {
		t.Fatalf("contract fields req=%v resp=%v", req, resp)
	}
	if req[0].Name != "MixedA" || req[0].Type != "string" || req[0].Repeated {
		t.Errorf("asymmetric request field A should be scalar: %+v", req[0])
	}
	if req[1].Name != "MixedB" || req[1].Type != "[]string" || !req[1].Repeated {
		t.Errorf("asymmetric request field B should be repeated: %+v", req[1])
	}
	if resp[0].Name != "MixedA" || resp[0].Type != "[]string" || !resp[0].Repeated {
		t.Errorf("asymmetric response field A should be repeated: %+v", resp[0])
	}
	if resp[1].Name != "MixedB" || resp[1].Type != "string" || resp[1].Repeated {
		t.Errorf("asymmetric response field B should be scalar: %+v", resp[1])
	}
}
