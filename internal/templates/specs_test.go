package templates

import (
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

func parseTemplateGo(t *testing.T, name, src string) {
	t.Helper()
	if _, err := parser.ParseFile(token.NewFileSet(), name, src, 0); err != nil {
		t.Errorf("%s does not parse: %v\n%s", name, err, src)
	}
}

func TestDBMethodReturningTemplateUsesSQLOut(t *testing.T) {
	p := NewEmbeddedProvider()
	out, err := p.Render(DBMethodUpdateTx, DBMethodData{
		Receiver: "s", StoreType: "store", Name: "UpdateSyn", CtxName: "ctx",
		Params:    []ParamSpec{{Name: "name", Type: "string"}},
		Outputs:   []ParamSpec{{Name: "outRow", Type: "string"}},
		Returning: true, TxParam: true, SuccessMsg: "UpdateSyn executed successfully",
		Query: "UPDATE T_SYN SET V = :name WHERE ID = 1 RETURNING ROWID INTO :out_row",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "(outRow string, err error)") {
		t.Errorf("missing named out return:\n%s", out)
	}
	if !strings.Contains(out, "tx.ExecContext(ctx, query, name, sql.Out{Dest: &outRow})") {
		t.Errorf("missing sql.Out arg / leaked out as plain arg:\n%s", out)
	}
	if !strings.Contains(out, "RETURNING ROWID INTO :out_row") {
		t.Errorf("RETURNING clause dropped:\n%s", out)
	}
	// Compose inside a file-shaped package so parser validates statements.
	src := "package db\n\nfunc (s *store) Upd(ctx context.Context, tx *sqlx.Tx, name string) (outRow string, err error) {\n" + out + "\n}\n"
	_ = src // template itself includes the func declaration; parse as package with imports stubbed
	parseTemplateGo(t, "returning.go", "package db\n\nimport (\n\"context\"\n\"database/sql\"\n\"github.com/jmoiron/sqlx\"\n\"go.uber.org/zap\"\n)\n\n"+out)
}

func TestDBMethodNonReturningUnchangedSignature(t *testing.T) {
	p := NewEmbeddedProvider()
	out, err := p.Render(DBMethodDMLPlain, DBMethodData{
		Receiver: "s", StoreType: "store", Name: "InsertSyn", CtxName: "ctx",
		Params: []ParamSpec{{Name: "name", Type: "string"}},
		Query:  "INSERT INTO T_SYN (V) VALUES (:name)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, ") error {") {
		t.Errorf("non-returning DML changed signature:\n%s", out)
	}
	if strings.Contains(out, "sql.Out") {
		t.Errorf("non-returning DML gained sql.Out:\n%s", out)
	}
	if !strings.Contains(out, "s.db.ExecContext(ctx, query, name)") {
		t.Errorf("plain exec args wrong:\n%s", out)
	}
}

func TestDBSelectTxLegacyDataCompat(t *testing.T) {
	p := NewEmbeddedProvider()
	out, err := p.Render(DBMethodSelectSingleTx, DBSelectTxData{
		Receiver: "g", StoreType: "store", Name: "GetItem", CtxName: "ctx",
		Params:  []ParamSpec{{Name: "id", Type: "string"}},
		Query:   "SELECT NAME FROM T_SYN WHERE ID = :id",
		VarName: "item", ScanType: "sql.NullString", Extract: "item.String",
		Zero: `""`, Return: "string",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "var item sql.NullString") || !strings.Contains(out, "return item.String, nil") {
		t.Errorf("legacy DBSelectTxData shape regressed:\n%s", out)
	}
}

func TestDBSelectTxMethodDataResponseShape(t *testing.T) {
	p := NewEmbeddedProvider()
	out, err := p.Render(DBMethodSelectSingleTx, DBMethodData{
		Receiver: "s", StoreType: "store", Name: "GetSynRow", CtxName: "ctx",
		Params:  []ParamSpec{{Name: "id", Type: "string"}},
		Query:   "SELECT A FROM T_SYN WHERE ID = :id",
		RowType: "models.SynRow", VarName: "synRow", TxParam: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "func (s *store) GetSynRow(ctx context.Context, tx *sqlx.Tx, id string) (*models.SynRow, error)") {
		t.Errorf("tx read header wrong:\n%s", out)
	}
	if !strings.Contains(out, "tx.GetContext(ctx, &synRow, query, id)") {
		t.Errorf("tx read body wrong:\n%s", out)
	}
}

func TestControllerTxTemplateResponseSliceAndCompiles(t *testing.T) {
	p := NewEmbeddedProvider()
	out, err := p.Render(ControllerMethodTx, ControllerTxMethodData{
		Receiver: "c", StructName: "synController", Name: "SubmitSyn", CtxName: "ctx",
		RequestType: "models.SubmitSynRequest", ResponseType: "models.SubmitSynResponse",
		PreFlow:  "var row models.SynRow",
		TxBody:   "if err := c.store.UpdateSyn(ctx, tx, request.Name); err != nil { return err }",
		PostFlow: "data = append(data, &models.SubmitSynResponse{Name: row.Name})\nreturn data, nil",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "(data []*models.SubmitSynResponse, err error)") {
		t.Errorf("response-slice signature missing:\n%s", out)
	}
	if !strings.Contains(out, "utils.ExecTransaction(ctx, c.store.GetDB(), func(tx *sqlx.Tx) error {") {
		t.Errorf("ExecTransaction wrapper missing:\n%s", out)
	}
	parseTemplateGo(t, "ctxtx.go", "package controller\n\nimport \"context\"\n\n"+out)
}

func TestAllDMLReturningTemplatesCompileShape(t *testing.T) {
	p := NewEmbeddedProvider()
	ids := []ID{DBMethodInsertTx, DBMethodUpdateTx, DBMethodDeleteTx, DBMethodDMLPlain, DBMethodMerge}
	for _, id := range ids {
		out, err := p.Render(id, DBMethodData{
			Receiver: "s", StoreType: "store", Name: "DmlSyn", CtxName: "ctx",
			Params:    []ParamSpec{{Name: "inVal", Type: "string"}},
			Outputs:   []ParamSpec{{Name: "outVal", Type: "string"}},
			Returning: true, TxParam: true, SuccessMsg: "DmlSyn executed successfully",
			Query: "INSERT INTO T_SYN (V) VALUES (:in_val) RETURNING ID INTO :out_val",
		})
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if !strings.Contains(out, "(outVal string, err error)") {
			t.Errorf("%s missing named output signature:\n%s", id, out)
		}
		if !strings.Contains(out, "sql.Out{Dest: &outVal}") {
			t.Errorf("%s missing sql.Out binding:\n%s", id, out)
		}
		if strings.Contains(out, "query, inVal, outVal") {
			t.Errorf("%s leaked output as plain arg:\n%s", id, out)
		}
		parseTemplateGo(t, string(id)+".go", "package db\n\nimport (\n\"context\"\n\"database/sql\"\n\"github.com/jmoiron/sqlx\"\n\"go.uber.org/zap\"\n)\n\n"+out)
	}
}
