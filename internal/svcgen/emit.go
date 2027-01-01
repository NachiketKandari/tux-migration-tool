package svcgen

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"tux-migration-tool/internal/ir"
)

// Render turns a Plan into the files of a Python service package. Keys are
// paths relative to the package directory and values are file contents. Every
// emitted name, statement and field comes from the Plan so the generator
// carries no field or column literals of its own.
func Render(p *Plan, src string) map[string]string {
	if p == nil {
		return map[string]string{}
	}
	pkg := p.Package
	if pkg == "" {
		pkg = strings.ToLower(p.Service)
	}
	pkg = pyIdent(strings.ToLower(pkg))
	camel := camelName(p.Service)
	seam := "svc_call"
	if raw := strings.ToLower(strings.TrimSpace(p.TPCallService)); raw != "" {
		seam = pyIdent(raw)
	}

	var rowShape []string
	for _, st := range p.Statements {
		if st.Kind == ir.QuerySelectSingle || st.Kind == ir.QuerySelectMulti {
			rowShape = st.RowShape
			break
		}
	}

	files := map[string]string{}
	files["__init__.py"] = buildInit(p, pkg)
	files[pkg+"_repository.py"] = buildRepository(p, pkg, camel)
	files[pkg+"_service.py"] = buildService(p, pkg, camel, seam, src)
	files[pkg+"_externals.py"] = buildExternals(p, pkg, seam)
	files["TRANSPORT.md"] = buildTransport(p)
	files["test_"+pkg+"_repository.py"] = buildRepositoryTest(p, pkg, rowShape)
	return files
}

// serviceParams derives the Python parameter names of process_request from
// the service's input-buffer reads, in source order. Both the service shell
// and the translated body use this one derivation so ENTRY_FIELDS and the
// method signature cannot drift apart.
func serviceParams(p *Plan) []string {
	params := make([]string, len(p.Inputs))
	used := map[string]int{}
	for i, f := range p.Inputs {
		base := strings.TrimSpace(f.Source)
		if base == "" {
			base = f.Attr
		}
		name := pyIdent(base)
		switch name {
		case "self", "row", "rows", "request", "binds":
			name += "_arg"
		}
		used[name]++
		if n := used[name]; n > 1 {
			name = fmt.Sprintf("%s_%d", name, n)
		}
		params[i] = name
	}
	return params
}

// repoMethodName is the single place statement indexes become repository
// method names; the body emitter and the repository emitter must agree.
func repoMethodName(index int, kind ir.QueryType) string {
	switch kind {
	case ir.QuerySelectSingle:
		return fmt.Sprintf("fetch_%d", index+1)
	case ir.QuerySelectMulti:
		return fmt.Sprintf("fetch_all_%d", index+1)
	default:
		return fmt.Sprintf("execute_%d", index+1)
	}
}

// externalHelperNames lists unresolved project helpers (fn_*) that are not
// transaction or status-publishing plumbing. They become injectable stubs.
func externalHelperNames(p *Plan) []string {
	if p == nil || p.IR == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, ef := range p.IR.ExternalFns {
		lower := strings.ToLower(strings.TrimSpace(ef.Name))
		if lower == "" || seen[lower] {
			continue
		}
		if strings.Contains(lower, "tran") || lower == "fn_bat_pst_msg" {
			continue
		}
		seen[lower] = true
		out = append(out, ef.Name)
	}
	sort.Strings(out)
	return out
}

// externalHelperPyName turns a legacy C helper name into the Python callable
// name exposed by the externals module and injected on the service.
func externalHelperPyName(cname string) string {
	n := strings.ToLower(strings.TrimSpace(cname))
	n = strings.TrimPrefix(n, "fn_")
	return pyIdent(n)
}

func buildInit(p *Plan, pkg string) string {
	return fmt.Sprintf("\"\"\"%s - generated service package for %s.\"\"\"\n", pkg, docSafe(p.Service))
}

func buildRepository(p *Plan, pkg, camel string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\"\"\"%s_repository - statements behind %s.\n\nGenerated from %s by tuxconv svcgen.\n\"\"\"\n", pkg, docSafe(p.Service), docSafe(p.SourcePath))
	b.WriteString("import logging\n")
	b.WriteString("from contextlib import contextmanager\n")
	b.WriteString("from typing import Any, Dict, Iterator, Optional\n\n")
	b.WriteString("from core.db_router import DatabaseRouter, DbMode\n\n")
	fmt.Fprintf(&b, "logger = logging.getLogger(\"app.%s.repository\")\n", pkg)

	for _, st := range p.Statements {
		fmt.Fprintf(&b, "\n# source: %s:%d-%d\n", p.SourcePath, st.StartLine, st.EndLine)
		fmt.Fprintf(&b, "%s = \"\"\"%s\"\"\"\n", st.Name, pyTriple(st.SQL))
	}

	// ROW_COLUMNS stays the first select's shape (the package contract), and
	// every additional select gets its own tuple so two statements with
	// different row shapes cannot silently share one map.
	firstSelect := -1
	for i, st := range p.Statements {
		if st.Kind == ir.QuerySelectSingle || st.Kind == ir.QuerySelectMulti {
			if firstSelect < 0 {
				firstSelect = i
			}
			writeColumnsTuple(&b, columnTupleName(i, firstSelect), st.RowShape)
		}
	}
	if firstSelect < 0 {
		b.WriteString("\n# columns of the first select statement's row shape, in source order.\n")
		b.WriteString("ROW_COLUMNS = ()\n")
	}

	fmt.Fprintf(&b, "\n\nclass %sRepository:\n", camel)
	fmt.Fprintf(&b, "    \"\"\"Encapsulates all database operations for %s.\"\"\"\n\n", docSafe(p.Service))
	b.WriteString("    def __init__(self, db_router):\n")
	b.WriteString("        self.db_router = db_router\n")
	b.WriteString("        self._transaction_connection = None\n")
	b.WriteString("        self._rollback_only = False\n\n")
	b.WriteString("    def rollback_only(self):\n")
	b.WriteString("        \"\"\"Mark the open legacy transaction for rollback at block exit.\"\"\"\n")
	b.WriteString("        self._rollback_only = True\n\n")
	b.WriteString("    @contextmanager\n")
	b.WriteString("    def transaction(self):\n")
	b.WriteString("        \"\"\"One WRITE transaction spanning every call in the block.\n\n")
	b.WriteString("        Nested use joins the outer block, so repository methods can also be\n")
	b.WriteString("        called directly. Legacy abort markers call rollback_only(), which\n")
	b.WriteString("        makes a clean exit roll back instead of commit.\n")
	b.WriteString("        \"\"\"\n")
	b.WriteString("        if self._transaction_connection is not None:\n")
	b.WriteString("            logger.debug(\"Joining the enclosing repository transaction\")\n")
	b.WriteString("            yield self._transaction_connection\n")
	b.WriteString("            return\n")
	b.WriteString("        logger.debug(\"Beginning repository transaction\")\n")
	b.WriteString("        with self.db_router.get_connection(mode=DbMode.WRITE) as connection:\n")
	b.WriteString("            self._transaction_connection = connection\n")
	b.WriteString("            try:\n")
	b.WriteString("                yield connection\n")
	b.WriteString("                if self._rollback_only:\n")
	b.WriteString("                    connection.rollback()\n")
	b.WriteString("                    logger.info(\"Repository transaction rolled back\")\n")
	b.WriteString("                else:\n")
	b.WriteString("                    connection.commit()\n")
	b.WriteString("                    logger.debug(\"Repository transaction committed\")\n")
	b.WriteString("            except Exception as ex:\n")
	b.WriteString("                logger.error(\"Repository transaction failed; rolling back: %s\", ex)\n")
	b.WriteString("                connection.rollback()\n")
	b.WriteString("                raise\n")
	b.WriteString("            finally:\n")
	b.WriteString("                self._rollback_only = False\n")
	b.WriteString("                self._transaction_connection = None\n\n")
	b.WriteString("    @contextmanager\n")
	b.WriteString("    def _write_connection(self):\n")
	b.WriteString("        \"\"\"Reuse the enclosing transaction, or own a one-statement transaction.\"\"\"\n")
	b.WriteString("        if self._transaction_connection is not None:\n")
	b.WriteString("            yield self._transaction_connection\n")
	b.WriteString("            return\n")
	b.WriteString("        with self.db_router.get_connection(mode=DbMode.WRITE) as connection:\n")
	b.WriteString("            yield connection\n\n")
	b.WriteString("    @contextmanager\n")
	b.WriteString("    def _read_connection(self):\n")
	b.WriteString("        \"\"\"Borrow a READ connection, or reuse an open WRITE block.\"\"\"\n")
	b.WriteString("        if self._transaction_connection is not None:\n")
	b.WriteString("            logger.debug(\"Reusing the enclosing connection for a read\")\n")
	b.WriteString("            yield self._transaction_connection\n")
	b.WriteString("            return\n")
	b.WriteString("        with self.db_router.get_connection(mode=DbMode.READ) as connection:\n")
	b.WriteString("            yield connection\n")

	for i, st := range p.Statements {
		bindDoc := "none"
		if len(st.Binds) > 0 {
			bindDoc = docSafe(strings.Join(st.Binds, ", "))
		}
		cols := columnTupleName(i, firstSelect)
		b.WriteString("\n")
		switch st.Kind {
		case ir.QuerySelectSingle:
			fmt.Fprintf(&b, "    def %s(self, binds: dict) -> Optional[dict]:\n", repoMethodName(i, st.Kind))
			fmt.Fprintf(&b, "        \"\"\"Run %s. Expected bind keys: %s.\"\"\"\n", st.Name, bindDoc)
			fmt.Fprintf(&b, "        logger.debug(\"Executing %s\")\n", st.Name)
			b.WriteString("        with self._read_connection() as conn:\n")
			b.WriteString("            with conn.cursor() as cur:\n")
			fmt.Fprintf(&b, "                cur.execute(%s, binds)\n", st.Name)
			b.WriteString("                row = cur.fetchone()\n")
			b.WriteString("        if row is None:\n")
			b.WriteString("            return None\n")
			fmt.Fprintf(&b, "        return dict(zip(%s, row))\n", cols)
		case ir.QuerySelectMulti:
			fmt.Fprintf(&b, "    def %s(self, binds: dict) -> list:\n", repoMethodName(i, st.Kind))
			fmt.Fprintf(&b, "        \"\"\"Run %s. Expected bind keys: %s.\"\"\"\n", st.Name, bindDoc)
			fmt.Fprintf(&b, "        logger.debug(\"Executing %s\")\n", st.Name)
			b.WriteString("        with self._read_connection() as conn:\n")
			b.WriteString("            with conn.cursor() as cur:\n")
			fmt.Fprintf(&b, "                cur.execute(%s, binds)\n", st.Name)
			b.WriteString("                rows = cur.fetchall()\n")
			fmt.Fprintf(&b, "        return [dict(zip(%s, row)) for row in rows]\n", cols)
		default:
			fmt.Fprintf(&b, "    def %s(self, binds: dict) -> int:\n", repoMethodName(i, st.Kind))
			fmt.Fprintf(&b, "        \"\"\"Run %s. Expected bind keys: %s.\"\"\"\n", st.Name, bindDoc)
			fmt.Fprintf(&b, "        logger.debug(\"Executing %s\")\n", st.Name)
			b.WriteString("        with self._write_connection() as conn:\n")
			b.WriteString("            with conn.cursor() as cur:\n")
			fmt.Fprintf(&b, "                cur.execute(%s, binds)\n", st.Name)
			fmt.Fprintf(&b, "                logger.debug(\"Rows affected by %s: %%d\", cur.rowcount)\n", st.Name)
			b.WriteString("                return cur.rowcount\n")
		}
	}
	return b.String()
}

func columnTupleName(index, firstSelect int) string {
	if index == firstSelect {
		return "ROW_COLUMNS"
	}
	return fmt.Sprintf("ROW_COLUMNS_%d", index+1)
}

func writeColumnsTuple(b *strings.Builder, name string, cols []string) {
	b.WriteString("\n# row shape of a select statement, in source order.\n")
	if len(cols) == 0 {
		fmt.Fprintf(b, "%s = ()\n", name)
		return
	}
	fmt.Fprintf(b, "%s = (\n", name)
	for _, col := range cols {
		fmt.Fprintf(b, "    %s,\n", pyStr(col))
	}
	b.WriteString(")\n")
}

func pyTriple(s string) string {
	needsEscape := strings.Contains(s, "\"\"\"") || strings.HasSuffix(s, "\"")
	s = strings.ReplaceAll(s, "\\", "\\\\")
	if needsEscape {
		s = strings.ReplaceAll(s, "\"", "\\\"")
	}
	return s
}

func pyStr(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString("\\\\")
		case '"':
			b.WriteString("\\\"")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func docSafe(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\"\"\"", "'''")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return s
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.TrimSpace(s)
}

var pyKeywords = map[string]bool{
	"and": true, "as": true, "assert": true, "async": true, "await": true,
	"break": true, "class": true, "continue": true, "def": true, "del": true,
	"elif": true, "else": true, "except": true, "finally": true, "for": true,
	"from": true, "global": true, "if": true, "import": true, "in": true,
	"is": true, "lambda": true, "nonlocal": true, "not": true, "or": true,
	"pass": true, "raise": true, "return": true, "try": true, "while": true,
	"with": true, "yield": true, "True": true, "False": true, "None": true,
}

func pyIdent(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for i, r := range s {
		ok := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if ok {
			if i == 0 && r >= '0' && r <= '9' {
				b.WriteByte('_')
			}
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		out = "arg"
	}
	if pyKeywords[out] {
		out += "_"
	}
	return out
}

func camelName(s string) string {
	var b strings.Builder
	newWord := true
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			if newWord {
				b.WriteRune(asciiUpper(r))
				newWord = false
			} else {
				b.WriteRune(asciiLower(r))
			}
		} else {
			newWord = true
		}
	}
	out := b.String()
	if out == "" {
		return "Service"
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "Svc" + out
	}
	return out
}

func asciiLower(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + ('a' - 'A')
	}
	return r
}

func asciiUpper(r rune) rune {
	if r >= 'a' && r <= 'z' {
		return r - ('a' - 'A')
	}
	return r
}

// definesForModule carries simple literal #define values into the generated
// module so translated expressions (array lengths, flags) keep their names.
func definesForModule(p *Plan) []string {
	if p == nil || p.IR == nil {
		return nil
	}
	var out []string
	for _, d := range p.IR.Defines {
		name := pyIdent(d.Name)
		if name == "" || strings.HasPrefix(name, "_") {
			continue
		}
		val := cleanDefineValue(d.Value)
		if val == "" {
			continue
		}
		out = append(out, fmt.Sprintf("%s = %s", name, pyLiteralText(val)))
	}
	return out
}

func cleanDefineValue(v string) string {
	for {
		i := strings.Index(v, "/*")
		if i < 0 {
			break
		}
		j := strings.Index(v[i+2:], "*/")
		if j < 0 {
			v = v[:i]
			break
		}
		v = v[:i] + v[i+2+j+2:]
	}
	if i := strings.Index(v, "//"); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

func pyLiteralText(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "0"
	}
	if (v[0] == '"' || v[0] == '\'') && len(v) >= 2 {
		quote := v[0]
		for i := 1; i < len(v); i++ {
			if v[i] == quote {
				if q, err := strconv.Unquote(v[:i+1]); err == nil {
					return pyStr(q)
				}
				return pyStr(v[1:i])
			}
		}
	}
	tok := v
	if i := strings.IndexAny(tok, " \t\r\n"); i >= 0 {
		tok = tok[:i]
	}
	if _, err := strconv.ParseFloat(strings.TrimRight(tok, "uUlLfF"), 64); err == nil {
		return strings.TrimRight(tok, "uUlLfF")
	}
	if strings.IndexByte(tok, '(') >= 0 || strings.ContainsAny(tok, "+-*/") {
		return "0"
	}
	return pyStr(tok)
}

func buildService(p *Plan, pkg, camel, seam, src string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\"\"\"%s - generated service entry for %s.\n\nGenerated from %s by tuxconv svcgen.\n\"\"\"\n", docSafe(p.Service), pkg, docSafe(p.SourcePath))
	b.WriteString("import logging\n")
	b.WriteString("import re\n")
	b.WriteString("from dataclasses import dataclass\n")
	b.WriteString("from types import SimpleNamespace\n")
	b.WriteString("from typing import Any, Dict, Optional\n\n")
	b.WriteString("from core.db_router import DatabaseRouter\n\n")
	b.WriteString("if __package__:\n")
	fmt.Fprintf(&b, "    from . import %s_externals as externals\n", pkg)
	fmt.Fprintf(&b, "    from .%s_repository import %sRepository\n", pkg, camel)
	b.WriteString("else:\n")
	fmt.Fprintf(&b, "    import %s_externals as externals\n", pkg)
	fmt.Fprintf(&b, "    from %s_repository import %sRepository\n\n", pkg, camel)
	fmt.Fprintf(&b, "logger = logging.getLogger(\"app.%s.service\")\n\n", pkg)
	fmt.Fprintf(&b, "SERVICE_NAME = %s\n", pyStr(p.Service))
	b.WriteString("FNOTPRESENT = 20005\n")
	b.WriteString("DEFMSG = \"\"\n")
	b.WriteString("TPESVCERR = 9\n")
	b.WriteString("TPSUCCESS = \"TPSUCCESS\"\n")
	b.WriteString("TPFAIL = \"TPFAIL\"\n")
	for _, def := range definesForModule(p) {
		b.WriteString(def + "\n")
	}
	b.WriteString("\n\n")
	b.WriteString(`def _text(value: Any) -> str:
    """A legacy char/varchar host variable as a Python str."""
    return "" if value is None else str(value)


def _number(value: Any) -> int:
    """A legacy numeric field as an int; unparseable text is zero."""
    try:
        return int(value)
    except (TypeError, ValueError):
        return 0


_C_FMT = re.compile(r"%(?:[-+ 0#]*[0-9]*(?:\.[0-9]+)?)?[diouxXeEfFgGcs]")


def _cformat(fmt: str, *args: Any) -> str:
    """Legacy sprintf: consume the arguments the format actually names."""
    try:
        count = len(_C_FMT.findall(fmt))
        return fmt % tuple(args[:count])
    except Exception:
        return fmt


def _fstrerror32(code: Any) -> str:
    """Legacy Fstrerror32 text for an FML error code."""
    if code == FNOTPRESENT:
        return "FNOTPRESENT"
    return "FML error %s" % code if code not in (0, None) else ""


def _errlog_text(service: Any, code: Any, message: Any) -> str:
    """The text legacy errlog places in the caller's message buffer."""
    return "%s %s %s" % (_text(service), _text(code), _text(message))


def _present(buffer: Any, field: str) -> int:
    """Legacy Fpresent32/Fpresent: 1 when present, 0 otherwise."""
    return 1 if buffer is not None and buffer.has(field) else 0


def _svc_result(tp_status: Any, fields_buffer: Any = None, fallback_error: Any = None) -> Dict[str, Any]:
    """Translate a legacy tpreturn into the JSON response contract."""
    fields = dict(fields_buffer.fields) if fields_buffer is not None else {}
    error = None
    for key, value in fields.items():
        if "ERR" in str(key).upper():
            error = _text(value)
            break
    if tp_status == TPFAIL:
        if error is None and fallback_error is not None:
            error = _text(fallback_error)
        return {"status": "ERROR", "error": error if error is not None else "service failed", "fields": fields}
    return {"status": "SUCCESS", "error": None, "fields": fields}


class _FmlBuffer:
    """A Tuxedo FML32 buffer as an ordered mapping of field name to value."""

    def __init__(self, fields: Optional[Dict[str, Any]] = None):
        self.fields = dict(fields or {})

    def has(self, field: str) -> bool:
        return field in self.fields

    def get(self, field: str, default: Any = None) -> Any:
        return self.fields.get(field, default)

    def put(self, field: str, value: Any) -> None:
        self.fields[field] = value

    def delete(self, field: str) -> None:
        self.fields.pop(field, None)

    def clear(self) -> None:
        self.fields.clear()


`)

	params := serviceParams(p)
	names := make([]string, len(params))
	for i, n := range params {
		names[i] = pyStr(n)
	}
	if len(names) == 1 {
		fmt.Fprintf(&b, "ENTRY_FIELDS = (%s,)\n", names[0])
	} else {
		fmt.Fprintf(&b, "ENTRY_FIELDS = (%s)\n", strings.Join(names, ", "))
	}
	b.WriteString("\n")
	b.WriteString("SEND_FIELDS = (\n")
	for _, f := range p.SendFields {
		fmt.Fprintf(&b, "    (%s, %s),\n", pyStr(f.FML), pyStr(pyIdent(f.Attr)))
	}
	b.WriteString(")\n\n")
	b.WriteString("INPUT_FIELD_MAP = (\n")
	for _, f := range p.Inputs {
		src := pyIdent(strings.TrimSpace(f.Source))
		if src == "" {
			src = pyIdent(f.Attr)
		}
		fmt.Fprintf(&b, "    (%s, %s),\n", pyStr(f.FML), pyStr(src))
	}
	b.WriteString(")\n\n")

	fmt.Fprintf(&b, "@dataclass(frozen=True)\nclass %sRequest:\n", camel)
	fmt.Fprintf(&b, "    \"\"\"Send payload for %s; one attribute per send field.\"\"\"\n", docSafe(p.Service))
	if len(p.SendFields) == 0 {
		b.WriteString("\n    pass\n")
	} else {
		b.WriteString("\n")
		for _, f := range p.SendFields {
			fmt.Fprintf(&b, "    %s: Optional[Any] = None  # %s line %d\n", pyIdent(f.Attr), docSafe(f.FML), f.Line)
		}
	}
	b.WriteString("\n\n")
	fmt.Fprintf(&b, "def _request_from_buffer(buffer: Any) -> %sRequest:\n", camel)
	b.WriteString("    \"\"\"Build the injected-call payload from the translated send buffer.\"\"\"\n")
	b.WriteString("    return ")
	fmt.Fprintf(&b, "%sRequest(**{attr: buffer.get(fml) for fml, attr in SEND_FIELDS})\n", camel)
	b.WriteString("\n\n")
	methods, extras, ok := RenderServiceBody(p, src)
	if ok {
		b.WriteString("\n\n" + extras)
	} else {
		b.WriteString("\n\n" + fallbackServiceExtras(p))
	}

	fmt.Fprintf(&b, "\n\nclass %sService:\n", camel)
	fmt.Fprintf(&b, "    \"\"\"Generated service for %s.\"\"\"\n\n", docSafe(p.Service))
	b.WriteString("    service_name = SERVICE_NAME\n\n")
	b.WriteString("    def __init__(self, repo=None, db_router=None")
	fmt.Fprintf(&b, ", %s=None", seam)
	for _, cname := range externalHelperNames(p) {
		fmt.Fprintf(&b, ", %s=None", externalHelperPyName(cname))
	}
	b.WriteString("):\n")
	b.WriteString("        self.db_router = db_router or DatabaseRouter()\n")
	fmt.Fprintf(&b, "        self.repo = repo or %sRepository(self.db_router)\n", camel)
	fmt.Fprintf(&b, "        self._%s = %s or externals.%s\n", seam, seam, seam)
	for _, cname := range externalHelperNames(p) {
		pyname := externalHelperPyName(cname)
		fmt.Fprintf(&b, "        self._%s = %s or externals.%s\n", pyname, pyname, pyname)
	}
	// Legacy file-scope host variables are shared by the entry and every
	// helper, just like C globals in the Tuxedo process. Initialise them once
	// on the instance; the translated statement order performs any per-call
	// resets the source itself does.
	globalDefaults := SharedGlobalDefaults(p, src)
	globalNames := make([]string, 0, len(globalDefaults))
	for name := range globalDefaults {
		globalNames = append(globalNames, name)
	}
	sort.Strings(globalNames)
	if len(globalNames) > 0 {
		b.WriteString("        # legacy file-scope host variables (C globals, one per service instance)\n")
		for _, name := range globalNames {
			fmt.Fprintf(&b, "        self.%s = %s\n", name, globalDefaults[name])
		}
	}
	if ok {
		b.WriteString("\n")
		b.WriteString(methods)
	} else {
		b.WriteString("\n")
		b.WriteString(fallbackServiceMethod(p, seam))
	}

	b.WriteString("\n\n")
	fmt.Fprintf(&b, "def initiate_svc_process(request: Dict[str, Any]) -> Dict[str, Any]:\n")
	b.WriteString("    \"\"\"Service entry point: request JSON in, response JSON out.\"\"\"\n")
	b.WriteString("    if not isinstance(request, dict):\n")
	b.WriteString("        raise TypeError(\"request must be a dict\")\n")
	b.WriteString("    values = {name: request.get(name) for name in ENTRY_FIELDS}\n")
	b.WriteString("    for field_name, param_name in INPUT_FIELD_MAP:\n")
	b.WriteString("        if field_name in request and values.get(param_name) is None:\n")
	b.WriteString("            values[param_name] = request[field_name]\n")
	fmt.Fprintf(&b, "    service = %sService()\n", camel)
	b.WriteString("    try:\n")
	b.WriteString("        result = service.process_request(**values)\n")
	b.WriteString("    except Exception as ex:  # boundary: report, never raise through the caller\n")
	b.WriteString("        logger.error(\"service failed: %s\", ex)\n")
	b.WriteString("        return {\"status\": \"ERROR\", \"error\": str(ex), \"fields\": {}}\n")
	b.WriteString("    if isinstance(result, dict):\n")
	b.WriteString("        return result\n")
	b.WriteString("    return {\"status\": \"SUCCESS\", \"error\": None, \"fields\": {}}\n")
	return b.String()
}

func fallbackServiceExtras(p *Plan) string {
	return ""
}

func fallbackServiceMethod(p *Plan, seam string) string {
	var b strings.Builder
	params := serviceParams(p)
	decls := make([]string, len(params))
	for i, n := range params {
		decls[i] = n + ": Any"
	}
	sig := "self"
	if len(decls) > 0 {
		sig += ", " + strings.Join(decls, ", ")
	}
	fmt.Fprintf(&b, "    def process_request(%s) -> Any:\n", sig)
	b.WriteString("        \"\"\"No statement unit was available; see TRANSPORT.md.\"\"\"\n")
	b.WriteString("        # tuxconv:TODO[svcgen]: statement body requires the parsed source unit\n")
	fmt.Fprintf(&b, "        self._%s(None)\n", seam)
	b.WriteString("        return {\"status\": \"SUCCESS\", \"error\": None, \"fields\": {}}\n")
	return b.String()
}

func buildExternals(p *Plan, pkg, seam string) string {
	label := strings.TrimSpace(p.TPCallService)
	if label == "" {
		label = seam
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\"\"\"External boundaries for %s.\n\nThis module is an external stub: it stands in for outbound Tuxedo calls\nand project helpers whose source is not supplied. Replace a stub or inject a\ncallable through the service constructor.\n\"\"\"\n", docSafe(p.Service))
	b.WriteString("import logging\nfrom typing import Any\n\n")
	fmt.Fprintf(&b, "logger = logging.getLogger(\"app.%s.externals\")\n\n\n", pkg)
	b.WriteString("class SvcCallError(Exception):\n")
	b.WriteString("    \"\"\"A failed outbound Tuxedo call: tpcode, tpurcode and message.\"\"\"\n\n")
	b.WriteString("    TPESVCERR = 9\n\n")
	b.WriteString("    def __init__(self, message: str = \"\", tpurcode: int = 0, tpcode: int = 9):\n")
	b.WriteString("        super().__init__(message)\n")
	b.WriteString("        self.message = message\n")
	b.WriteString("        self.tpurcode = tpurcode\n")
	b.WriteString("        self.tpcode = tpcode\n\n\n")
	b.WriteString("# TRANSPORT: external stub - the outbound service is not supplied.\n")
	fmt.Fprintf(&b, "def %s(request) -> None:\n", seam)
	fmt.Fprintf(&b, "    \"\"\"Stub for outbound Tuxedo service %s.\"\"\"\n", docSafe(label))
	b.WriteString("    raise NotImplementedError(\n")
	fmt.Fprintf(&b, "        %s)\n", pyStr(label+" is an external Tuxedo service; replace "+pkg+"_externals."+seam+" or inject "+seam+"="))
	for _, cname := range externalHelperNames(p) {
		pyname := externalHelperPyName(cname)
		b.WriteString("\n\n")
		fmt.Fprintf(&b, "# TRANSPORT: external helper stub - %s source not supplied.\n", docSafe(cname))
		fmt.Fprintf(&b, "def %s(code: str = \"\", *args: Any, **kwargs: Any) -> str:\n", pyname)
		fmt.Fprintf(&b, "    \"\"\"Stub for legacy helper %s; falls back to the code unchanged.\"\"\"\n", docSafe(cname))
		fmt.Fprintf(&b, "    logger.debug(\"%%s stub for %%s\", code, %s)\n", pyStr(cname))
		b.WriteString("    return code\n")
	}
	return b.String()
}

func buildTransport(p *Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s - transport ledger\n\n", docSafe(p.Service))
	fmt.Fprintf(&b, "Source: %s (generated by svcgen).\n\n", docSafe(p.SourcePath))
	b.WriteString("## Executable statements\n\n")
	fmt.Fprintf(&b, "Statement count: %d\n\n", len(p.Statements))
	if len(p.Statements) == 0 {
		b.WriteString("None.\n")
	} else {
		b.WriteString("| Constant | Source span | Kind |\n")
		b.WriteString("|---|---|---|\n")
		for _, st := range p.Statements {
			fmt.Fprintf(&b, "| %s | %s:%d-%d | %s |\n", st.Name, p.SourcePath, st.StartLine, st.EndLine, string(st.Kind))
		}
	}
	b.WriteString("\n## Fields\n\n")
	fmt.Fprintf(&b, "- Inputs: %d\n", len(p.Inputs))
	fmt.Fprintf(&b, "- Send: %d unique (%d write operations)\n", len(p.SendFields), len(p.Send))
	fmt.Fprintf(&b, "- Recv: %d\n", len(p.Recv))
	b.WriteString("\n## Refusals\n\n")
	if len(p.ArityErrors) == 0 {
		b.WriteString("None.\n")
	} else {
		for _, errText := range p.ArityErrors {
			fmt.Fprintf(&b, "- %s\n", errText)
		}
	}
	b.WriteString("\n## Translation\n\n")
	b.WriteString("- Conditions, loops, SQL sites, logging, FML reads/writes and transaction markers are translated from the statement tree in source order.\n")
	b.WriteString("- SQL statements are repository methods; they execute at their original site and SQLCODE guards stay in the body.\n")
	b.WriteString("- Transaction begin/commit markers become `with self.repo.transaction():`; abort marks rollback-only.\n")
	b.WriteString("- The outbound tpcall target and unresolved helpers are external stubs in the externals module.\n")
	return b.String()
}

func buildRepositoryTest(p *Plan, pkg string, rowShape []string) string {
	var b strings.Builder
	b.WriteString("\"\"\"Provenance tests for the generated repository constants.\n\nGenerated by tuxconv svcgen. Each statement constant is compared against the\noriginal source after whitespace normalisation. No database is imported.\n\"\"\"\n")
	b.WriteString("import importlib\nimport pathlib\nimport re\nimport sys\nimport types\nimport unittest\n\n")
	b.WriteString("sys.modules.setdefault(\"oracledb\", types.ModuleType(\"oracledb\"))\n\n")
	b.WriteString("if \"core.db_router\" not in sys.modules:\n")
	b.WriteString("    try:\n")
	b.WriteString("        import core.db_router  # noqa: F401\n")
	b.WriteString("    except ImportError:\n")
	b.WriteString("        core_pkg = types.ModuleType(\"core\")\n")
	b.WriteString("        core_pkg.__path__ = []\n")
	b.WriteString("        db_router_mod = types.ModuleType(\"core.db_router\")\n\n")
	b.WriteString("        class DatabaseRouter:\n")
	b.WriteString("            def get_connection(self, mode=None):\n")
	b.WriteString("                raise RuntimeError(\"test stub: database access is disabled\")\n\n")
	b.WriteString("        class DbMode:\n")
	b.WriteString("            READ = \"READ\"\n")
	b.WriteString("            WRITE = \"WRITE\"\n\n")
	b.WriteString("        db_router_mod.DatabaseRouter = DatabaseRouter\n")
	b.WriteString("        db_router_mod.DbMode = DbMode\n")
	b.WriteString("        sys.modules.setdefault(\"core\", core_pkg)\n")
	b.WriteString("        sys.modules[\"core.db_router\"] = db_router_mod\n")
	b.WriteString("        sys.modules[\"core\"].db_router = db_router_mod\n\n")
	b.WriteString("HERE = pathlib.Path(__file__).resolve().parent\n")
	b.WriteString("if str(HERE) not in sys.path:\n")
	b.WriteString("    sys.path.insert(0, str(HERE))\n\n")
	fmt.Fprintf(&b, "repository = importlib.import_module(%s)\n\n", pyStr(pkg+"_repository"))
	b.WriteString("statement_names = (")
	if len(p.Statements) == 0 {
		b.WriteString(")\n")
	} else {
		b.WriteString("\n")
		for _, st := range p.Statements {
			fmt.Fprintf(&b, "    %s,\n", pyStr(st.Name))
		}
		b.WriteString(")\n")
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "source_spans = {\n")
	for _, st := range p.Statements {
		fmt.Fprintf(&b, "    %s: (%d, %d),\n", pyStr(st.Name), st.StartLine, st.EndLine)
	}
	b.WriteString("}\n\n")
	fmt.Fprintf(&b, "source_path = %s\n\n\n", pyStr(p.SourcePath))
	b.WriteString(`def normalise(text):
    text = re.sub(r"/\*.*?\*/", " ", text, flags=re.S)
    text = re.sub(r"--[^\n]*", " ", text)
    text = re.sub(r"\bEXEC\s+SQL\b", " ", text, flags=re.I)
    return re.sub(r"\s+", " ", text).strip()


_TOKEN = re.compile(
    r"""'(?:[^']|'')*'|"(?:[^"]|"")*"|:[ \t]*[A-Za-z_][A-Za-z0-9_]*|[A-Za-z_][A-Za-z0-9_$#]*|[0-9]+(?:\.[0-9]+)?|\|\||>=|<=|<>|!=|:=|[^\s]""",
    re.S,
)


def sql_tokens(text):
    out = []
    for token in _TOKEN.findall(text):
        if token.startswith(":"):
            token = ":" + token[1:].strip()
        out.append(token)
    if out and out[-1] == ";":
        out.pop()
    return out


def _word_char(ch):
    return ch.isalnum() or ch == "_"


def strip_select_into(sql):
    out = []
    i = 0
    n = len(sql)
    lower = sql.lower()
    while i < n:
        if sql[i] == "'":
            j = i + 1
            while j < n:
                if sql[j] == "'":
                    if j + 1 < n and sql[j + 1] == "'":
                        j += 2
                        continue
                    j += 1
                    break
                j += 1
            out.append(sql[i:j])
            i = j
            continue
        if lower.startswith("into", i):
            before = sql[i - 1] if i else " "
            after = sql[i + 4] if i + 4 < n else " "
            if not _word_char(before) and not _word_char(after) and not re.search(r"\breturning\b", "".join(out), re.I):
                j = i + 4
                while j < n and sql[j].isspace():
                    j += 1
                if j < n and sql[j] == ":":
                    depth = 0
                    k = j
                    cut = n
                    while k < n:
                        if sql[k] == "'":
                            k += 1
                            while k < n:
                                if sql[k] == "'":
                                    if k + 1 < n and sql[k + 1] == "'":
                                        k += 2
                                        continue
                                    k += 1
                                    break
                                k += 1
                            continue
                        ch = sql[k]
                        if ch == "(":
                            depth += 1
                        elif ch == ")":
                            depth -= 1
                        elif depth == 0 and lower.startswith("from", k):
                            b = sql[k - 1] if k else " "
                            a = sql[k + 4] if k + 4 < n else " "
                            if not _word_char(b) and not _word_char(a):
                                cut = k
                                break
                        k += 1
                    i = cut
                    continue
        out.append(sql[i])
        i += 1
    return "".join(out)


def resolve_source():
    candidates = [pathlib.Path(source_path)]
    here = pathlib.Path(__file__).resolve()
    for parent in here.parents:
        candidates.append(parent / source_path)
    for candidate in candidates:
        if candidate.exists():
            return candidate
    return None


class ProvenanceTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.source_file = resolve_source()
        if cls.source_file is None:
            raise unittest.SkipTest("source file not present: " + source_path)
        cls.source_lines = cls.source_file.read_text().splitlines()

    def source_tokens(self, name):
        start, end = source_spans[name]
        raw = "\n".join(self.source_lines[start - 1:end])
        return sql_tokens(strip_select_into(normalise(raw)))

    def test_statements_match_source(self):
        for name in statement_names:
            with self.subTest(statement=name):
                constant = sql_tokens(normalise(getattr(repository, name)))
                self.assertEqual(constant, self.source_tokens(name))

    def test_statements_are_in_source_order(self):
        positions = [source_spans[name][0] for name in statement_names]
        self.assertEqual(sorted(positions), positions)

    def test_selects_have_no_host_into(self):
        for name in statement_names:
            with self.subTest(statement=name):
                sql = getattr(repository, name)
                if re.match(r"\s*SELECT\b", sql, re.I) and not re.search(r"\bRETURNING\b", sql, re.I):
                    self.assertIsNone(re.search(r"\bINTO\s*:", sql, re.I))


`)
	b.WriteString("class ShapeTests(unittest.TestCase):\n")
	b.WriteString("    def test_row_columns_shape(self):\n")
	b.WriteString("        self.assertIsInstance(repository.ROW_COLUMNS, tuple)\n")
	fmt.Fprintf(&b, "        self.assertEqual(%d, len(repository.ROW_COLUMNS))\n\n\n", len(rowShape))
	b.WriteString("if __name__ == \"__main__\":\n")
	b.WriteString("    unittest.main()\n")
	return b.String()
}
