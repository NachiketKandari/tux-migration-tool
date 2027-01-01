// Package svcgen turns a Tuxedo service source into a Python service package.
//
// The model mirrors the batch pipeline: what the entry reads from its input
// buffer is the entry parameters, what it writes into the send buffer is the
// payload of the outbound call, and the SQL statements are emitted as
// executable SQL in source order through the shared sqltext canonicalizer.
// Nothing about a particular service is hardcoded here; every name, statement
// and field is derived from the parsed source.
package svcgen

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/sqltext"
	"tux-migration-tool/internal/tsscan"
)

// Statement is one database statement in source order.
type Statement struct {
	Name      string
	QueryID   string
	SQL       string
	Kind      ir.QueryType
	Binds     []string
	RowShape  []string
	Columns   []string
	ArityErr  string
	StartLine int
	EndLine   int
}

// Field is one request field: where it comes from and where it goes.
type Field struct {
	Attr   string // python attribute name, derived from the field token
	FML    string // the field token as written in the source
	Source string // host variable or expression supplying the value
	Line   int
	Op     string // get | chg | add
	Guard  string // enclosing condition text, empty when unconditional
}

// Plan is everything the emitter needs.
type Plan struct {
	Service       string
	Package       string
	SourcePath    string
	Statements    []Statement
	Inputs        []Field
	Send          []Field
	SendFields    []Field // unique send fields, last occurrence order
	Recv          []Field
	TPCallService string
	TPCallLine    int
	ArityErrors   []string

	// Parse inputs kept so the body emitter can build the statement tree from
	// the shared layers instead of re-parsing the source.
	IR    *ir.File
	Facts *tsscan.SourceFacts
}

// Build derives the plan from the parsed file. Facts supply the guard spans;
// the IR supplies the statements, fields and call.
func Build(f *ir.File, facts *tsscan.SourceFacts, srcPath string) *Plan {
	svc := f.Entry
	if svc == "" {
		svc = strings.TrimSuffix(filepath.Base(srcPath), filepath.Ext(srcPath))
	}
	p := &Plan{
		Service:    svc,
		Package:    strings.ToLower(svc),
		SourcePath: srcPath,
		IR:         f,
		Facts:      facts,
	}

	// Statements: source order, executable SQL via the shared canonicalizer,
	// never reordered. The Pro*C SELECT host-variable INTO list is stripped
	// here; RowShape still carries those targets for the row map.
	queries := append([]*ir.Query(nil), f.Queries...)
	sort.SliceStable(queries, func(i, j int) bool { return queries[i].StartLine < queries[j].StartLine })
	ordinal := map[string]int{}
	for _, q := range queries {
		verb := strings.ToUpper(string(q.Type))
		if i := strings.Index(verb, "_"); i > 0 {
			verb = verb[:i]
		}
		ordinal[verb]++
		st := Statement{
			Name:      fmt.Sprintf("%s_%d_QUERY", verb, ordinal[verb]),
			QueryID:   q.ID,
			SQL:       sqltext.CanonicalSQL(q.SQL),
			Kind:      q.Type,
			Binds:     q.Binds,
			RowShape:  q.RowShape,
			Columns:   q.SelectColumns,
			ArityErr:  q.SelectArityError,
			StartLine: q.StartLine,
			EndLine:   q.EndLine,
		}
		if st.ArityErr != "" {
			p.ArityErrors = append(p.ArityErrors, st.Name+": "+st.ArityErr)
		}
		p.Statements = append(p.Statements, st)
	}

	// Input buffer name, from the buffer roles.
	inputBuf := ""
	for _, b := range f.Buffers {
		if b.Role == ir.BufferInput {
			inputBuf = b.Name
			break
		}
	}

	taken := map[string]int{}
	attrByFML := map[string]string{}
	attr := func(field string) string {
		if a, ok := attrByFML[field]; ok {
			return a
		}
		a := strings.ToLower(strings.TrimPrefix(field, "FML_"))
		if a == "" {
			a = "field"
		}
		taken[a]++
		if n := taken[a]; n > 1 {
			a = fmt.Sprintf("%s_%d", a, n)
		}
		attrByFML[field] = a
		return a
	}

	guardAt := func(line int) string {
		best := ""
		bestSpan := 1 << 30
		if facts == nil {
			return ""
		}
		for _, b := range facts.Branches {
			if b.BlockStart <= line && line <= b.BlockEnd {
				if span := b.BlockEnd - b.BlockStart; span < bestSpan {
					bestSpan = span
					best = b.Cond
				}
			}
		}
		return best
	}

	for _, op := range f.FmlOps {
		if op.Dropped || op.Field == "" {
			continue
		}
		kind := string(op.Kind)
		switch {
		case inputBuf != "" && op.Buffer == inputBuf && (op.Kind == ir.FmlGet || op.Kind == ir.FmlChg):
			p.Inputs = append(p.Inputs, Field{
				Attr: attr(op.Field), FML: op.Field, Source: op.Target,
				Line: op.Line, Op: kind, Guard: guardAt(op.Line),
			})
		case op.Kind == ir.FmlGet:
			// a get on the reply buffer is a received field
			p.Recv = append(p.Recv, Field{
				Attr: attr(op.Field), FML: op.Field, Source: op.Target,
				Line: op.Line, Op: kind, Guard: guardAt(op.Line),
			})
		}
	}

	if len(f.TPCalls) > 0 {
		tc := f.TPCalls[0]
		p.TPCallService = tc.Service
		p.TPCallLine = tc.StartLine
		// Send-side facts in source order. The folded SendFields sort by
		// name, which would lose emit order, so read the op log.
		ops := append([]ir.FmlOp(nil), tc.SendFML...)
		sort.SliceStable(ops, func(i, j int) bool { return ops[i].Line < ops[j].Line })
		for _, op := range ops {
			if op.Dropped || op.Field == "" {
				continue
			}
			p.Send = append(p.Send, Field{
				Attr: attr(op.Field), FML: op.Field, Source: op.Target,
				Line: op.Line, Op: string(op.Kind), Guard: guardAt(op.Line),
			})
		}
		rops := append([]ir.FmlOp(nil), tc.RecvFML...)
		sort.SliceStable(rops, func(i, j int) bool { return rops[i].Line < rops[j].Line })
		for _, op := range rops {
			if op.Dropped || op.Field == "" {
				continue
			}
			p.Recv = append(p.Recv, Field{
				Attr: attr(op.Field), FML: op.Field, Source: op.Target,
				Line: op.Line, Op: string(op.Kind), Guard: guardAt(op.Line),
			})
		}
	}

	// The send payload is a field set, not an operation log: repeated writes
	// to the same field (for example a pre-loop add cleared by a buffer reset
	// and re-written inside the loop) are one field. Keep the last occurrence
	// order because that is the order the field survives in at call time.
	seen := map[string]bool{}
	for i := len(p.Send) - 1; i >= 0; i-- {
		fld := p.Send[i]
		if seen[fld.FML] {
			continue
		}
		seen[fld.FML] = true
		p.SendFields = append([]Field{fld}, p.SendFields...)
	}
	return p
}
