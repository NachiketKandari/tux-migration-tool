package plan

import (
	"strings"
	"testing"
)

func TestMappingValidateRejectsDuplicateRoutes(t *testing.T) {
	m := &Mapping{
		Service: "syn",
		Endpoints: []Endpoint{
			{Condition: 1, Name: "Alpha", Route: "/same"},
			{Condition: 2, Name: "Beta", Route: "/same"},
		},
	}
	err := m.Validate()
	if err == nil || !strings.Contains(err.Error(), "route \"/same\" used twice") {
		t.Fatalf("Validate duplicate route error = %v, want used twice", err)
	}
}

func TestMappingValidateRouteShape(t *testing.T) {
	cases := []string{"", "no-slash", "/", "/has space", "/has\ttab", "/ok/route"}
	for _, route := range cases {
		m := &Mapping{
			Service:   "syn",
			Endpoints: []Endpoint{{Condition: 1, Name: "Alpha", Route: route}},
		}
		err := m.Validate()
		wantOK := route == "/ok/route"
		if wantOK && err != nil {
			t.Fatalf("route %q rejected: %v", route, err)
		}
		if !wantOK && err == nil {
			t.Fatalf("route %q accepted, want rejection", route)
		}
	}
}

func TestMappingValidateDBMethodRowIdentifier(t *testing.T) {
	m := &Mapping{
		Service:   "syn",
		Endpoints: []Endpoint{{Condition: 1, Name: "Alpha", Route: "/a"}},
		DBMethods: map[string]MethodPin{
			"q1": {Name: "GetThing", Row: "not-ident"},
		},
	}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "row") {
		t.Fatalf("Validate invalid db row = %v, want row identifier error", err)
	}
}
