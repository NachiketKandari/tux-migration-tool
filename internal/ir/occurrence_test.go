package ir

import "testing"

func TestInferOccurrencesFoccurLoop(t *testing.T) {
	src := `void SVC_SYN(TPSVCINFO *rqst) {
	long l_cnt;
	long i;
	char c_item[16];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	l_cnt = Foccur32(ptr_fml_Ibuffer, FML_ITEM_CD);
	for (i = 0; i < l_cnt; i++) {
		Fget32(ptr_fml_Ibuffer, FML_ITEM_CD, i, c_item, 0);
		Fadd32(ptr_fml_Obuffer, FML_ITEM_OUT, c_item, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`
	f, err := ExtractSourceOpts([]byte(src), "SVC_SYN.pc", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	occ := InferOccurrences(f, src)
	for _, field := range []string{"FML_ITEM_CD", "FML_ITEM_OUT"} {
		o, ok := occ[field]
		if !ok || !o.Repeated {
			t.Errorf("field %s occurrence=%+v want repeated", field, o)
		}
	}
	if o := occ["FML_ITEM_CD"]; o.Foccur != true || o.CountVar != "l_cnt" || o.LoopLine != 8 {
		t.Errorf("FML_ITEM_CD metadata=%+v", o)
	}
}

func TestInferOccurrencesAsymmetricRequestResponse(t *testing.T) {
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
	f, err := ExtractSourceOpts([]byte(src), "SVC_ASYM.pc", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	occ := InferOccurrences(f, src)
	a := occ["FML_MIXED_A"]
	if a.GetRepeated || !a.AddRepeated || !a.Repeated {
		t.Errorf("MIXED_A occurrence=%+v want scalar request / repeated response", a)
	}
	b := occ["FML_MIXED_B"]
	if !b.GetRepeated || b.AddRepeated || !b.Repeated {
		t.Errorf("MIXED_B occurrence=%+v want repeated request / scalar response", b)
	}
}
