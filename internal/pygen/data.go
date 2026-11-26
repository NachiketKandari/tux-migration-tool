package pygen

import (
	"path/filepath"
	"strconv"
	"strings"

	"tux-migration-tool/internal/contract"
	"tux-migration-tool/internal/pyplan"
	"tux-migration-tool/internal/templates"
)

// Template data payloads — the field names are the template surface (BP-3).

type headerData struct {
	Module, SourcePath, ServiceName, Entry string
	Shape, DMLLoop                         string
	RouterClass, WrapperImport, LoggerName string
	ChunkSize                              int
}

type constData struct {
	Name, SQL string
	// SourceRef is the `file:start-end` provenance comment rendered above the
	// constant. The reference conversion carries one on every statement; it
	// makes the emitted SQL reviewable against the .pc without a diff.
	SourceRef string
}

type dalFetchData struct{ Name, Const, Source string }

type dalDMLData struct {
	Name, Const, Mode         string
	HasBinds                  bool
	Projection, RowProjection string
}

type phaseData struct {
	Index                 int
	Method, Cursor, Table string
	FetchFn, DMLFn, Mode  string
	ReadMode, WriteMode   string
}

type entryCall struct{ Key, Method string }

type entrypointData struct {
	Entrypoint, ServiceName string
	Calls                   []entryCall
}

type serviceHeadData struct {
	ClassName, ServiceName, SourcePath, RouterClass string
}

type repoData struct {
	Name, Const, Const2 string
	BindKwargs, Doc     string
	ReadMode, WriteMode string
	Binds               []string
	HasBinds            bool
	// OutBinds are DML RETURNING targets. The template declares each as a
	// driver variable before execute and returns the single value; BindAll is
	// the kwargs map including those variables. The method signature keeps
	// only Binds — the legacy batch is not asked to supply an OUT target.
	OutBinds    []string
	HasOutBinds bool
	BindAll     string
	// BindNames is the bind set as a Python list literal, for the repository
	// trace (`binds=['sql_a', ...]`) — names only, never values.
	BindNames string
	// NoRowsIsError mirrors the legacy SQLCODE guard's polarity: does an
	// empty result count as a failure? The templates use it to decide whether
	// a single-row fetch that came back empty raises or returns None.
	//
	// It is a bool rather than the policy itself because the templates need a
	// decision, and "unset" must map to the pre-existing behaviour rather than
	// to a default polarity. Strict reads it directly; tolerant and unset both
	// read false.
	NoRowsIsError bool
	// ErrPolicyName is the source's own word for the policy, rendered into the
	// docstring so a reader of the generated Python can see that the polarity
	// came from the legacy guard rather than from a guess. Empty when the
	// source stated no contract.
	ErrPolicyName string
}

type serviceShellData struct {
	RepoName, ClassName, ServiceName string
	SourcePath, RouterClass          string
	WriteMode, ReadMode              string
	RepoBlocks, Body                 string
}

func renderHeader(prov templates.Provider, p *pyplan.Plan, sourcePath string) string {
	return render(prov, templates.PyBatchHeader, headerData{
		Module: p.Module, SourcePath: sourcePath, ServiceName: p.ServiceName, Entry: p.Flow.Entry,
		Shape: p.Shape, DMLLoop: p.DMLLoop,
		RouterClass: p.Wrapper.RouterClass, WrapperImport: p.Wrapper.Import, LoggerName: p.LoggerName,
		ChunkSize: p.ChunkSize,
	})
}

// renderRepoMethod renders one repository method by its kind.
func renderRepoMethod(prov templates.Provider, p *pyplan.Plan, m pyplan.RepoMethod, sourcePath string) string {
	d := repoData{
		Name: m.Name, Doc: repoDoc(m, sourcePath),
		ReadMode: p.Wrapper.ReadMode, WriteMode: p.Wrapper.WriteMode,
		Binds: m.Binds, HasBinds: len(m.Binds) > 0, BindKwargs: kwargs(m.Binds),
		OutBinds: m.OutBinds, HasOutBinds: len(m.OutBinds) > 0,
		BindAll:   kwargs(append(append([]string{}, m.Binds...), m.OutBinds...)),
		BindNames: pyStrList(append(append([]string{}, m.Binds...), m.OutBinds...)),
		// The legacy guard decides whether an empty result is a failure. Only
		// an explicit strict verdict raises; tolerant and unset keep the
		// pre-existing return-None behaviour, because "the source said
		// nothing" is not the same claim as "the source said tolerant".
		NoRowsIsError: m.ErrPolicy == contract.PolicyStrict,
	}
	if m.ErrPolicy.IsSet() {
		d.ErrPolicyName = string(m.ErrPolicy)
	}
	if len(m.Consts) > 0 {
		d.Const = m.Consts[0]
	}
	if len(m.Consts) > 1 {
		d.Const2 = m.Consts[1]
	}
	switch {
	case m.Kind == "rebuild":
		return render(prov, templates.PyBatchRepoRebuild, d)
	case m.QueryKind == "SELECT_MULTI":
		return render(prov, templates.PyBatchRepoFetchIt, d)
	case m.QueryKind == "SELECT_SINGLE":
		return render(prov, templates.PyBatchRepoFetchOne, d)
	default:
		return render(prov, templates.PyBatchRepoDML, d)
	}
}

func repoDoc(m pyplan.RepoMethod, sourcePath string) string {
	var doc string
	switch m.Kind {
	case "rebuild":
		doc = "Rebuilds the staging table (truncate + insert)."
	case "fetch":
		doc = "Fetches rows (READ mode)."
	default:
		doc = "Executes the DML (WRITE mode)."
	}
	if ref := sourceRef(sourcePath, m.SrcLine, m.SrcEnd); ref != "" {
		doc += " Source: " + ref + "."
	}
	if len(m.OutBinds) > 0 {
		doc += " Returns the RETURNING OUT bind (" + strings.Join(m.OutBinds, ", ") + ")."
	}
	return doc
}

// sourceRef renders the provenance comment both the constants and the
// method docstrings carry: `<source>.pc:168-189`.
func sourceRef(path string, start, end int) string {
	if path == "" || start <= 0 {
		return ""
	}
	base := filepath.Base(path)
	if end > start {
		return base + ":" + strconv.Itoa(start) + "-" + strconv.Itoa(end)
	}
	return base + ":" + strconv.Itoa(start)
}

// kwargs renders the oracledb named-bind kwargs: {"a": a, "b": b}.
func kwargs(binds []string) string {
	if len(binds) == 0 {
		return ""
	}
	parts := make([]string, len(binds))
	for i, b := range binds {
		parts[i] = strconv.Quote(b) + ": " + b
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// pyStrList renders a string slice as a Python list literal (names only).
func pyStrList(names []string) string {
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = strconv.Quote(n)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
