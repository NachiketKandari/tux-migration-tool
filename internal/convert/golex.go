package convert

import (
	"go/scanner"
	"go/token"
	"strings"
)

// stripGoCommentsAndStrings returns the code-only token stream of src: Go
// comments, interpreted and raw string literals, and rune literals are
// dropped; every remaining token is emitted separated by whitespace. It is
// deliberately tolerant of sources that do not parse as a complete file
// (bodies are fragments), because the Tuxedo gate runs on model output and
// must still inspect malformed attempts.
func stripGoCommentsAndStrings(src string) string {
	fset := token.NewFileSet()
	file := fset.AddFile("body.go", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, []byte(src), func(token.Position, string) {}, scanner.ScanComments)
	var b strings.Builder
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.COMMENT || tok == token.STRING || tok == token.CHAR {
			b.WriteByte('\n')
			continue
		}
		if lit != "" {
			b.WriteString(lit)
		} else {
			b.WriteString(tok.String())
		}
		b.WriteByte(' ')
	}
	return b.String()
}
