package templates

import (
	"strings"
	"testing"
)

// assertErrorBlocksLogAtErrorLevel walks every `if err != nil` error branch in
// a rendered DB method and pins that it logs at Error level with structured
// error context (zap.Error(...)), never at Debug.
func assertErrorBlocksLogAtErrorLevel(t *testing.T, name, out string) {
	t.Helper()
	seen := 0
	for offset := 0; ; {
		i := strings.Index(out[offset:], "if err != nil")
		if i < 0 {
			break
		}
		i += offset
		rest := out[i:]
		// The branch always ends at its first return statement.
		ret := strings.Index(rest, "return ")
		if ret < 0 {
			t.Fatalf("%s: error branch without return:\n%s", name, rest)
		}
		// Include the return line to keep the check bounded to this branch.
		end := strings.IndexByte(rest[ret:], '\n')
		if end >= 0 {
			end = ret + end
		} else {
			end = len(rest)
		}
		block := rest[:end]
		if !strings.Contains(block, ".Error(") {
			t.Errorf("%s: error branch does not log at Error level:\n%s", name, block)
		}
		if !strings.Contains(block, "zap.Error(") {
			t.Errorf("%s: error branch lacks zap.Error context:\n%s", name, block)
		}
		if strings.Contains(block, ".Debug(") {
			t.Errorf("%s: error branch logs at Debug level:\n%s", name, block)
		}
		seen++
		offset = i + 4
	}
	if seen == 0 {
		t.Fatalf("%s: rendered method has no error branch:\n%s", name, out)
	}
}

func TestDBMethodTemplatesLogTheirOwnFailures(t *testing.T) {
	p := NewEmbeddedProvider()
	base := DBMethodData{
		Receiver: "s", StoreType: "store", Name: "DmlSyn", CtxName: "ctx",
		Params:     []ParamSpec{{Name: "id", Type: "string"}},
		Query:      "UPDATE T_SYN SET V = :id WHERE ID = :id",
		SuccessMsg: "DmlSyn executed successfully",
	}
	returning := base
	returning.Params = []ParamSpec{{Name: "id", Type: "string"}}
	returning.Outputs = []ParamSpec{{Name: "outVal", Type: "string"}}
	returning.Returning = true
	returning.TxParam = true
	returning.Query = "UPDATE T_SYN SET V = :id WHERE ID = :id RETURNING V INTO :out_val"

	cases := []struct {
		id   ID
		data DBMethodData
	}{
		{DBMethodDMLPlain, base},
		{DBMethodDMLPlain, returning},
		{DBMethodInsertTx, base},
		{DBMethodInsertTx, returning},
		{DBMethodUpdateTx, base},
		{DBMethodUpdateTx, returning},
		{DBMethodDeleteTx, base},
		{DBMethodDeleteTx, returning},
		{DBMethodMerge, base},
		{DBMethodMerge, returning},
		{DBMethodSelectSingle, base},
		{DBMethodSelectSingleTx, DBMethodData{
			Receiver: "s", StoreType: "store", Name: "GetSyn", CtxName: "ctx",
			Params:  []ParamSpec{{Name: "id", Type: "string"}},
			Query:   "SELECT V FROM T_SYN WHERE ID = :id",
			RowType: "models.SynRow", VarName: "synRow", TxParam: true,
		}},
		{DBMethodSelectMulti, DBMethodData{
			Receiver: "s", StoreType: "store", Name: "ListSyn", CtxName: "ctx",
			Params: []ParamSpec{{Name: "id", Type: "string"}},
			Query:  "SELECT V FROM T_SYN WHERE ID = :id",
			Multi:  true, RowType: "models.SynRow", VarName: "synRows",
		}},
	}
	for _, tc := range cases {
		name := string(tc.id)
		if tc.data.Returning {
			name += "/returning"
		}
		t.Run(name, func(t *testing.T) {
			out, err := p.Render(tc.id, tc.data)
			if err != nil {
				t.Fatal(err)
			}
			assertErrorBlocksLogAtErrorLevel(t, name, out)
			if strings.Contains(out, ".Debug(fmt.Sprintf(") {
				t.Errorf("%s logs DB errors with Debug/fmt.Sprintf:\n%s", name, out)
			}
			if strings.Contains(out, `.Error(sql.ErrNoRows.Error())`) {
				t.Errorf("%s logs zero-row error without structured context:\n%s", name, out)
			}
		})
	}

	// Zero-rows failure paths for insert/update/delete/plain DML/merge must
	// also be logged at Error level with the sql.ErrNoRows context.
	for _, id := range []ID{DBMethodInsertTx, DBMethodUpdateTx, DBMethodDeleteTx, DBMethodDMLPlain, DBMethodMerge} {
		data := base
		if id == DBMethodDeleteTx || id == DBMethodInsertTx || id == DBMethodUpdateTx {
			data.TxParam = true
		}
		if id == DBMethodDeleteTx {
			data.Returning = true
			data.Outputs = []ParamSpec{{Name: "outVal", Type: "string"}}
			data.Query = "DELETE FROM T_SYN WHERE ID = :id RETURNING V INTO :out_val"
		}
		out, err := p.Render(id, data)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if !strings.Contains(out, `logger.Log(ctx).Error("no rows affected", zap.Error(sql.ErrNoRows))`) {
			t.Errorf("%s zero-row path not logged at Error with context:\n%s", id, out)
		}
	}
}

func TestHandlerTemplateDoesNotLogLowerLayerErrors(t *testing.T) {
	p := NewEmbeddedProvider()
	out, err := p.Render(HandlerMethod, HandlerMethodData{
		StructName: "synHandler", Name: "SubmitSyn", RequestType: "models.SubmitSynRequest",
		Receiver: "h", CtxName: "ctx", ControllerField: "controller",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "gCtx.FailureJSON(err)") {
		t.Errorf("handler must delegate transport error response:\n%s", out)
	}
	for _, forbidden := range []string{".Error(", ".Warn(", "zap.Error(", "log.Printf", "log.Print"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("handler logs lower-layer error via %q:\n%s", forbidden, out)
		}
	}
}

func TestControllerTemplatesDoNotLogLowerLayerErrors(t *testing.T) {
	p := NewEmbeddedProvider()
	cases := []struct {
		id   ID
		data any
	}{
		{ControllerMethod, ControllerMethodData{
			StructName: "synController", Name: "SubmitSyn", Receiver: "c", CtxName: "ctx",
			RequestType: "models.SubmitSynRequest", ResponseType: "models.SubmitSynResponse",
			Body: "if err := c.store.UpdateSyn(ctx, request.Id); err != nil {\n\treturn nil, err\n}\nreturn data, nil",
		}},
		{ControllerMethodTx, ControllerTxMethodData{
			Receiver: "c", StructName: "synController", Name: "SubmitSyn", CtxName: "ctx",
			RequestType: "models.SubmitSynRequest", ResponseType: "models.SubmitSynResponse",
			PreFlow:  "var row models.SynRow",
			TxBody:   "if err := c.store.UpdateSyn(ctx, tx, request.Id); err != nil { return err }",
			PostFlow: "data = append(data, &models.SubmitSynResponse{Id: row.Id})\nreturn data, nil",
		}},
	}
	for _, tc := range cases {
		out, err := p.Render(tc.id, tc.data)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{".Error(", ".Warn(", "zap.Error("} {
			if strings.Contains(out, forbidden) {
				t.Errorf("%s logs lower-layer errors via %q:\n%s", tc.id, forbidden, out)
			}
		}
		// Only the start/end Debug boundaries are allowed; body errors are
		// returned, never logged again.
		logLines := 0
		for _, line := range strings.Split(out, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.Contains(trimmed, "logger.Log(") {
				logLines++
				if !strings.Contains(trimmed, ".Debug(") {
					t.Errorf("%s has non-Debug logger call %q", tc.id, trimmed)
				}
			}
		}
		if logLines != 2 {
			t.Errorf("%s logger call count = %d, want 2 start/end Debug calls:\n%s", tc.id, logLines, out)
		}
	}
}
