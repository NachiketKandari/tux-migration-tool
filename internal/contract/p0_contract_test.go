package contract

import (
	"reflect"
	"testing"

	"tux-migration-tool/internal/ir"
)

func TestQueryUnitForReturningSplitsInputsAndOutputs(t *testing.T) {
	q := &ir.Query{
		ID: "q1", Type: ir.QueryUpdate,
		SQL:           `UPDATE T_SYN SET V = :in_v WHERE ID = : in_id RETURNING ROWID INTO :out_row`,
		Binds:         []string{"in_v", "in_id", "out_row"},
		ReturningInto: []string{"out_row"},
	}
	u := QueryUnitFor(q, map[string]ir.HostVar{"in_v": {Name: "in_v"}, "in_id": {Name: "in_id"}, "out_row": {Name: "out_row"}}, false)
	if got, want := u.Binds, []string{"in_v", "in_id"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Binds=%v want %v", got, want)
	}
	if len(u.Params) != 2 {
		t.Fatalf("Params=%+v want only input binds", u.Params)
	}
	if len(u.ReturningInto) != 1 || u.ReturningInto[0].HostVar != "out_row" || u.ReturningInto[0].Kind != FieldOutput {
		t.Fatalf("ReturningInto=%+v", u.ReturningInto)
	}
	for _, p := range u.Params {
		if p.HostVar == "out_row" {
			t.Errorf("returning output leaked into Params: %+v", u.Params)
		}
	}
}

func TestContractRepeatedFieldMetadata(t *testing.T) {
	ops := []ir.FmlOp{
		{Kind: ir.FmlGet, Field: "FML_ITEM_CD", Target: "c_item", Line: 5},
		{Kind: ir.FmlAdd, Field: "FML_ITEM_CD", Target: "c_item", Line: 6},
	}
	occ := map[string]ir.Occurrence{
		"FML_ITEM_CD": {Field: "FML_ITEM_CD", Repeated: true, Foccur: true, CountVar: "l_cnt"},
	}
	req, resp := contractFromOpsOcc(ops, occ)
	if len(req.Fields) != 1 || !req.Fields[0].Repeated {
		t.Fatalf("request repeated metadata missing: %+v", req.Fields)
	}
	if len(resp.Fields) != 1 || !resp.Fields[0].Repeated {
		t.Fatalf("response repeated metadata missing: %+v", resp.Fields)
	}
}
