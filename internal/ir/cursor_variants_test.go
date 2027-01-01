package ir

import "testing"

const syntheticCursorVariantsSrc = `void SYNTH_ENTRY(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		EXEC SQL EXECUTE BEGIN OPEN :cur_items FOR SELECT ITEM_A, ITEM_B INTO :h_a, :h_b FROM T_SYNTH_A WHERE K = :h_key; END; END-EXEC;
	} else if (c_mode == 'B') {
		EXEC SQL EXECUTE BEGIN OPEN :cur_items FOR SELECT ITEM_C INTO :h_c FROM T_SYNTH_B WHERE K = :h_key; END; END-EXEC;
	} else {
		EXEC SQL EXECUTE BEGIN OPEN :cur_items FOR SELECT ITEM_D INTO :h_d FROM T_SYNTH_C WHERE K = :h_key; END; END-EXEC;
	}
	for (i = 0; i < 10; i++) {
		EXEC SQL FETCH :cur_items INTO :h_a, :h_b;
		if (sqlca.sqlcode != 0) break;
		Fadd32(ptr_fml_Obuffer, FML_ITEM, &h_a, 0);
	}
	EXEC SQL CLOSE :cur_items;
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestFlattenedCursorVariantsMetadata(t *testing.T) {
	f, err := ExtractSourceOpts([]byte(syntheticCursorVariantsSrc), "synthetic.pc", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	var got []*Query
	for _, q := range f.Queries {
		if q.CursorFlattened && q.CursorName == "cur_items" {
			got = append(got, q)
		}
	}
	if len(got) != 3 {
		t.Fatalf("got %d cursor variants, want 3 (queries=%+v)", len(got), f.Queries)
	}
	ids := map[string]bool{}
	for i, q := range got {
		if q.CursorGroup != "cur_items" {
			t.Errorf("variant %d group=%q want cur_items", i+1, q.CursorGroup)
		}
		if q.CursorVariant != i+1 {
			t.Errorf("variant %d index=%d want %d", i+1, q.CursorVariant, i+1)
		}
		if q.CursorWindowStart != q.StartLine || q.CursorWindowEnd <= q.CursorWindowStart {
			t.Errorf("variant %d window=%d..%d start=%d", i+1, q.CursorWindowStart, q.CursorWindowEnd, q.StartLine)
		}
		if ids[q.ID] {
			t.Errorf("duplicate query id %q", q.ID)
		}
		ids[q.ID] = true
		if q.SQL == "" {
			t.Errorf("variant %d has empty SQL", i+1)
		}
	}
	if got[0].StartLine >= got[1].StartLine || got[1].StartLine >= got[2].StartLine {
		t.Errorf("variants not in source order: %d %d %d", got[0].StartLine, got[1].StartLine, got[2].StartLine)
	}
}
