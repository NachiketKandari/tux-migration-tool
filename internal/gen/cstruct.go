package gen

import (
	"regexp"
	"strings"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/templates"
)

var cStructDefRe = regexp.MustCompile(`(?s)\bstruct\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{(.*?)\}\s*;`)

// helperStructModels emits model structs for same-file helper return types
// whose Go signature references models.<Name> (e.g. a C struct return
// converted to *models.StProfitLoss). Only structs declared in the source
// are emitted; unknown fields/struct pointers degrade to string/any so the
// generated package compiles while the typed seam stays visible.
func (s *Service) helperStructModels(p *plan.Plan, have map[string]bool) []templates.StructSpec {
	if p == nil || s == nil || strings.TrimSpace(s.source) == "" {
		return nil
	}
	defs := parseCStructDefs(s.source)
	if len(defs) == 0 {
		return nil
	}
	var want []string
	addType := func(typ string) {
		name := modelTypeName(typ)
		if name != "" {
			want = append(want, name)
		}
	}
	for _, h := range p.FnHelpers {
		addType(h.Return)
		for _, pp := range h.Params {
			addType(pp.Type)
		}
	}
	for _, st := range p.Stubs {
		addType(st.Return)
		for _, pp := range st.Params {
			addType(pp.Type)
		}
	}
	var out []templates.StructSpec
	for _, name := range want {
		if name == "" || have[name] {
			continue
		}
		var fieldsSrc string
		for _, def := range defs {
			if common.CamelGo(def.name) == name {
				fieldsSrc = def.body
				break
			}
		}
		if fieldsSrc == "" {
			continue
		}
		spec := templates.StructSpec{Name: name}
		seen := map[string]bool{}
		for _, stmt := range strings.Split(fieldsSrc, ";") {
			stmt = strings.TrimSpace(stripCComments(stmt))
			if stmt == "" {
				continue
			}
			typ, fld, ok := parseCStructField(stmt)
			if !ok || fld == "" {
				continue
			}
			gname := common.Export(common.CamelGo(fld))
			if !validGoIdent(gname) || seen[gname] {
				continue
			}
			seen[gname] = true
			spec.Fields = append(spec.Fields, templates.FieldSpec{
				Name: gname,
				Type: cStructFieldGoType(typ),
			})
		}
		if len(spec.Fields) > 0 {
			out = append(out, spec)
			have[name] = true
		}
	}
	return out
}

// modelTypeName extracts the models.<Name> identifier from a Go type spelling
// (stripping pointers/slices), "" for non-model types.
func modelTypeName(typ string) string {
	t := strings.TrimSpace(typ)
	for {
		switch {
		case strings.HasPrefix(t, "*"):
			t = strings.TrimSpace(t[1:])
		case strings.HasPrefix(t, "[]"):
			t = strings.TrimSpace(t[2:])
		default:
			goto done
		}
	}
done:
	if !strings.HasPrefix(t, "models.") {
		return ""
	}
	name := strings.TrimPrefix(t, "models.")
	if name == "" || !isAliasIdentStart(name[0]) {
		return ""
	}
	for i := 1; i < len(name); i++ {
		if !isAliasIdentByte(name[i]) {
			return ""
		}
	}
	return name
}

func stripCComments(s string) string {
	for {
		i := strings.Index(s, "/*")
		if i < 0 {
			break
		}
		j := strings.Index(s[i+2:], "*/")
		if j < 0 {
			s = s[:i]
			break
		}
		s = s[:i] + " " + s[i+2+j+2:]
	}
	if i := strings.Index(s, "//"); i >= 0 {
		s = s[:i]
	}
	return s
}

// cStructDef is one C struct definition in source order. The ordered slice
// (not a map) keeps helperStructModels deterministic when two C names
// normalize to the same Go type name.
type cStructDef struct {
	name string
	body string
}

func parseCStructDefs(src string) []cStructDef {
	var out []cStructDef
	seen := map[string]bool{}
	for _, m := range cStructDefRe.FindAllStringSubmatch(src, -1) {
		if len(m) == 3 && m[1] != "" && !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, cStructDef{name: m[1], body: m[2]})
		}
	}
	return out
}

func validGoIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			continue
		}
		if i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

// parseCStructField splits `type [*]name[array]` into type and field name.
func parseCStructField(stmt string) (typ, name string, ok bool) {
	stmt = strings.TrimSpace(stmt)
	if stmt == "" || strings.HasPrefix(stmt, "#") {
		return "", "", false
	}
	// Remove array suffix on the declarator.
	for {
		i := strings.LastIndex(stmt, "[")
		j := strings.LastIndex(stmt, "]")
		if i >= 0 && j > i && strings.TrimSpace(stmt[j+1:]) == "" {
			stmt = strings.TrimSpace(stmt[:i])
			continue
		}
		break
	}
	// Split the declaration into the leading type tokens and the trailing
	// declarator. A pointer marker may be attached to either side
	// (`char *name`, `char* name`); reject malformed names such as `bad$name`
	// instead of trimming to a valid suffix.
	fields := strings.Fields(stmt)
	if len(fields) < 2 {
		return "", "", false
	}
	decl := fields[len(fields)-1]
	typ = strings.Join(fields[:len(fields)-1], " ")
	for strings.HasPrefix(decl, "*") {
		typ += " *"
		decl = strings.TrimPrefix(decl, "*")
	}
	if decl == "" || !validGoIdent(decl) {
		return "", "", false
	}
	typ = strings.TrimSpace(typ)
	if typ == "" {
		return "", "", false
	}
	return typ, decl, true
}

func cStructTypeName(t string) (string, bool) {
	for _, kw := range []string{"struct ", "union "} {
		if strings.HasPrefix(t, kw) {
			name := strings.TrimSpace(strings.TrimPrefix(t, kw))
			if name == "" || strings.ContainsAny(name, " *()[]{};,") {
				return "", false
			}
			for i := 0; i < len(name); i++ {
				if !isAliasIdentByte(name[i]) {
					return "", false
				}
			}
			return name, true
		}
	}
	return "", false
}

func cStructFieldGoType(ctype string) string {
	t := strings.TrimSpace(ctype)
	ptr := false
	for strings.HasSuffix(t, "*") {
		ptr = true
		t = strings.TrimSpace(strings.TrimSuffix(t, "*"))
	}
	t = strings.Join(strings.Fields(t), " ")
	if name, ok := cStructTypeName(t); ok {
		if ptr {
			return "any"
		}
		return "models." + common.CamelGo(name)
	}
	switch t {
	case "char", "varchar", "unsigned char", "signed char":
		return "string"
	case "double":
		return "float64"
	case "float":
		return "float32"
	case "long", "long long", "unsigned long", "unsigned long long", "time_t":
		return "int64"
	case "int", "short", "unsigned", "unsigned int", "unsigned short", "signed int":
		return "int"
	case "bool", "_Bool":
		return "bool"
	default:
		if ptr {
			return "any"
		}
		return "string"
	}
}
