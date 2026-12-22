package engine

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/mananbatraa/sql-query-engine/internal/types"
)

func prepare(t testing.TB, s *Session, q string) *Stmt {
	t.Helper()
	st, err := s.Prepare(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return st
}

func toValues(args []any) []types.Value {
	vals := make([]types.Value, len(args))
	for i, a := range args {
		switch a := a.(type) {
		case nil:
		case int:
			vals[i] = types.Int(int64(a))
		case float64:
			vals[i] = types.Float(a)
		case string:
			vals[i] = types.Text(a)
		case bool:
			vals[i] = types.Bool(a)
		case types.Value:
			vals[i] = a
		default:
			panic(fmt.Sprintf("no value for %T", a))
		}
	}
	return vals
}

func rowStrings(r *Result) []string {
	out := make([]string, len(r.Rows))
	for i, row := range r.Rows {
		vals := make([]string, len(row))
		for j, v := range row {
			vals[j] = v.String()
		}
		out[i] = strings.Join(vals, "|")
	}
	return out
}

func run(t testing.TB, st *Stmt, args ...any) []string {
	t.Helper()
	r, err := st.Exec(bg, toValues(args)...)
	if err != nil {
		t.Fatalf("%s %v: %v", st.st, args, err)
	}
	return rowStrings(r)
}

func expectRows(t testing.TB, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPreparedStatements(t *testing.T) {
	s := mustOpen(t, Options{}).NewSession()
	mustExec(t, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER, b TEXT DEFAULT 'dflt', UNIQUE_ID INTEGER UNIQUE)")
	ins := prepare(t, s, "INSERT INTO t (a, unique_id) VALUES (?, ?), (? + 1, NULL)")
	if ins.NumParams() != 3 {
		t.Fatalf("NumParams = %d", ins.NumParams())
	}
	for i := range 3 {
		r, err := ins.Exec(bg, toValues([]any{i, 100 + i, 10 * i})...)
		if err != nil {
			t.Fatal(err)
		}
		if r.RowsAffected != 2 || r.LastInsertID != int64(2*i+2) {
			t.Fatalf("insert %d: %+v", i, r)
		}
	}
	expectRows(t, query(t, s, "SELECT * FROM t WHERE id > 4"), "5|2|dflt|102", "6|21|dflt|NULL")

	// A failed run leaves the statement usable.
	var ce *ConstraintError
	if _, err := ins.Exec(bg, toValues([]any{1, 100, 1})...); !errors.As(err, &ce) {
		t.Fatalf("duplicate: %v", err)
	}
	run(t, ins, 50, 200, 50)

	upd := prepare(t, s, "UPDATE t SET b = $2, a = a + $3 WHERE id = $1")
	run(t, upd, 1, "it's; -- 'quoted'", 5)
	run(t, upd, 2, nil, 0)
	expectRows(t, query(t, s, "SELECT a, b FROM t WHERE id <= 2"), "5|it's; -- 'quoted'", "1|NULL")

	del := prepare(t, s, "DELETE FROM t WHERE a = ?")
	run(t, del, nil) // a = NULL matches nothing
	run(t, del, 21)
	expectRows(t, query(t, s, "SELECT COUNT(*) FROM t"), "7")

	if _, err := del.Exec(bg); err == nil || !strings.Contains(err.Error(), "takes 1 parameters, got 0") {
		t.Fatalf("missing argument: %v", err)
	}
	if _, err := s.Exec(bg, "SELECT * FROM t WHERE id = ?"); err == nil || !strings.Contains(err.Error(), "no value bound to parameter $1") {
		t.Fatalf("unbound parameter: %v", err)
	}
	if _, err := prepare(t, s, "CREATE TABLE u (a INTEGER DEFAULT ?)").Exec(bg, types.Int(1)); err == nil {
		t.Fatal("parameter accepted in DEFAULT")
	}
}

func TestPreparedLimit(t *testing.T) {
	s := mustOpen(t, Options{}).NewSession()
	mustExec(t, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER); INSERT INTO t VALUES (1, 50), (2, 40), (3, 30), (4, 20), (5, 10)")
	for _, q := range []string{
		"SELECT id FROM t ORDER BY a DESC LIMIT ? OFFSET ?", // top-N
		"SELECT id FROM t LIMIT ? OFFSET ?",                 // plain limit
	} {
		st := prepare(t, s, q)
		expectRows(t, run(t, st, 2, 0), "1", "2")
		expectRows(t, run(t, st, 2, 3), "4", "5")
		expectRows(t, run(t, st, 0, 0))
		expectRows(t, run(t, st, math.MaxInt64, 4), "5")
		for _, bad := range []any{-1, nil, "x", 1.5} {
			if _, err := st.Exec(bg, toValues([]any{bad, 0})...); err == nil || !strings.Contains(err.Error(), "LIMIT must be a non-negative integer") {
				t.Fatalf("LIMIT %v: %v", bad, err)
			}
		}
	}
	// A LIMIT subquery is evaluated on every run, not frozen into the plan.
	st := prepare(t, s, "SELECT id FROM t ORDER BY id LIMIT (SELECT COUNT(*) FROM t WHERE a > ?)")
	expectRows(t, run(t, st, 35), "1", "2")
	mustExec(t, s, "UPDATE t SET a = 0 WHERE id = 1")
	expectRows(t, run(t, st, 35), "1")
	plan := strings.Join(run(t, prepare(t, s, "EXPLAIN SELECT id FROM t ORDER BY a LIMIT ? OFFSET ?"), 1, 1), "\n")
	if !strings.Contains(plan, "TopN $1 + $2 by") || !strings.Contains(plan, "Limit $1 offset $2") {
		t.Fatalf("plan:\n%s", plan)
	}
}

// TestPlanReuse checks that a prepared statement keeps its plan until the
// catalog changes or a table it reads changes size.
func TestPlanReuse(t *testing.T) {
	db := mustOpen(t, Options{})
	s, other := db.NewSession(), db.NewSession()
	mustExec(t, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, k INTEGER, v TEXT)")
	st := prepare(t, s, "SELECT v FROM t WHERE k = ?")
	step := func(what string, wantBuilt, wantReused uint64, fn func()) {
		t.Helper()
		before := db.PlanStats()
		fn()
		after := db.PlanStats()
		if b, r := after.Built-before.Built, after.Reused-before.Reused; b != wantBuilt || r != wantReused {
			t.Fatalf("%s: built %d plans and reused %d, want %d and %d", what, b, r, wantBuilt, wantReused)
		}
	}
	uses := func(op string) {
		t.Helper()
		if d := st.cached.query.Root.Children()[0].Describe(); !strings.HasPrefix(d, op) {
			t.Fatalf("plan is %q, want %s", d, op)
		}
	}
	step("first runs", 1, 2, func() {
		for i := range 3 {
			expectRows(t, run(t, st, i))
		}
	})
	uses("SeqScan")
	mustExec(t, s, "CREATE INDEX t_k ON t (k)")
	step("after CREATE INDEX", 1, 1, func() { run(t, st, 1); run(t, st, 2) })
	uses("SeqScan") // the table is empty, so the index does not pay yet

	mustExec(t, other, "BEGIN")
	for i := range 2000 {
		mustExec(t, other, fmt.Sprintf("INSERT INTO t VALUES (%d, %d, 'v%d')", i, i, i))
	}
	mustExec(t, other, "COMMIT")
	step("after growth", 1, 1, func() {
		expectRows(t, run(t, st, 1234), "v1234")
		expectRows(t, run(t, st, 7), "v7")
	})
	uses("IndexScan")

	mustExec(t, other, "DROP INDEX t_k")
	step("after DROP INDEX", 1, 1, func() {
		expectRows(t, run(t, st, 1234), "v1234")
		run(t, st, 1)
	})
	uses("SeqScan")

	// Rolled back DDL: the plan built inside the transaction must not
	// outlive it.
	mustExec(t, s, "BEGIN; ALTER TABLE t ADD COLUMN extra TEXT DEFAULT 'x'")
	star := prepare(t, s, "SELECT * FROM t WHERE id = ?")
	expectRows(t, run(t, star, 5), "5|5|v5|x")
	mustExec(t, s, "ROLLBACK")
	expectRows(t, run(t, star, 5), "5|5|v5")

	mustExec(t, other, "DROP TABLE t; CREATE TABLE t (id INTEGER PRIMARY KEY, k INTEGER, v INTEGER); INSERT INTO t VALUES (1, 1, 11)")
	expectRows(t, run(t, st, 1), "11")
	mustExec(t, other, "DROP TABLE t")
	if _, err := st.Exec(bg, types.Int(1)); err == nil {
		t.Fatal("ran against a dropped table")
	}
}

func TestQueryArgsCache(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	mustExec(t, s, "CREATE TABLE t (a INTEGER); INSERT INTO t VALUES (1), (2)")
	for i := range stmtCacheSize + 10 {
		r, err := s.QueryArgs(bg, fmt.Sprintf("SELECT a + %d FROM t WHERE a = ?", i), types.Int(2))
		if err != nil {
			t.Fatal(err)
		}
		expectRows(t, rowStrings(r), fmt.Sprint(i+2))
	}
	if n := s.stmts.lru.Len(); n != stmtCacheSize || len(s.stmts.byText) != n {
		t.Fatalf("cache holds %d statements (%d indexed)", n, len(s.stmts.byText))
	}
	if _, ok := s.stmts.get("SELECT a + 0 FROM t WHERE a = ?"); ok {
		t.Fatal("oldest statement was not evicted")
	}
	before := db.PlanStats().Reused
	if _, err := s.QueryArgs(bg, "SELECT a + 20 FROM t WHERE a = ?", types.Int(1)); err != nil {
		t.Fatal(err)
	}
	if db.PlanStats().Reused != before+1 {
		t.Fatal("cached plan was not reused")
	}
	if _, err := s.QueryArgs(bg, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.stmts.get("SELECT 1"); ok {
		t.Fatal("statement without parameters was cached")
	}
}

// TestPreparedMatchesLiterals runs random queries both ways: one prepared
// statement per shape, run many times with different values, against the same
// SQL with the values written in as literals. It covers parameters in every
// access path, NULLs, mixed types, subqueries (whose memoized results must not
// leak from one run into the next) and data changing between runs.
func TestPreparedMatchesLiterals(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 11))
	s := mustOpen(t, Options{}).NewSession()
	mustExec(t, s, `CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER, b REAL, c TEXT);
		CREATE INDEX t_a ON t (a);
		CREATE INDEX t_cb ON t (c, b);
		CREATE TABLE u (id INTEGER PRIMARY KEY, t_a INTEGER, w INTEGER);
		CREATE INDEX u_ta ON u (t_a)`)
	value := func() types.Value {
		switch r.IntN(12) {
		case 0:
			return types.Null
		case 1:
			return types.Bool(r.IntN(2) == 0)
		case 2, 3:
			return types.Text(string(rune('a' + r.IntN(6))))
		case 4, 5:
			return types.Float(float64(r.IntN(80)) / 2)
		case 6:
			return types.Float(1e300)
		}
		return types.Int(int64(r.IntN(60) - 5))
	}
	num := func(v types.Value) types.Value {
		if v.K == types.KindText || v.K == types.KindBool {
			return types.Int(int64(r.IntN(40)))
		}
		return v
	}
	for i := range 400 {
		c := "NULL"
		if r.IntN(8) > 0 {
			c = fmt.Sprintf("'%c'", 'a'+r.IntN(6))
		}
		mustExec(t, s, fmt.Sprintf("INSERT INTO t VALUES (%d, %d, %g, %s)", i, r.IntN(50), float64(r.IntN(80))/2, c))
		mustExec(t, s, fmt.Sprintf("INSERT INTO u VALUES (%d, %d, %d)", i, r.IntN(70), r.IntN(10)))
	}
	mustExec(t, s, "ANALYZE")
	shapes := []string{
		"SELECT id FROM t WHERE id = $1",
		"SELECT id FROM t WHERE id >= $1 AND id < $2",
		"SELECT id FROM t WHERE id > $1 AND id > $2 AND id <= 30",
		"SELECT id FROM t WHERE a = $1 AND b > $2",
		"SELECT id FROM t WHERE a = $1 AND a = $2",
		"SELECT id FROM t WHERE $1 < a AND a <= $2",
		"SELECT id FROM t WHERE c = $1 AND b BETWEEN $2 AND $3",
		"SELECT id FROM t WHERE a IN ($1, $2, 7) OR c = $3",
		"SELECT id FROM t WHERE NOT (a = $1) AND c IS NOT NULL",
		"SELECT id, COALESCE($1, c), CASE a WHEN $2 THEN 'hit' END FROM t WHERE id < 20",
		"SELECT c, COUNT(*) FROM t WHERE b < $1 GROUP BY c HAVING COUNT(*) > 3",
		"SELECT t.id, u.id FROM t JOIN u ON u.t_a = t.a AND u.w = $2 WHERE t.id = $1",
		"SELECT t.id, u.id FROM t LEFT JOIN u ON u.t_a = t.a AND u.w = $2 WHERE t.a = $1",
		"SELECT id FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.t_a = t.a AND u.w = $1)",
		"SELECT id FROM t WHERE a NOT IN (SELECT t_a FROM u WHERE w = $1)",
		"SELECT id, (SELECT COUNT(*) FROM u WHERE u.t_a = t.a AND u.w <> $1) FROM t WHERE id < 40",
		"SELECT id FROM t WHERE id = (SELECT MAX(id) FROM u WHERE w = $1)",
		"SELECT id FROM t WHERE a = $1 UNION SELECT id FROM u WHERE t_a = $2",
		"SELECT d.id FROM (SELECT id FROM t WHERE a > $1) d WHERE d.id < $2",
	}
	stmts := make([]*Stmt, len(shapes))
	for i, q := range shapes {
		stmts[i] = prepare(t, s, q)
	}
	for i := range 1500 {
		n := r.IntN(len(shapes))
		q, args := shapes[n], make([]types.Value, stmts[n].NumParams())
		for j := range args {
			args[j] = value()
			if r.IntN(3) > 0 {
				args[j] = num(args[j])
			}
			q = strings.ReplaceAll(q, fmt.Sprintf("$%d", j+1), args[j].SQLLiteral())
		}
		res, err := stmts[n].Exec(bg, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got, want := rowStrings(res), query(t, s, q)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s\nprepared: %q\nliteral:  %q", q, got, want)
		}
		if i%10 == 0 {
			mustExec(t, s, fmt.Sprintf("UPDATE t SET a = %d WHERE id = %d; DELETE FROM u WHERE id = %d", r.IntN(50), r.IntN(400), r.IntN(400)))
		}
		if i == 700 {
			mustExec(t, s, "DROP INDEX t_a; DROP INDEX u_ta")
		}
	}
}

func TestReadOnlyTransaction(t *testing.T) {
	s := mustOpen(t, Options{}).NewSession()
	mustExec(t, s, "CREATE TABLE t (a INTEGER); INSERT INTO t VALUES (1)")
	if err := s.Begin(true); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"INSERT INTO t VALUES (2)", "UPDATE t SET a = 2", "DELETE FROM t", "CREATE TABLE u (a INTEGER)", "DROP TABLE t", "ANALYZE"} {
		if _, err := s.Query(bg, q); !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s: got %v, want ErrReadOnly", q, err)
		}
	}
	expectRows(t, query(t, s, "SELECT a FROM t"), "1")
	mustExec(t, s, "COMMIT; INSERT INTO t VALUES (2)")
}
