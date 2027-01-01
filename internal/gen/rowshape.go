package gen

import (
	"fmt"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
)

// RowShapeSignature returns the generator's exact row-shape fingerprint for
// one query: the same rowFields derivation (including computed-column
// aliases / db tags) and rowShapeSig string ModelFile uses to decide whether
// two pinned row structs can share a declaration. Callers validating AI row
// pins must use this instead of comparing ir.Query.RowShape directly:
// identical host-var lists can still yield different db tags (for example a
// computed select item gets its sanctioned alias while a bare select keeps
// the host-var-derived tag).
func (s *Service) RowShapeSignature(queryKey string, q *ir.Query) (string, error) {
	if s == nil {
		return "", fmt.Errorf("gen: nil service")
	}
	if q == nil {
		return "", fmt.Errorf("gen: nil query")
	}
	if queryKey == "" {
		queryKey = q.ID
	}
	fields, err := s.rowFields(queryKey, q)
	if err != nil {
		return "", err
	}
	return rowShapeSig(fields), nil
}

// RowShapeSignatureFor computes RowShapeSignature with only a mapping's
// service identity available (no plan/IR service needed). Discover and the
// naming passes use it to validate proposed row pins against the generator's
// exact shape before writing the mapping.
func RowShapeSignatureFor(mapping *plan.Mapping, queryKey string, q *ir.Query) (string, error) {
	return (&Service{Mapping: mapping}).RowShapeSignature(queryKey, q)
}
