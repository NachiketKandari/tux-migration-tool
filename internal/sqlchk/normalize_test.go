package sqlchk

import (
	"strings"
	"testing"
)

func TestDropIntoListsDottedAndArrayHosts(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "dotted struct outputs",
			sql:  "SELECT ROUND(:p.qual, 5) INTO :p.qual, :q.qual FROM DUAL",
			want: "select round ( :1 . qual , 5 ) from dual",
		},
		{
			name: "array subscript outputs",
			sql:  "SELECT A, B INTO :arr[i], :arr[j] FROM T_SYN",
			want: "select a , b from t_syn",
		},
		{
			name: "insert target untouched",
			sql:  "INSERT INTO T_SYN (A) VALUES (:a)",
			want: "insert into t_syn ( a ) values ( :1 )",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeSQL(tc.sql)
			var parts []string
			for _, tok := range got {
				parts = append(parts, tok.Text)
			}
			if s := strings.Join(parts, " "); s != tc.want {
				t.Errorf("normalizeSQL(%q) = %q, want %q", tc.sql, s, tc.want)
			}
		})
	}
}

func TestCompareDottedIntoIsMatchNotColumnDeviation(t *testing.T) {
	source := "SELECT ROUND(:p.qual, 5) INTO :p.qual FROM DUAL"
	generated := "SELECT\n    ROUND(:p.qual, 5) AS TUXC_SYN_Q1_1\nFROM DUAL"
	if devs := Compare(source, generated); len(devs) != 0 {
		t.Fatalf("dotted/aliased INTO comparison yielded deviations: %+v", devs)
	}
}

func TestCompareArrayHostBindReportsBindsDeviation(t *testing.T) {
	source := "SELECT SUBSTR(:arr[i], 1, 2), SUBSTR(:arr[i], 3, 2) INTO :out.a[i], :out.b[i] FROM DUAL"
	generated := "SELECT\n    SUBSTR(:arr[i], 1, 2) AS TUXC_SYN_Q1_1,\n    SUBSTR(:arr[i], 3, 2) AS TUXC_SYN_Q1_2\nFROM DUAL"
	devs := Compare(source, generated)
	if len(devs) == 0 {
		t.Fatal("array host bind comparison returned no deviation")
	}
	for _, d := range devs {
		if d.Kind == DevColumns {
			t.Errorf("array host bind misreported as column deviation: %+v", devs)
		}
	}
	if devs[0].Kind != DevBinds || !strings.Contains(devs[0].Detail, "array host bind") {
		t.Fatalf("array host bind deviation = %+v, want binds/array detail", devs)
	}
}
