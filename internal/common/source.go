package common

import (
	"path/filepath"
	"strings"
)

// ProcSourceExts are the filename extensions accepted as Pro*C sources.
//
// `.pc`/`.pcf` are the conventional spellings; `.spz`/`.spc` are aliases used
// by some shops for the same embedded-SQL C source. Keeping the set here means
// every walker (CLI directory mode, IR corpus mode, the web upload) accepts the
// same sources instead of each hard-coding its own list.
var ProcSourceExts = []string{".pc", ".pcf", ".spz", ".spc"}

// IsProcSource reports whether name has an accepted Pro*C extension. The match
// is case-insensitive; the file's directory is ignored.
func IsProcSource(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	for _, want := range ProcSourceExts {
		if ext == want {
			return true
		}
	}
	return false
}

// ProcSourceLabel renders the accepted set for a user-facing message, e.g.
// ".pc/.pcf/.spz/.spc".
func ProcSourceLabel() string {
	return strings.Join(ProcSourceExts, "/")
}
