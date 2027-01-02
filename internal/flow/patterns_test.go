package flow

import (
	"testing"

	"tux-migration-tool/internal/ir"
)

const syntheticErrOpPatternSrc = `void SYN_PAT(TPSVCINFO *rqst) {
	char c_flag;
	char c_out[8];
	long i;
	long i_err[4];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_FLAG_FLG, 0, &c_flag, 0);
	for (i = 0; i < 4; i++) {
		if (i_err[i] == -1) {
			Fadd32(ptr_fml_Obuffer, FML_ERR_MSG, c_out, 0);
			tpreturn(TPFAIL, 0L, ptr_fml_Ibuffer, 0L, 0);
		}
	}
	for (i = 0; i < 10; i++) {
		if (c_flag == 'A') {
			if (i_err[i] == -1) {
				Fadd32(ptr_fml_Obuffer, FML_OUT, c_out, 0);
			}
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestErrOpLoopHintRequiresDirectResultCheckShape(t *testing.T) {
	f, err := ir.ExtractSourceOpts([]byte(syntheticErrOpPatternSrc), "SYN_PAT.pc", ir.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := TreeFor(syntheticErrOpPatternSrc, f)
	if err != nil {
		t.Fatal(err)
	}
	var loops []*Node
	walkNodes(tree.Root, func(n *Node) {
		if n.Kind == KindLoop {
			loops = append(loops, n)
		}
	})
	if len(loops) != 2 {
		t.Fatalf("got %d loops, want 2", len(loops))
	}
	hints := Match(tree)
	hintAt := func(line int) map[HintKind]bool {
		out := map[HintKind]bool{}
		for _, h := range hints {
			if h.Line == line {
				out[h.Kind] = true
			}
		}
		return out
	}
	direct := loops[0]
	if !isErrOpLoop(direct) || !hintAt(direct.Line)[HintErrOpLoop] {
		t.Errorf("direct result-check loop at line %d was not classified as err-op loop", direct.Line)
	}
	outer := loops[1]
	if isErrOpLoop(outer) {
		t.Errorf("outer business loop at line %d misclassified as err-op loop", outer.Line)
	}
	if hintAt(outer.Line)[HintErrOpLoop] {
		t.Errorf("outer business loop at line %d received HintErrOpLoop", outer.Line)
	}
}

func TestErrOpLoopNodeRequiresForAndDirectBranch(t *testing.T) {
	direct := &Node{
		Kind: KindLoop, Sub: "for", Line: 1, EndLine: 5,
		Children: []*Node{{
			Kind: KindBranch, Line: 2, EndLine: 4, Cond: "i_err[i] == -1",
		}},
	}
	if !isErrOpLoop(direct) {
		t.Errorf("direct for loop with indexed -1 branch should classify")
	}
	notFor := &Node{
		Kind: KindLoop, Sub: "while", Line: 1, EndLine: 5, Cond: "1",
		Children: []*Node{{
			Kind: KindBranch, Line: 2, EndLine: 4, Cond: "i_err[i] == -1",
		}},
	}
	if isErrOpLoop(notFor) {
		t.Errorf("non-for loop should not classify as err-op loop")
	}
	nested := &Node{
		Kind: KindLoop, Sub: "for", Line: 1, EndLine: 8,
		Children: []*Node{{
			Kind: KindBranch, Line: 2, EndLine: 7, Cond: "c_flag == 'A'",
			Children: []*Node{{
				Kind: KindBranch, Line: 3, EndLine: 6, Cond: "i_err[i] == -1",
			}},
		}},
	}
	if isErrOpLoop(nested) {
		t.Errorf("for loop with only a nested indexed -1 branch should not classify")
	}
}
