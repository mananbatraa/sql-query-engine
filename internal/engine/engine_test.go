package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mananbatraa/sql-query-engine/internal/lock"
	"github.com/mananbatraa/sql-query-engine/internal/storage"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

var bg = context.Background()

func mustOpen(t testing.TB, opts Options) *DB {
	t.Helper()
	db, err := Open(":memory:", opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustExec(t testing.TB, s *Session, script string) []*Result {
	t.Helper()
	res, err := s.Exec(bg, script)
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	return res
}

func query(t testing.TB, s *Session, q string) []string {
	t.Helper()
	r, err := s.Query(bg, q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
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

func explain(t testing.TB, s *Session, q string) string {
	t.Helper()
	return strings.Join(query(t, s, "EXPLAIN "+q), "\n")
}

func TestPersistenceAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := db.NewSession()
	mustExec(t, s, `CREATE TABLE kv (k TEXT PRIMARY KEY, v INTEGER);
		CREATE INDEX kv_v ON kv (v);
		INSERT INTO kv VALUES ('a', 1), ('b', 2), ('c', 3);
		ANALYZE`)
	s.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s = db.NewSession()
	if got := query(t, s, "SELECT k FROM kv WHERE v >= 2 ORDER BY k"); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("got %v", got)
	}
	if _, err := s.Exec(bg, "INSERT INTO kv VALUES ('a', 9)"); err == nil || !strings.Contains(err.Error(), "PRIMARY KEY") {
		t.Fatalf("pk after reopen: %v", err)
	}
}

// TestAlterTableSurvivesReopen checks that ALTER TABLE changes, including
// the missing value old rows read for an added column, are durable.
func TestAlterTableSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := db.NewSession()
	mustExec(t, s, `CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT);
		INSERT INTO t (a) VALUES ('x'), ('y');
		ALTER TABLE t ADD COLUMN n INTEGER NOT NULL DEFAULT 7;
		ALTER TABLE t ADD COLUMN m TEXT UNIQUE;
		INSERT INTO t (a, n, m) VALUES ('z', 1, 'q');
		ALTER TABLE t RENAME COLUMN a TO name;
		ALTER TABLE t RENAME TO u;
		ANALYZE u`)
	s.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s = db.NewSession()
	want := []string{"1|x|7|NULL", "2|y|7|NULL", "3|z|1|q"}
	if got := query(t, s, "SELECT id, name, n, m FROM u ORDER BY id"); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := s.Exec(bg, "INSERT INTO u (name, m) VALUES ('w', 'q')"); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("unique index on added column after reopen: %v", err)
	}
	mustExec(t, s, "INSERT INTO u (name) VALUES ('w')")
	if got := query(t, s, "SELECT id, n FROM u WHERE name = 'w'"); !slices.Equal(got, []string{"4|7"}) {
		t.Fatalf("default and rowid after rename: %v", got)
	}
	var found bool
	for _, ti := range db.Schema() {
		if ti.Name == "u" {
			found = true
			if !strings.Contains(ti.DDL, `"n" INTEGER NOT NULL DEFAULT 7`) && !strings.Contains(ti.DDL, "n INTEGER NOT NULL DEFAULT 7") {
				t.Errorf("schema DDL: %s", ti.DDL)
			}
			if ti.Rows != 3 {
				t.Errorf("stats moved with rename: rows = %d", ti.Rows)
			}
		}
	}
	if !found {
		t.Fatal("renamed table missing from schema")
	}
}

// TestCrashRecovery commits some transactions, leaves one open, "crashes"
// (dropping everything not fsynced) and checks that exactly the committed
// work is visible after recovery.
func TestCrashRecovery(t *testing.T) {
	data, wal := storage.NewMemFile(), storage.NewMemFile()
	db, err := OpenFiles(data, wal, Options{CheckpointBytes: -1, PoolPages: 16})
	if err != nil {
		t.Fatal(err)
	}
	s := db.NewSession()
	mustExec(t, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT); CREATE INDEX t_v ON t (v)")
	for i := range 500 {
		mustExec(t, s, fmt.Sprintf("INSERT INTO t VALUES (%d, 'v%04d')", i, i))
	}
	mustExec(t, s, "DELETE FROM t WHERE id % 10 = 0")
	// In-flight transaction at the time of the crash.
	open := db.NewSession()
	mustExec(t, open, "BEGIN; UPDATE t SET v = 'lost' WHERE id < 100; INSERT INTO t VALUES (1000, 'lost')")

	db.Store().Abandon()
	data.Crash(-1)
	wal.Crash(-1)
	data.Reopen()
	wal.Reopen()

	db2, err := OpenFiles(data, wal, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	rec := db2.Store().Recovery()
	if rec.CommittedTxns == 0 || rec.DiscardedTxns != 0 {
		t.Fatalf("recovery stats: %+v", rec)
	}
	s2 := db2.NewSession()
	if got := query(t, s2, "SELECT COUNT(*), MIN(id), MAX(id) FROM t"); got[0] != "450|1|499" {
		t.Fatalf("after recovery: %v", got)
	}
	if got := query(t, s2, "SELECT COUNT(*) FROM t WHERE v = 'lost'"); got[0] != "0" {
		t.Fatalf("uncommitted data survived: %v", got)
	}
	// The index agrees with the table.
	if got := query(t, s2, "SELECT id FROM t WHERE v = 'v0123'"); !slices.Equal(got, []string{"123"}) {
		t.Fatalf("index after recovery: %v", got)
	}
}

// TestTornCommitIsAtomic truncates the WAL at every few hundred bytes inside
// the last transaction: recovery must show all of it or none of it.
func TestTornCommitIsAtomic(t *testing.T) {
	data, wal := storage.NewMemFile(), storage.NewMemFile()
	db, err := OpenFiles(data, wal, Options{CheckpointBytes: -1})
	if err != nil {
		t.Fatal(err)
	}
	s := db.NewSession()
	mustExec(t, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, pad TEXT)")
	before, _ := wal.Size()
	mustExec(t, s, "BEGIN")
	for i := range 200 {
		mustExec(t, s, fmt.Sprintf("INSERT INTO t VALUES (%d, '%s')", i, strings.Repeat("x", 100)))
	}
	mustExec(t, s, "COMMIT")
	full := wal.Bytes()
	db.Store().Abandon()
	for cut := before; cut <= int64(len(full)); cut += 1531 {
		if int64(len(full))-cut < 1531 {
			cut = int64(len(full))
		}
		d, w := storage.NewMemFile(), storage.NewMemFile()
		_, _ = d.WriteAt(data.Bytes(), 0)
		_, _ = w.WriteAt(full[:cut], 0)
		db2, err := OpenFiles(d, w, Options{})
		if err != nil {
			t.Fatalf("cut %d: %v", cut, err)
		}
		got := query(t, db2.NewSession(), "SELECT COUNT(*) FROM t")[0]
		want := "0"
		if cut == int64(len(full)) {
			want = "200"
		}
		if got != want {
			t.Fatalf("cut %d of %d: %s rows, want %s", cut, len(full), got, want)
		}
		_ = db2.Close()
	}
}

func setupShop(t testing.TB, s *Session, customers, orders int) {
	t.Helper()
	mustExec(t, s, `CREATE TABLE customers (id INTEGER PRIMARY KEY, name TEXT, country TEXT);
		CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_id INTEGER, total INTEGER, status TEXT);
		CREATE INDEX orders_customer ON orders (customer_id);
		CREATE INDEX orders_status ON orders (status)`)
	r := rand.New(rand.NewPCG(7, 7))
	mustExec(t, s, "BEGIN")
	for i := 1; i <= customers; i++ {
		mustExec(t, s, fmt.Sprintf("INSERT INTO customers VALUES (%d, 'c%d', '%s')", i, i, []string{"us", "de", "in", "jp"}[i%4]))
	}
	statuses := []string{"paid", "open", "shipped", "void"}
	for i := 1; i <= orders; i++ {
		mustExec(t, s, fmt.Sprintf("INSERT INTO orders VALUES (%d, %d, %d, '%s')", i, 1+r.IntN(customers), r.IntN(1000), statuses[r.IntN(4)]))
	}
	mustExec(t, s, "COMMIT; ANALYZE")
}

func TestPlannerChoosesAccessPaths(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	setupShop(t, s, 200, 5000)

	cases := []struct{ q, want string }{
		{"SELECT * FROM orders WHERE id = 42", "IndexScan orders using rowid (id = 42)"},
		{"SELECT * FROM orders WHERE id BETWEEN 10 AND 20", "IndexScan orders using rowid (id >= 10 AND id <= 20)"},
		{"SELECT * FROM orders WHERE customer_id = 7", "IndexScan orders using orders_customer (customer_id = 7)"},
		// Low selectivity: 4 distinct statuses means ~25% of rows, a full scan is cheaper.
		{"SELECT * FROM orders WHERE status = 'paid'", "SeqScan orders"},
		{"SELECT * FROM orders WHERE total > 10", "SeqScan orders"},
	}
	for _, c := range cases {
		if got := explain(t, s, c.q); !strings.Contains(got, c.want) {
			t.Errorf("%s:\n%s\nwant %q", c.q, got, c.want)
		}
	}
}

func TestPlannerJoinChoices(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	setupShop(t, s, 200, 5000)

	// A selective filter on customers makes an index nested-loop join into
	// orders cheapest.
	got := explain(t, s, "SELECT o.id FROM customers c JOIN orders o ON o.customer_id = c.id WHERE c.id = 5")
	if !strings.Contains(got, "IndexJoin inner orders AS o using orders_customer") {
		t.Errorf("selective join:\n%s", got)
	}
	// Joining everything: a hash join beats 5000 probes.
	got = explain(t, s, "SELECT COUNT(*) FROM customers c JOIN orders o ON o.customer_id = c.id")
	if !strings.Contains(got, "HashJoin") {
		t.Errorf("full join:\n%s", got)
	}
	// The join order is chosen by cost, not by FROM order: the small,
	// filtered side drives the join.
	got = explain(t, s, "SELECT o.id FROM orders o JOIN customers c ON o.customer_id = c.id WHERE c.id = 5")
	if !strings.Contains(got, "IndexJoin inner orders AS o") {
		t.Errorf("reordered join:\n%s", got)
	}
	// Both plans return the same rows as a forced nested-loop formulation.
	a := query(t, s, "SELECT o.id FROM customers c JOIN orders o ON o.customer_id = c.id WHERE c.id = 5 ORDER BY o.id")
	b := query(t, s, "SELECT o.id FROM orders o, customers c WHERE o.customer_id + 0 = c.id + 0 AND c.id = 5 ORDER BY o.id")
	if !slices.Equal(a, b) || len(a) == 0 {
		t.Errorf("join results differ: %v vs %v", a, b)
	}
}

func TestExplainAnalyze(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	setupShop(t, s, 50, 500)
	out := strings.Join(query(t, s, "EXPLAIN ANALYZE SELECT c.country, COUNT(*) FROM customers c JOIN orders o ON o.customer_id = c.id GROUP BY c.country"), "\n")
	for _, want := range []string{"HashAggregate", "actual rows=4", "actual rows=500", "Execution: 4 rows"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// TestIndexesMatchFullScans runs random predicates against two copies of the
// same data, one indexed and one not, and requires identical answers.
func TestIndexesMatchFullScans(t *testing.T) {
	db := mustOpen(t, Options{PoolPages: 32})
	s := db.NewSession()
	mustExec(t, s, `CREATE TABLE a (id INTEGER PRIMARY KEY, x INTEGER, y TEXT, z REAL);
		CREATE TABLE b (id INTEGER, x INTEGER, y TEXT, z REAL);
		CREATE INDEX a_x ON a (x); CREATE INDEX a_yx ON a (y, x); CREATE INDEX a_z ON a (z)`)
	r := rand.New(rand.NewPCG(1, 1))
	lit := func(kind int) string {
		switch kind {
		case 0:
			if r.IntN(10) == 0 {
				return "NULL"
			}
			return fmt.Sprint(r.IntN(50) - 10)
		case 1:
			if r.IntN(10) == 0 {
				return "NULL"
			}
			return fmt.Sprintf("'%c'", 'a'+r.IntN(6))
		default:
			if r.IntN(10) == 0 {
				return "NULL"
			}
			return fmt.Sprintf("%.1f", r.Float64()*40-5)
		}
	}
	mustExec(t, s, "BEGIN")
	for i := 1; i <= 600; i++ {
		row := fmt.Sprintf("(%d, %s, %s, %s)", i, lit(0), lit(1), lit(2))
		mustExec(t, s, "INSERT INTO a VALUES "+row+"; INSERT INTO b VALUES "+row)
	}
	mustExec(t, s, "COMMIT; ANALYZE")
	cols := []string{"id", "x", "y", "z"}
	ops := []string{"=", "<", "<=", ">", ">="}
	pred := func() string {
		c := r.IntN(4)
		kind := []int{0, 0, 1, 2}[c]
		if r.IntN(5) == 0 {
			kind = r.IntN(3) // cross-type comparisons too
		}
		return fmt.Sprintf("%s %s %s", cols[c], ops[r.IntN(len(ops))], lit(kind))
	}
	for i := range 400 {
		where := pred()
		for range r.IntN(3) {
			where += " AND " + pred()
		}
		qa := "SELECT id, x, y, z FROM a WHERE " + where + " ORDER BY id"
		qb := "SELECT id, x, y, z FROM b WHERE " + where + " ORDER BY id"
		ga, gb := query(t, s, qa), query(t, s, qb)
		if !slices.Equal(ga, gb) {
			t.Fatalf("query %d differs:\n%s\n%s\nindexed: %v\nplain:   %v", i, qa, explain(t, s, qa), ga, gb)
		}
	}
}

func TestLockingBlocksWriters(t *testing.T) {
	db := mustOpen(t, Options{LockTimeout: 200 * time.Millisecond})
	a, b := db.NewSession(), db.NewSession()
	mustExec(t, a, "CREATE TABLE t (v INTEGER); INSERT INTO t VALUES (1)")
	mustExec(t, a, "BEGIN; UPDATE t SET v = 2")
	// b cannot read t while a holds an exclusive lock: no dirty reads.
	if _, err := b.Query(bg, "SELECT v FROM t"); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("read during write: %v", err)
	}
	done := make(chan []string)
	go func() {
		s := db.NewSession()
		defer s.Close()
		r, err := s.Query(bg, "SELECT v FROM t")
		if err != nil {
			done <- []string{err.Error()}
			return
		}
		done <- []string{r.Rows[0][0].String()}
	}()
	time.Sleep(50 * time.Millisecond)
	mustExec(t, a, "COMMIT")
	if got := <-done; got[0] != "2" {
		t.Fatalf("reader after commit saw %v", got)
	}
}

func TestDeadlockVictimRollsBack(t *testing.T) {
	db := mustOpen(t, Options{LockTimeout: 5 * time.Second})
	setup := db.NewSession()
	mustExec(t, setup, "CREATE TABLE x (v INTEGER); CREATE TABLE y (v INTEGER); INSERT INTO x VALUES (0); INSERT INTO y VALUES (0)")
	a, b := db.NewSession(), db.NewSession()
	mustExec(t, a, "BEGIN; UPDATE x SET v = 1")
	mustExec(t, b, "BEGIN; UPDATE y SET v = 1")
	var wg sync.WaitGroup
	wg.Add(1)
	var errA error
	go func() {
		defer wg.Done()
		_, errA = a.Exec(bg, "UPDATE y SET v = 2")
	}()
	time.Sleep(100 * time.Millisecond)
	_, errB := b.Exec(bg, "UPDATE x SET v = 2")
	if !errors.Is(errB, lock.ErrDeadlock) {
		t.Fatalf("expected deadlock, got %v", errB)
	}
	if b.InTransaction() {
		t.Fatal("victim transaction still open")
	}
	wg.Wait()
	if errA != nil {
		t.Fatalf("survivor: %v", errA)
	}
	mustExec(t, a, "COMMIT")
	if got := query(t, setup, "SELECT x.v, y.v FROM x, y"); got[0] != "1|2" {
		t.Fatalf("final state %v", got)
	}
}

// TestConcurrentTransfers runs many concurrent transfer transactions and
// checks the invariant (total balance) holds; deadlock victims retry.
func TestConcurrentTransfers(t *testing.T) {
	db := mustOpen(t, Options{PoolPages: 64})
	s := db.NewSession()
	mustExec(t, s, "CREATE TABLE acct (id INTEGER PRIMARY KEY, bal INTEGER); CREATE TABLE audit (n INTEGER)")
	for i := range 20 {
		mustExec(t, s, fmt.Sprintf("INSERT INTO acct VALUES (%d, 100)", i))
	}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			sess := db.NewSession()
			defer sess.Close()
			r := rand.New(rand.NewPCG(uint64(w), 3))
			for range 40 {
				from, to, amt := r.IntN(20), r.IntN(20), r.IntN(10)
				script := fmt.Sprintf(`BEGIN;
					SELECT bal FROM acct WHERE id = %d;
					UPDATE acct SET bal = bal - %d WHERE id = %d;
					UPDATE acct SET bal = bal + %d WHERE id = %d;
					INSERT INTO audit VALUES (%d);
					COMMIT`, from, amt, from, amt, to, amt)
				for {
					_, err := sess.Exec(bg, script)
					if err == nil {
						break
					}
					if !errors.Is(err, lock.ErrDeadlock) {
						t.Error(err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	if got := query(t, s, "SELECT SUM(bal) FROM acct"); got[0] != "2000" {
		t.Fatalf("money created or destroyed: %v", got)
	}
	if got := query(t, s, "SELECT COUNT(*) FROM audit"); got[0] != "320" {
		t.Fatalf("audit rows %v", got)
	}
}

func TestLargeTableWithSmallPool(t *testing.T) {
	db := mustOpen(t, Options{PoolPages: 16})
	s := db.NewSession()
	mustExec(t, s, "CREATE TABLE big (id INTEGER PRIMARY KEY, grp INTEGER, payload TEXT); CREATE INDEX big_grp ON big (grp)")
	mustExec(t, s, "BEGIN")
	for i := range 20000 {
		mustExec(t, s, fmt.Sprintf("INSERT INTO big (grp, payload) VALUES (%d, '%s')", i%100, strings.Repeat("p", 40)))
	}
	mustExec(t, s, "COMMIT")
	if got := query(t, s, "SELECT COUNT(*), COUNT(DISTINCT grp) FROM big"); got[0] != "20000|100" {
		t.Fatalf("got %v", got)
	}
	if got := query(t, s, "SELECT COUNT(*) FROM big WHERE grp = 42"); got[0] != "200" {
		t.Fatalf("got %v", got)
	}
	st := db.Store().Stats()
	if st.Evictions == 0 || st.PoolFrames > 16 {
		t.Fatalf("pool stats %+v", st)
	}
}

func TestRowTooLarge(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	mustExec(t, s, "CREATE TABLE t (s TEXT)")
	if _, err := s.Exec(bg, fmt.Sprintf("INSERT INTO t VALUES ('%s')", strings.Repeat("x", 5000))); err == nil || !strings.Contains(err.Error(), "row too large") {
		t.Fatalf("got %v", err)
	}
}

func TestInsertSelectAndDefaults(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	mustExec(t, s, `CREATE TABLE src (a INTEGER, b TEXT);
		CREATE TABLE dst (id INTEGER PRIMARY KEY, a INTEGER, b TEXT DEFAULT 'none', c REAL DEFAULT 1.5);
		INSERT INTO src VALUES (1, 'x'), (2, NULL), (3, 'z');
		INSERT INTO dst (a, b) SELECT a, b FROM src WHERE a > 1;
		INSERT INTO dst (a) VALUES (9)`)
	got := query(t, s, "SELECT id, a, b, c FROM dst ORDER BY id")
	want := []string{"1|2|NULL|1.5", "2|3|z|1.5", "3|9|none|1.5"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if _, err := s.Exec(bg, "CREATE TABLE bad (a INTEGER DEFAULT 'abc')"); err == nil {
		t.Fatal("bad default accepted")
	}
}

func TestQueryCancellation(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	mustExec(t, s, "CREATE TABLE t (v INTEGER)")
	mustExec(t, s, "BEGIN")
	for i := range 3000 {
		mustExec(t, s, fmt.Sprintf("INSERT INTO t VALUES (%d)", i))
	}
	mustExec(t, s, "COMMIT")
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := s.Exec(ctx, "SELECT COUNT(*) FROM t a, t b"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestValueFormattingInResults(t *testing.T) {
	db := mustOpen(t, Options{})
	r, err := db.Exec(bg, "SELECT 1.0, 2.50, 1e21, -0.0")
	if err != nil {
		t.Fatal(err)
	}
	row := r[0].Rows[0]
	want := []types.Value{types.Float(1), types.Float(2.5), types.Float(1e21), types.Float(0)}
	for i := range want {
		if types.Compare(row[i], want[i]) != 0 {
			t.Errorf("col %d = %v", i, row[i])
		}
	}
}

func TestLeftJoinPushdown(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	setupShop(t, s, 200, 5000)
	// A WHERE filter on the preserved side moves below the LEFT JOIN and
	// becomes a rowid lookup; a filter on the nullable side must stay above.
	got := explain(t, s, "SELECT c.name, o.id FROM customers c LEFT JOIN orders o ON o.customer_id = c.id WHERE c.id = 9 AND o.id IS NULL")
	lines := strings.Split(got, "\n")
	if !strings.Contains(got, "IndexScan customers AS c using rowid (id = 9)") {
		t.Errorf("left-side filter not pushed down:\n%s", got)
	}
	if !strings.HasPrefix(strings.TrimLeft(lines[1], "└─ "), "Filter o.id IS NULL") {
		t.Errorf("right-side filter must stay above the join:\n%s", got)
	}
	// Same answers as the unpushed formulation.
	a := query(t, s, "SELECT c.id, o.id FROM customers c LEFT JOIN orders o ON o.customer_id = c.id WHERE c.country = 'de' ORDER BY c.id, o.id")
	b := query(t, s, "SELECT c.id, o.id FROM customers c LEFT JOIN orders o ON o.customer_id = c.id WHERE c.country || '' = 'de' ORDER BY c.id, o.id")
	if !slices.Equal(a, b) || len(a) == 0 {
		t.Fatalf("pushdown changed results: %d vs %d rows", len(a), len(b))
	}
}

func TestFourWayJoinOrder(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	setupShop(t, s, 200, 5000)
	mustExec(t, s, `CREATE TABLE countries (code TEXT PRIMARY KEY, region TEXT);
		INSERT INTO countries VALUES ('us', 'amer'), ('de', 'emea'), ('in', 'apac'), ('jp', 'apac');
		CREATE TABLE notes (order_id INTEGER, note TEXT);
		CREATE INDEX notes_order ON notes (order_id);
		INSERT INTO notes VALUES (17, 'gift'), (18, 'rush'), (4000, 'fragile');
		ANALYZE`)
	q := `SELECT n.note, c.name, k.region FROM orders o
		JOIN customers c ON c.id = o.customer_id
		JOIN countries k ON k.code = c.country
		JOIN notes n ON n.order_id = o.id
		ORDER BY n.note`
	plan := explain(t, s, q)
	// The 3-row notes table should drive the join: it must be the deepest,
	// left-most input rather than the 5,000-row orders table.
	lines := strings.Split(plan, "\n")
	deepest := lines[len(lines)-1]
	for _, l := range lines {
		if strings.Contains(l, "Scan") {
			deepest = l
		}
	}
	if !strings.Contains(plan, "SeqScan notes AS n") || strings.Contains(plan, "SeqScan orders") {
		t.Errorf("expected notes to drive index lookups into orders:\n%s\n(deepest scan: %s)", plan, deepest)
	}
	got := query(t, s, q)
	if len(got) != 3 {
		t.Fatalf("got %v", got)
	}
}
