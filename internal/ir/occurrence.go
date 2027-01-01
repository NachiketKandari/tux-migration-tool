package ir

import (
	"regexp"
	"strings"
)

// Occurrence describes how often an FML field appears in a message and how
// the legacy code iterates it. It is additive metadata derived from source +
// IR: Foccur32/Foccur calls, indexed host access in Fget32/Fadd32
// (`field[i]`), and the occurrence-bounded loops the corpus uses to walk
// repeated fields. Consumers use Repeated to project a DTO field as a slice
// and LoopStart/LoopEnd to synthesize deterministic iteration.
type Occurrence struct {
	Field    string `json:"field"`
	Repeated bool   `json:"repeated,omitempty"`
	// GetRepeated / AddRepeated keep request and response repetition apart:
	// a field read once as a scalar request but appended inside an occurrence
	// loop is repeated on the response side only (and vice versa).
	GetRepeated bool   `json:"get_repeated,omitempty"`
	AddRepeated bool   `json:"add_repeated,omitempty"`
	Indexed     bool   `json:"indexed,omitempty"`
	Foccur      bool   `json:"foccur,omitempty"`
	CountVar    string `json:"count_var,omitempty"`
	LoopLine    int    `json:"loop_line,omitempty"`
	LoopEnd     int    `json:"loop_end,omitempty"`
}

var (
	occFoccurRe = regexp.MustCompile(`(?i)\b(foccur32|foccur)\s*\(`)
	occLoopRe   = regexp.MustCompile(`(?i)\b(for|while)\s*\(`)
	occAssignRe = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=`)

	// occForAssignRe catches the canonical occurrence loop idiom
	// `for (i = 0; i < l_cnt; i++)` where l_cnt was assigned from Foccur.
	occLowerBoundRe = regexp.MustCompile(`[<]=\s*([A-Za-z_][A-Za-z0-9_]*)`)
)

// InferOccurrences derives per-field occurrence metadata for one source file.
// It never invents repetition: a field is repeated only when the source
// shows a Foccur32/Foccur count, an indexed Fget32/Fadd32 host access inside
// an occurrence loop, or a loop whose bound is a Foccur count.
func InferOccurrences(f *File, source string) map[string]Occurrence {
	out := map[string]Occurrence{}
	if source == "" {
		return out
	}
	lines := strings.Split(source, "\n")
	loops := scanOccurrenceLoops(lines)

	// 1. Foccur calls: record field, assigned count variable, and whether the
	// count drives a loop (`for (... l_cnt ...)`).
	for i, raw := range lines {
		line := stripOccurrenceComment(raw)
		for _, loc := range occFoccurRe.FindAllStringIndex(line, -1) {
			open := strings.Index(line[loc[0]:], "(")
			if open < 0 {
				continue
			}
			args := occurrenceCallArgs(line, loc[0]+open)
			if len(args) < 2 {
				continue
			}
			field := occurrenceFieldName(args[1])
			if field == "" {
				continue
			}
			rec := out[field]
			rec.Field = field
			rec.Foccur = true
			if m := occAssignRe.FindStringSubmatch(raw); len(m) == 2 {
				rec.CountVar = m[1]
			}
			// Direct Foccur in the loop condition is itself occurrence-bound.
			for _, lp := range loops {
				if i+1 >= lp.start && i+1 <= lp.end && strings.Contains(strings.ToLower(lp.cond), "foccur") {
					rec.Repeated = true
					rec.GetRepeated = true
					rec.LoopLine, rec.LoopEnd = lp.start, lp.end
				}
			}
			if rec.Foccur && !rec.Repeated {
				// An Foccur count names the field's repeated occurrences even
				// when the count feeds a helper/loop elsewhere.
				rec.GetRepeated = true
				rec.Repeated = true
			}
			out[field] = rec
		}
	}

	// Pair assigned Foccur counts with the loops whose bound names them.
	for field, rec := range out {
		if rec.CountVar == "" {
			continue
		}
		for _, lp := range loops {
			if occurrenceLoopBounds(lp.cond, rec.CountVar) {
				rec.Repeated = true
				rec.GetRepeated = true
				rec.LoopLine, rec.LoopEnd = lp.start, lp.end
				out[field] = rec
				break
			}
		}
	}

	// Loops whose bound is any Foccur count (not only the same field) are
	// occurrence loops: every Fget32/Fadd32 inside them is repeated traffic.
	occBound := make([]bool, len(loops))
	for i, lp := range loops {
		if strings.Contains(strings.ToLower(lp.cond), "foccur") {
			occBound[i] = true
			continue
		}
		for _, rec := range out {
			if rec.CountVar != "" && occurrenceLoopBounds(lp.cond, rec.CountVar) {
				occBound[i] = true
				break
			}
		}
	}

	// 2. Fget32/Fadd32 ops: indexed/composite host access inside a loop or a
	// field counted by Foccur marks the field repeated.
	ops := allFileFmlOps(f)
	for _, op := range ops {
		if op.Field == "" || op.Dropped {
			continue
		}
		if op.Kind != FmlGet && op.Kind != FmlAdd {
			continue
		}
		line := op.Line
		if line <= 0 {
			continue
		}
		rec := out[op.Field]
		rec.Field = op.Field
		// Composite covers indexed/expression host targets (`c_item[i]`,
		// `*p`); restrict to line text containing `[` when available so an
		// unrelated dereference does not invent repetition.
		indexed := lineHasIndexArg(lines, line, op.Field, op.Target) || fgetIndexNonZero(lines, line, op.Field)
		if indexed {
			rec.Indexed = true
		}
		containingIdx := -1
		for i := range loops {
			lp := &loops[i]
			if line >= lp.start && line <= lp.end {
				if containingIdx < 0 || lp.end-lp.start < loops[containingIdx].end-loops[containingIdx].start {
					containingIdx = i
				}
			}
		}
		repeated := false
		if op.Kind == FmlGet {
			// Request-side repetition comes from an explicit occurrence index
			// (Fget32's index argument or an indexed host) or a Foccur count
			// for this field. A scalar read elsewhere in an unrelated
			// occurrence loop stays scalar.
			repeated = indexed || rec.Foccur
		} else {
			// Response-side repetition: an add inside an occurrence-bounded
			// loop appends per occurrence, while a scalar append outside any
			// occurrence loop stays scalar.
			if indexed {
				repeated = true
			} else if containingIdx >= 0 && occBound[containingIdx] {
				repeated = true
			}
		}
		if repeated {
			rec.Repeated = true
			if op.Kind == FmlGet {
				rec.GetRepeated = true
			} else {
				rec.AddRepeated = true
			}
			if containingIdx >= 0 && rec.LoopLine == 0 {
				rec.LoopLine, rec.LoopEnd = loops[containingIdx].start, loops[containingIdx].end
			}
		}
		out[op.Field] = rec
	}

	// 3. A Foccur-field loop whose body touches the field only through a
	// host variable still marks it repeated (count-driven iteration).
	for field, rec := range out {
		if !rec.Foccur || rec.Repeated {
			continue
		}
		for _, lp := range loops {
			if rec.CountVar != "" && occurrenceLoopBounds(lp.cond, rec.CountVar) {
				rec.Repeated = true
				rec.GetRepeated = true
				if rec.LoopLine == 0 {
					rec.LoopLine, rec.LoopEnd = lp.start, lp.end
				}
				break
			}
		}
		out[field] = rec
	}

	return out
}

type occLoopRange struct {
	start int
	end   int
	cond  string
}

func scanOccurrenceLoops(lines []string) []occLoopRange {
	var loops []occLoopRange
	for i, raw := range lines {
		line := stripOccurrenceComment(raw)
		m := occLoopRe.FindStringSubmatchIndex(line)
		if m == nil {
			continue
		}
		open := strings.Index(line[m[0]:], "(")
		if open < 0 {
			continue
		}
		open += m[0]
		cond, closeIdx, ok := occBalanced(line, open)
		if !ok {
			continue
		}
		// Find the first `{` after the loop header (possibly on a later line).
		braceLine := i
		braceCol := -1
		if j := strings.Index(line[closeIdx+1:], "{"); j >= 0 {
			braceCol = closeIdx + 1 + j
		} else {
			for l := i + 1; l < len(lines); l++ {
				if j := strings.Index(lines[l], "{"); j >= 0 && strings.TrimSpace(lines[l]) != "" {
					braceLine, braceCol = l, j
					break
				}
			}
		}
		end := i
		if braceCol >= 0 {
			depth := 0
			started := false
			for l := braceLine; l < len(lines); l++ {
				text := lines[l]
				startCol := 0
				if l == braceLine {
					startCol = braceCol
				}
				for c := startCol; c < len(text); c++ {
					switch text[c] {
					case '\'', '"':
						c = occSkipLiteral(text, c)
					case '{':
						depth++
						started = true
					case '}':
						if started {
							depth--
							if depth == 0 {
								end = l
								l = len(lines)
								c = len(text)
							}
						}
					}
				}
				if started && depth == 0 {
					if end < braceLine {
						end = l
					}
					break
				}
			}
		} else if i+1 < len(lines) {
			end = i + 1
		}
		if end < i {
			end = i
		}
		loops = append(loops, occLoopRange{start: i + 1, end: end + 1, cond: cond})
	}
	return loops
}

func occurrenceLoopBounds(cond, countVar string) bool {
	cond = strings.ToLower(cond)
	if countVar == "" {
		return false
	}
	if strings.Contains(cond, strings.ToLower(countVar)) {
		return true
	}
	return false
}

func loopMentionsFieldOrCount(lp occLoopRange, field, countVar string) bool {
	if occurrenceLoopBounds(lp.cond, countVar) {
		return true
	}
	lc := strings.ToLower(lp.cond)
	return strings.Contains(lc, "foccur") ||
		(countVar != "" && strings.Contains(lc, strings.ToLower(countVar)))
}

// fgetIndexNonZero reports whether an Fget32 call on line carries a non-zero
// occurrence index in its third argument (Fget32(buf, field, index, target, len)).
func fgetIndexNonZero(lines []string, line int, field string) bool {
	if line < 1 || line > len(lines) {
		return false
	}
	text := stripOccurrenceComment(lines[line-1])
	idx := strings.Index(strings.ToLower(text), "fget32")
	if idx < 0 {
		return false
	}
	open := strings.Index(text[idx:], "(")
	if open < 0 {
		return false
	}
	args := occurrenceCallArgs(text, idx+open)
	if len(args) < 3 {
		return false
	}
	fieldArg := strings.TrimSpace(args[1])
	if field != "" && fieldArg != field && !strings.Contains(fieldArg, field) {
		return false
	}
	idxArg := strings.TrimSpace(args[2])
	return idxArg != "" && idxArg != "0"
}

func lineHasIndexArg(lines []string, line int, field, target string) bool {
	if line < 1 || line > len(lines) {
		return false
	}
	// Restrict the scan to the Fget32/Fadd32 call span itself (balanced
	// parentheses, bounded to a few continuation lines): a following
	// `if (i_err_op[i] == -1)` is not an indexed host argument of this call.
	var sb strings.Builder
	depth := 0
	started := false
	for l := line - 1; l < len(lines) && l < line+4; l++ {
		text := stripOccurrenceComment(lines[l])
		for i := 0; i < len(text); i++ {
			switch text[i] {
			case '\'', '"':
				i = occSkipLiteral(text, i)
			case '(':
				depth++
				started = true
			case ')':
				if depth > 0 {
					depth--
				}
			}
		}
		sb.WriteString(text)
		sb.WriteByte('\n')
		if started && depth == 0 {
			break
		}
	}
	callText := sb.String()
	// Only an actual indexed subscript inside the call expression counts;
	// `.arr` and ordinary helper calls do not.
	if !strings.Contains(callText, "[") {
		return false
	}
	if target != "" {
		return strings.Contains(callText, target+"[") || strings.Contains(callText, "&"+target+"[")
	}
	return true
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func occurrenceFieldName(arg string) string {
	a := strings.TrimSpace(arg)
	if n, ok := identifierArg(a); ok {
		return n
	}
	// FML field macros arrive as bare identifiers; strip casts if present.
	a = strings.TrimSpace(strings.Trim(a, "()"))
	if n, ok := identifierArg(a); ok {
		return n
	}
	return ""
}

func occurrenceCallArgs(s string, open int) []string {
	content, _, ok := occBalanced(s, open)
	if !ok {
		return nil
	}
	return splitArgs(content)
}

func occBalanced(s string, open int) (string, int, bool) {
	if open < 0 || open >= len(s) || s[open] != '(' {
		return "", 0, false
	}
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '\'', '"':
			i = occSkipLiteral(s, i)
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[open+1 : i], i, true
			}
		}
	}
	return "", 0, false
}

func occSkipLiteral(s string, i int) int {
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		if s[j] == '\\' && j+1 < len(s) {
			j++
			continue
		}
		if s[j] == q {
			return j
		}
	}
	return len(s) - 1
}

func stripOccurrenceComment(line string) string {
	if i := strings.Index(line, "//"); i >= 0 {
		line = line[:i]
	}
	for {
		i := strings.Index(line, "/*")
		if i < 0 {
			break
		}
		j := strings.Index(line[i+2:], "*/")
		if j < 0 {
			line = line[:i]
			break
		}
		line = line[:i] + " " + line[i+2+j+2:]
	}
	return line
}

func allFileFmlOps(f *File) []FmlOp {
	if f == nil {
		return nil
	}
	out := make([]FmlOp, 0, len(f.FmlOps))
	out = append(out, f.FmlOps...)
	for i := range f.Conditions {
		out = append(out, f.Conditions[i].FmlOps...)
	}
	return out
}
