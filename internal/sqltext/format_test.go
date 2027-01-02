package sqltext

import (
	"strings"
	"testing"
)

// tokenSignature strips whitespace layout to the lexical token stream:
// kind + exact text for every token. Format may only change whitespace, so
// the signature (including casing, literals, aliases and binds) must match.
func tokenSignature(sql string) string {
	var b strings.Builder
	for _, tok := range formatTokens(sql) {
		b.WriteByte(byte(tok.kind) + '0')
		b.WriteByte(':')
		b.WriteString(tok.text)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestFormatTokenStreamPreservedAndIdempotent(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "select-from-where-group-order",
			sql:  "SELECT DISTINCT T.A, NVL(T.B,' ') AS B, DECODE(T.C,'Y','Yes','N','No') FROM T1, T2 WHERE T1.ID = T2.ID AND T1.FLAG = 'Y' AND (T1.X = 1 OR T1.Y = 2) GROUP BY T.A, NVL(T.B,' ') ORDER BY T.A DESC, T1.ID",
		},
		{
			name: "between-case-and-comments",
			sql:  "/* head */ SELECT CASE WHEN A = 1 THEN 'one' ELSE 'other' END AS LABEL FROM T WHERE D BETWEEN :from_dt AND :to_dt AND ID = :id -- tail\nORDER BY LABEL",
		},
		{
			name: "insert-multi-row",
			sql:  "INSERT INTO T_SYN (A, B, C) VALUES (:a, 'x, y', NVL(:b,' ')), (:a2, 'z', :c)",
		},
		{
			name: "update-set-returning-into",
			sql:  "UPDATE T_SYN SET V = :v, W = NVL(:w, V) WHERE ID = :id RETURNING A, B INTO :out_a, :out_b",
		},
		{
			name: "merge-with-subquery",
			sql:  "MERGE INTO T_SYN D USING (SELECT ID, NAME FROM T_SRC WHERE ACTIVE = 'Y') S ON (D.ID = S.ID) WHEN MATCHED THEN UPDATE SET D.NAME = S.NAME WHEN NOT MATCHED THEN INSERT (ID, NAME) VALUES (S.ID, S.NAME)",
		},
		{
			name: "quoted-literal-with-comma-newline",
			sql:  "SELECT 'a, b\nc' AS \"Mixed Name\", \"T\".\"Quoted Col\", :bind_name FROM T WHERE X = :1 AND Y = :arg_2",
		},
		{
			name: "delete-from",
			sql:  "DELETE FROM T_SYN WHERE ID = :id AND STATUS = 'D'",
		},
		{
			name: "select-with-nested-subquery",
			sql:  "SELECT A FROM T WHERE ID IN (SELECT ID FROM U WHERE X = 1 AND Y = 2) AND Z = 3",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Format(tc.sql)
			if again := Format(got); again != got {
				t.Fatalf("Format not idempotent:\nfirst:\n%s\nsecond:\n%s", got, again)
			}
			if gotSig, wantSig := tokenSignature(got), tokenSignature(tc.sql); gotSig != wantSig {
				t.Fatalf("Format changed token stream:\nwant:\n%s\ngot:\n%s\nformatted:\n%s", wantSig, gotSig, got)
			}
			if gotKey, wantKey := SemanticKey(got), SemanticKey(tc.sql); gotKey != wantKey {
				t.Fatalf("Format changed semantic key:\nwant: %s\ngot:  %s", wantKey, gotKey)
			}
		})
	}
}

func TestFormatClauseListLayout(t *testing.T) {
	in := "SELECT A, B FROM T1, T2 WHERE X = 1 AND Y = 2 GROUP BY A, B ORDER BY A DESC, B"
	want := strings.Join([]string{
		"SELECT",
		"    A,",
		"    B",
		"FROM T1,",
		"    T2",
		"WHERE X = 1",
		"    AND Y = 2",
		"GROUP BY A,",
		"    B",
		"ORDER BY A DESC,",
		"    B",
	}, "\n")
	if got := Format(in); got != want {
		t.Fatalf("Format layout mismatch:\nwant:\n%s\ngot:\n%s", want, got)
	}
}

func TestFormatReturningIntoStaysInline(t *testing.T) {
	in := "UPDATE T_SYN SET V = :v, W = :w WHERE ID = :id RETURNING A, B INTO :out_a, :out_b"
	want := strings.Join([]string{
		"UPDATE T_SYN SET V = :v,",
		"    W = :w",
		"WHERE ID = :id",
		"RETURNING A,",
		"    B INTO :out_a, :out_b",
	}, "\n")
	// SET stays on the UPDATE statement head; the first assignment follows
	// it and subsequent assignments indent one level.
	if got := Format(in); got != want {
		t.Fatalf("Format RETURNING layout mismatch:\nwant:\n%s\ngot:\n%s", want, got)
	}
}

func TestFormatKeepsBetweenAndAndNestedSubqueryInline(t *testing.T) {
	in := "SELECT A FROM T WHERE X BETWEEN 1 AND 2 AND ID IN (SELECT ID FROM U WHERE Z = 1 AND Q = 2)"
	want := strings.Join([]string{
		"SELECT",
		"    A",
		"FROM T",
		"WHERE X BETWEEN 1 AND 2",
		"    AND ID IN (SELECT ID FROM U WHERE Z = 1 AND Q = 2)",
	}, "\n")
	if got := Format(in); got != want {
		t.Fatalf("Format layout mismatch:\nwant:\n%s\ngot:\n%s", want, got)
	}
}

func TestFormatEmpty(t *testing.T) {
	if got := Format("  \n\t "); got != "" {
		t.Fatalf("Format whitespace = %q, want empty", got)
	}
}
