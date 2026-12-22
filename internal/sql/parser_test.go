package sql

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseRoundTrip(t *testing.T) {
	cases := []string{
		"CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, age INTEGER DEFAULT 0, score REAL)",
		"CREATE TABLE IF NOT EXISTS t (a INTEGER, b TEXT, PRIMARY KEY (a, b))",
		"CREATE UNIQUE INDEX idx_name ON users (name)",
		"CREATE INDEX IF NOT EXISTS i ON t (a, b)",
		"DROP TABLE IF EXISTS t",
		"ALTER TABLE t ADD COLUMN c TEXT NOT NULL DEFAULT 'x'",
		"ALTER TABLE t ADD COLUMN IF NOT EXISTS u INTEGER UNIQUE",
		"ALTER TABLE t RENAME COLUMN a TO b",
		"ALTER TABLE t RENAME TO u",
		"SELECT \"to\", \"column\" FROM t",
		"DROP INDEX i",
		"INSERT INTO t (a, b) VALUES (1, 'x'), (-2, 'it''s'), (NULL, TRUE)",
		"INSERT INTO t SELECT a, b FROM u WHERE (a > 1)",
		"UPDATE t SET a = (a + 1), b = 'y' WHERE (a IS NOT NULL)",
		"DELETE FROM t WHERE (a IN (1, 2, 3))",
		"SELECT * FROM t",
		"SELECT DISTINCT t.*, u.x AS y FROM t AS t JOIN u ON (t.id = u.tid) LEFT JOIN v AS w ON (w.id = u.id) WHERE ((t.a BETWEEN 1 AND 10) AND (u.name LIKE 'a%')) GROUP BY t.a HAVING (COUNT(*) > 1) ORDER BY t.a DESC, y LIMIT 10 OFFSET 5",
		"SELECT COUNT(DISTINCT a), SUM(b), CASE WHEN (a > 1) THEN 'big' ELSE 'small' END, CAST(a AS REAL) FROM t CROSS JOIN u",
		"SELECT CASE a WHEN 1 THEN 'one' END FROM t",
		"SELECT (1 + (2 * 3)), ('a' || 'b'), (NOT (a = b)), (-a), (a NOT IN (1)), (a NOT BETWEEN 1 AND 2), (a NOT LIKE 'x')",
		"EXPLAIN SELECT a FROM t WHERE (a = 1)",
		"EXPLAIN ANALYZE SELECT a FROM t",
		"ANALYZE t",
		"BEGIN",
		"COMMIT",
		"ROLLBACK",
		`SELECT "Weird Name", "select" FROM "Table"`,
		`SELECT "key" FROM kv WHERE ("key" = 'k')`,
		"SELECT a FROM t WHERE (EXISTS (SELECT 1 FROM u WHERE (u.a = t.a)) AND (NOT EXISTS (SELECT * FROM v)))",
		"SELECT (SELECT MAX(b) FROM u WHERE (u.a = t.a)) AS m, (a IN (SELECT b FROM u)), (a NOT IN (SELECT b FROM u UNION SELECT c FROM v)) FROM t",
		"SELECT d.x FROM (SELECT a AS x FROM t GROUP BY a) AS d JOIN u ON (u.a = d.x)",
		"SELECT a FROM t UNION SELECT a FROM u UNION ALL SELECT b FROM v INTERSECT SELECT c FROM w EXCEPT SELECT 1 ORDER BY a DESC LIMIT 3",
		"INSERT INTO t SELECT a FROM u EXCEPT SELECT a FROM v",
		"UPDATE t SET a = (SELECT COUNT(*) FROM u) WHERE (b IN (SELECT b FROM v))",
	}
	for _, sql := range cases {
		st, err := Parse(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		if got := st.String(); got != sql {
			t.Errorf("round trip:\n got  %s\n want %s", got, sql)
		}
	}
}

func TestPrecedence(t *testing.T) {
	cases := map[string]string{
		"1 + 2 * 3":                   "(1 + (2 * 3))",
		"a OR b AND c":                "(a OR (b AND c))",
		"NOT a = 1 AND b":             "((NOT (a = 1)) AND b)",
		"a = 1 OR b <> 2":             "((a = 1) OR (b <> 2))",
		"a || b = c":                  "((a || b) = c)",
		"-a * b":                      "((-a) * b)",
		"a - -5":                      "(a - -5)",
		"x BETWEEN 1 + 1 AND 5 AND y": "((x BETWEEN (1 + 1) AND 5) AND y)",
		"a != b":                      "(a <> b)",
		"-9223372036854775808":        "-9223372036854775808",
		"9223372036854775808":         "9.223372036854776e+18",
		"1e3":                         "1000.0",
		"a IS NULL = FALSE":           "((a IS NULL) = FALSE)",
	}
	for in, want := range cases {
		e, err := ParseExpr(in)
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if got := e.String(); got != want {
			t.Errorf("%q: got %s want %s", in, got, want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"SELECT":                    "unexpected end of input",
		"SELECT * FROM":             "expected identifier",
		"SELEC 1":                   "expected a statement",
		"SELECT 'abc":               "unterminated",
		"SELECT 1 2":                "expected ; or end of input",
		"CREATE TABLE t ()":         "expected identifier",
		"CREATE TABLE t (a BLOB)":   "unknown type",
		"SELECT CASE WHEN 1 THEN 2": "expected END",
		"SELECT CASE a END":         "CASE needs at least one WHEN",
		"INSERT INTO t VALUES (1":   `expected ")"`,
		"SELECT 1 FROM t WHERE a ~": "unexpected character",
		"SELECT 12abc":              "bad number",
		"SELECT ?, $1":              "cannot mix ? and $n",
		"SELECT $2, ?":              "cannot mix ? and $n",
		"SELECT $0":                 "parameter numbers go from 1",
		"SELECT $65536":             "parameter numbers go from 1",
		"SELECT $x":                 "unexpected character",
		"SELECT * FROM ?":           "expected identifier, got parameter ?",
	}
	for in, want := range cases {
		_, err := Parse(in)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want error containing %q", in, err, want)
		}
	}
}

func TestParsePrepared(t *testing.T) {
	cases := []struct {
		in, want string
		n        int
	}{
		{"SELECT 1", "SELECT 1", 0},
		{"SELECT a FROM t WHERE b = ? AND c > -? LIMIT ? OFFSET ?", "SELECT a FROM t WHERE ((b = $1) AND (c > (-$2))) LIMIT $3 OFFSET $4", 4},
		{"SELECT a FROM t WHERE b = $2 OR c = $2 OR d = $1", "SELECT a FROM t WHERE (((b = $2) OR (c = $2)) OR (d = $1))", 2},
		{"INSERT INTO t VALUES (?, '?', ?) -- ?", "INSERT INTO t VALUES ($1, '?', $2)", 2},
		{"DELETE FROM t WHERE a IN (SELECT b FROM u WHERE c = $3)", "DELETE FROM t WHERE (a IN (SELECT b FROM u WHERE (c = $3)))", 3},
	}
	for _, c := range cases {
		st, n, err := ParsePrepared(c.in)
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if st.String() != c.want || n != c.n {
			t.Errorf("%q: got %s with %d parameters, want %s with %d", c.in, st, n, c.want, c.n)
		}
	}
	// Numbering restarts with every statement of a script.
	stmts, err := ParseAll("SELECT ?; SELECT $1; SELECT ?")
	if err != nil || len(stmts) != 3 || stmts[2].String() != "SELECT $1" {
		t.Fatalf("script: %v %v", stmts, err)
	}
	if _, _, err := ParsePrepared("SELECT 1; SELECT 2"); err == nil {
		t.Error("two statements: no error")
	}
}

func TestParseScript(t *testing.T) {
	stmts, err := ParseAll("-- comment\nBEGIN; /* block */ INSERT INTO t VALUES (1);;COMMIT")
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 3 {
		t.Fatalf("got %d statements", len(stmts))
	}
	got, rest := SplitStatements("select ';' ; select 2; select")
	if !reflect.DeepEqual(got, []string{"select ';'", "select 2"}) || strings.TrimSpace(rest) != "select" {
		t.Fatalf("split: %q %q", got, rest)
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"SELECT a, b FROM t WHERE a > 1 ORDER BY b DESC LIMIT 3",
		"INSERT INTO t VALUES (1, 'x', NULL, -2.5e3)",
		"SELECT CASE WHEN a THEN b ELSE c END FROM t JOIN u ON t.a = u.b",
		"CREATE TABLE t (a INT PRIMARY KEY, b TEXT DEFAULT 'q')",
		"UPDATE t SET a = a * 2 WHERE b LIKE '%z' AND c NOT IN (1, 2)",
		"SELECT a FROM t WHERE b = $2 AND c IN ($1, $2) LIMIT $3; UPDATE t SET a = ? WHERE b = ?",
		"SELECT (SELECT 1), x FROM (SELECT a x FROM t) d WHERE EXISTS (SELECT 1) AND y NOT IN (SELECT 2 UNION SELECT 3)",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		stmts, err := ParseAll(input)
		if err != nil {
			return
		}
		// Whatever parses must render to SQL that parses to the same text.
		for _, st := range stmts {
			text := st.String()
			again, err := Parse(text)
			if err != nil {
				t.Fatalf("rendered SQL does not parse: %q -> %q: %v", input, text, err)
			}
			if again.String() != text {
				t.Fatalf("not a fixed point:\n%s\n%s", text, again.String())
			}
		}
	})
}
