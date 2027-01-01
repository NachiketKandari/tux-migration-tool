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
	var out []templates.StructSpec
	for _, h := range p.FnHelpers {
		ret := strings.TrimSpace(h.Return)
		ret = strings.TrimSpace(strings.TrimLeft(ret, "*[]"))
		if !strings.HasPrefix(ret, "models.") {
			continue
		}
		name := strings.TrimPrefix(ret, "models.")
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
	i := len(stmt)
	for i > 0 && (stmt[i-1] == '_' || stmt[i-1] == ' ' || stmt[i-1] == '\t' || stmt[i-1] == '*' ||
		(stmt[i-1] >= 'a' && stmt[i-1] <= 'z') || (stmt[i-1] >= 'A' && stmt[i-1] <= 'Z') || (stmt[i-1] >= '0' && stmt[i-1] <= '9')) {
		i--
	}
	tail := strings.TrimSpace(stmt[i:])
	if tail == "" {
		return "", "", false
	}
	// Last identifier is the field name; anything before it is the type.
	k := strings.LastIndexAny(tail, " \t")
	if k < 0 {
		return "", "", false
	}
	name = strings.TrimSpace(tail[k+1:])
	typ = strings.TrimSpace(tail[:k] + stmt[:i])
	if name == "" || typ == "" {
		return "", "", false
	}
	return typ, name, true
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
