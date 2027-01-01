package gen

import (
	"fmt"
	"sort"
	"strings"
)

// DetCallRef identifies one planned/emitted store call in a deterministic
// controller or fn-helper body.
type DetCallRef struct {
	Receiver string
	Name     string
	CtxName  string
	Tx       string
	QueryID  string
	Line     int
}

// Spelling renders the Receiver.Name spelling without the call parens.
func (r DetCallRef) Spelling() string {
	if r.Receiver == "" {
		return r.Name
	}
	return r.Receiver + "." + r.Name
}

// DetHelperRef identifies one planned/emitted same-file helper call.
type DetHelperRef struct {
	GoName string
	Line   int
}

// DetOmitted is one planned call/helper the renderer did not emit.
type DetOmitted struct {
	Kind       string // "store" | "helper"
	Name       string
	QueryID    string
	Line       int
	ReasonCode string
	Detail     string
}

// DeterministicRender is the full render contract for one deterministic
// controller/fn-helper body: the body plus the emitted/omitted/planned
// inventories the gates validate against.
type DeterministicRender struct {
	Body           string
	EmittedCalls   []DetCallRef
	PlannedCalls   []DetCallRef
	EmittedHelpers []DetHelperRef
	PlannedHelpers []DetHelperRef
	OmittedCalls   []DetOmitted
	OmittedHelpers []DetOmitted
	TxWrapped      bool
	DeclaredNames  []string
}

func detCallRef(dc *detCall) DetCallRef {
	return DetCallRef{
		Receiver: dc.call.Receiver,
		Name:     dc.call.Name,
		CtxName:  dc.call.CtxName,
		Tx:       dc.call.Tx,
		QueryID:  dc.queryID,
		Line:     dc.line,
	}
}

func detHelperRef(h detHelper) DetHelperRef {
	return DetHelperRef{GoName: h.goName, Line: h.line}
}

// detFilterLocals keeps only locals owned by emitted helpers (or locals with
// no owner record). allowed=nil keeps every local.
func detFilterLocals(locals map[string]detLocal, owners map[string]map[string]bool, allowed map[string]bool) map[string]detLocal {
	if allowed == nil {
		return locals
	}
	out := make(map[string]detLocal, len(locals))
	for host, loc := range locals {
		own := owners[host]
		if len(own) == 0 {
			out[host] = loc
			continue
		}
		for owner := range own {
			if allowed[owner] {
				out[host] = loc
				break
			}
		}
	}
	return out
}

// detEmittedProducers indexes row producers from emitted calls only, in
// legacy source order.
func detEmittedProducers(ordered []*detCall, emitted map[*detCall]bool) map[string]detProducer {
	producers := map[string]detProducer{}
	for _, dc := range ordered {
		if emitted == nil || emitted[dc] {
			detRegisterProducer(producers, dc)
		}
	}
	return producers
}

func detOmittedTodo(kind, name string, line int, detail string) string {
	if kind == "helper" {
		return fmt.Sprintf("// tuxconv:TODO %s: helper %s at line %d — %s",
			CallNotRenderedMark, name, line, detail)
	}
	return fmt.Sprintf("// tuxconv:TODO %s: store call %s at line %d — %s",
		CallNotRenderedMark, name, line, detail)
}

func sortedOmittedItems(items []detOmittedItem) []detOmittedItem {
	out := make([]detOmittedItem, len(items))
	copy(out, items)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].line != out[j].line {
			return out[i].line < out[j].line
		}
		if out[i].kind != out[j].kind {
			return out[i].kind < out[j].kind
		}
		return out[i].name < out[j].name
	})
	return out
}

type detOmittedItem struct {
	kind    string
	name    string
	queryID string
	line    int
	detail  string
}

// detCollectOmitted builds the omitted call/helper inventories and their
// stable TODO lines from the renderer's final emitted sets.
func detCollectOmitted(flowR *detFlowRenderer, ordered []*detCall, helpers []detHelper) (items []detOmittedItem, omittedCalls []DetOmitted, omittedHelpers []DetOmitted) {
	for _, dc := range ordered {
		if flowR.emittedCalls[dc] {
			continue
		}
		ref := detCallRef(dc)
		detail := flowR.omittedDetail(dc.line)
		items = append(items, detOmittedItem{kind: "store", name: ref.Spelling(), queryID: dc.queryID, line: dc.line, detail: detail})
		omittedCalls = append(omittedCalls, DetOmitted{Kind: "store", Name: ref.Spelling(), QueryID: dc.queryID, Line: dc.line, ReasonCode: CallNotRenderedMark, Detail: detail})
	}
	for i := range helpers {
		h := &helpers[i]
		if flowR.emittedHelpers[h] {
			continue
		}
		detail := flowR.omittedDetail(h.line)
		items = append(items, detOmittedItem{kind: "helper", name: h.goName, line: h.line, detail: detail})
		omittedHelpers = append(omittedHelpers, DetOmitted{Kind: "helper", Name: h.goName, Line: h.line, ReasonCode: CallNotRenderedMark, Detail: detail})
	}
	sort.SliceStable(omittedCalls, func(i, j int) bool {
		if omittedCalls[i].Line != omittedCalls[j].Line {
			return omittedCalls[i].Line < omittedCalls[j].Line
		}
		return omittedCalls[i].Name < omittedCalls[j].Name
	})
	sort.SliceStable(omittedHelpers, func(i, j int) bool {
		if omittedHelpers[i].Line != omittedHelpers[j].Line {
			return omittedHelpers[i].Line < omittedHelpers[j].Line
		}
		return omittedHelpers[i].Name < omittedHelpers[j].Name
	})
	return items, omittedCalls, omittedHelpers
}

func detEmittedOrdered(ordered []*detCall, emitted map[*detCall]bool) []*detCall {
	var out []*detCall
	for _, dc := range ordered {
		if emitted[dc] {
			out = append(out, dc)
		}
	}
	return out
}

func detEmittedHelpersList(helpers []detHelper, emitted map[*detHelper]bool) []detHelper {
	var out []detHelper
	for i := range helpers {
		if emitted[&helpers[i]] {
			out = append(out, helpers[i])
		}
	}
	return out
}

// detEmittedHelperNames returns the GoName set of emitted helpers.
func detEmittedHelperNames(helpers []detHelper, emitted map[*detHelper]bool) map[string]bool {
	out := map[string]bool{}
	for i := range helpers {
		if emitted[&helpers[i]] {
			out[helpers[i].goName] = true
		}
	}
	return out
}

// detHelperNameSet returns all helper goNames in a slice.
func detHelperNameSet(helpers []detHelper) map[string]bool {
	out := map[string]bool{}
	for i := range helpers {
		out[helpers[i].goName] = true
	}
	return out
}

func detSameCallSet(a map[*detCall]bool, ordered []*detCall, b map[*detCall]bool) bool {
	for _, dc := range ordered {
		if a[dc] != b[dc] {
			return false
		}
	}
	return true
}

func detSameHelperNameSet(a map[string]bool, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// detDeclaredNames extracts the variable name from "var <name> <type>"
// declaration lines recorded at method scope.
func detDeclaredNames(decls []string) []string {
	var out []string
	for _, ln := range decls {
		fields := strings.Fields(strings.TrimSpace(ln))
		if len(fields) >= 2 && fields[0] == "var" {
			out = append(out, fields[1])
		}
	}
	return out
}
