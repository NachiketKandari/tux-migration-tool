package ir

import (
	"fmt"
	"sort"
	"strings"

	"tux-migration-tool/internal/tsscan"
)

// dynamicQueries recovers SQL statements the Pro*C program builds as text and
// executes through PREPARE/EXECUTE.
//
// The corpus shape is:
//
//	MEMSET(v_sql_string);
//	sprintf(v_sql_string.arr, "MERGE INTO ...");
//	SETLEN(v_sql_string);
//	EXEC SQL DECLARE sql_stmt STATEMENT;
//	EXEC SQL PREPARE sql_stmt FROM :v_sql_string;
//	EXEC SQL EXECUTE sql_stmt;
//
// The pre-scan classifies PREPARE/EXECUTE as plumbing, so these statements
// never became query units and never reached the repository — the reg batch
// lost two MERGE statements and one UPDATE this way. The literal is plain C
// text (the corpus uses no `%` conversions in these three); line-continuation
// backslashes are joined the way the C compiler joins them, so the recovered
// text is the runtime SQL Oracle receives.
//
// A format string with conversions is kept, but as a template with its `%`
// spellings intact and Origin=sprintf_prepare. It is not silently inlined:
// the caller can see that the statement is dynamic and must decide how to bind
// the substitutions.
func dynamicQueries(facts *tsscan.SourceFacts, static []*Query) []*Query {
	if facts == nil || len(facts.Calls) == 0 || len(facts.AllSQL) == 0 {
		return nil
	}
	used := map[string]bool{}
	for _, q := range static {
		used[q.ID] = true
	}
	var out []*Query
	for i := range facts.Calls {
		c := &facts.Calls[i]
		if c.Name != "sprintf" {
			continue
		}
		args := splitCallArgs(c.Args)
		if len(args) < 2 {
			continue
		}
		target := strings.TrimSpace(args[0])
		if !strings.HasSuffix(target, ".arr") && !strings.HasSuffix(target, "->arr") {
			continue
		}
		sqlText, ok := cStringLiteral(args[1])
		if !ok {
			continue
		}
		qtype, kind, ok := dynamicType(sqlText)
		if !ok {
			continue
		}
		start, end := dynamicExecuteSpan(facts.AllSQL, c.Line)
		id := "dyn1"
		for n := 2; used[id]; n++ {
			id = fmt.Sprintf("dyn%d", n)
		}
		used[id] = true
		q := &Query{
			ID:             id,
			Type:           qtype,
			TemplateID:     qtype.TemplateID(),
			SQL:            collapseSQLWhitespace(sqlText),
			StartLine:      c.Line,
			EndLine:        end,
			OwningFunction: c.Func,
			Sites:          []int{start},
			Dynamic:        true,
		}
		q.Tables, q.Aliases = parseTables(q.SQL, kind)
		q.Binds, q.BindCount = collectBinds(scanHostRefs(q.SQL, 0, len(q.SQL)))
		q.ReturningInto = returningInto(q.SQL)
		q.DedupKey = q.SQL
		out = append(out, q)
	}
	return out
}

// mergeDynamicQueries folds recovered dynamic statements into the static query
// list in source order. IDs stay distinct (qN for static, dynN for dynamic).
func mergeDynamicQueries(static []*Query, facts *tsscan.SourceFacts) []*Query {
	dyn := dynamicQueries(facts, static)
	if len(dyn) == 0 {
		return static
	}
	out := make([]*Query, 0, len(static)+len(dyn))
	out = append(out, static...)
	out = append(out, dyn...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].StartLine != out[j].StartLine {
			return out[i].StartLine < out[j].StartLine
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// dynamicExecuteSpan finds the PREPARE/EXECUTE pair a sprintf feeds and
// returns the EXECUTE site plus the end line of the executable statement. The
// pair is matched by statement name so two dynamic statements in one function
// cannot claim each other's execution line.
func dynamicExecuteSpan(all []tsscan.ExecSQLStatement, from int) (start, end int) {
	name := ""
	prepareLine := 0
	for i := range all {
		s := &all[i]
		if s.EndLine < from {
			continue
		}
		fields := strings.Fields(strings.ToUpper(s.Normalized))
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "PREPARE":
			if prepareLine == 0 {
				name = fields[1]
				prepareLine = s.StartLine
			}
		case "EXECUTE":
			if name != "" && fields[1] == name {
				return s.StartLine, s.EndLine
			}
		}
	}
	if prepareLine != 0 {
		return prepareLine, prepareLine
	}
	return from, from
}

// dynamicType classifies the recovered SQL by its leading keyword. Only
// statements the IR has a query type for are returned; a dynamic SELECT is not
// recovered because a prepared SELECT without an INTO list has no row shape
// the current pipeline can honour.
func dynamicType(sqlText string) (QueryType, tsscan.SQLKind, bool) {
	fields := strings.Fields(strings.ToUpper(sqlText))
	if len(fields) == 0 {
		return "", tsscan.SQLOther, false
	}
	switch fields[0] {
	case "INSERT":
		return QueryInsert, tsscan.SQLInsert, true
	case "UPDATE":
		return QueryUpdate, tsscan.SQLUpdate, true
	case "DELETE":
		return QueryDelete, tsscan.SQLDelete, true
	case "MERGE":
		return QueryMerge, tsscan.SQLMerge, true
	case "TRUNCATE":
		return QueryTruncate, tsscan.SQLTruncate, true
	}
	return "", tsscan.SQLOther, false
}

// splitCallArgs splits a raw call-argument string on top-level commas. It is
// deliberately small: the scanner already gives the argument text, and the
// only consumers here are sprintf/strcpy-shaped calls.
func splitCallArgs(s string) []string {
	var out []string
	depth := 0
	start := 0
	inStr := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			if ch == '\\' {
				i++
				continue
			}
			if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '(', '[':
			depth++
		case ')', ']':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

// cStringLiteral parses one C string-literal argument and returns its runtime
// bytes. Line continuations (`\` immediately before a newline) are removed;
// the standard escapes are honoured; an unknown escape keeps the escaped
// character. It returns false when the argument is not a string literal.
func cStringLiteral(arg string) (string, bool) {
	s := strings.TrimSpace(arg)
	if len(s) < 2 || s[0] != '"' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if ch == '"' {
			return b.String(), true
		}
		if ch != '\\' || i+1 >= len(s) {
			b.WriteByte(ch)
			continue
		}
		next := s[i+1]
		switch next {
		case '\n':
			i++ // line continuation: drop both bytes
		case '\r':
			i++
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
		case 'n':
			b.WriteByte('\n')
			i++
		case 't':
			b.WriteByte('\t')
			i++
		case 'r':
			b.WriteByte('\r')
			i++
		case '"', '\\', '\'':
			b.WriteByte(next)
			i++
		default:
			b.WriteByte(next)
			i++
		}
	}
	return "", false
}

// collapseSQLWhitespace collapses runs of whitespace to one space, matching
// the scanner's Normalized form for every other statement.
func collapseSQLWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// returningInto returns the OUT targets of a `RETURNING … INTO` clause. It is
// a local wrapper so dynamic statements get the same treatment as static DML
// without making this file depend on the SQL canonicalizer.
func returningInto(sql string) []string {
	idx := topKeywordIndex(sql, "RETURNING")
	if idx < 0 {
		return nil
	}
	rest := sql[idx+len("RETURNING"):]
	into := topKeywordIndex(rest, "INTO")
	if into < 0 {
		return nil
	}
	return intoNames(rest[into+len("INTO"):])
}
