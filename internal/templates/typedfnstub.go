package templates

// TypedFnStub is one unresolved external fn rendered as a typed
// explicit-failure seam (P1): the fixed name, the inferred/declared typed
// parameter list and return type, and an explicit failure return (never a
// variadic `...any` panic placeholder). Body carries an LLM-synthesized
// implementation when the synthesis seam accepted one.
type TypedFnStub struct {
	Name       string
	Original   string
	Reason     string
	Signature  string
	Params     []ParamSpec
	Return     string
	FailReturn string // e.g. "return -1"; empty for a void function
	Kind       string
	Body       string
}

// TypedFnStubFileData renders controller/fnstubs.go with typed seams.
type TypedFnStubFileData struct {
	Package string
	Stubs   []TypedFnStub
}
