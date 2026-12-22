package sqedriver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var bg = context.Background()

func open(t testing.TB, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqe", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func exec(t testing.TB, db interface {
	Exec(string, ...any) (sql.Result, error)
}, q string, args ...any) sql.Result {
	t.Helper()
	r, err := db.Exec(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return r
}

func TestTypesRoundTrip(t *testing.T) {
	db := open(t, ":memory:")
	exec(t, db, "CREATE TABLE t (id INTEGER PRIMARY KEY, i INTEGER, f REAL, s TEXT, b BOOLEAN)")
	res := exec(t, db, "INSERT INTO t (i, f, s, b) VALUES (?, ?, ?, ?)", int32(-7), 2.5, []byte("Robert'); DROP TABLE t;--"), true)
	if id, _ := res.LastInsertId(); id != 1 {
		t.Fatalf("LastInsertId = %d", id)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("RowsAffected = %d", n)
	}
	exec(t, db, "INSERT INTO t (i, f, s, b) VALUES (?, ?, ?, ?)", nil, sql.NullFloat64{}, (*string)(nil), []byte(nil))

	var (
		i int
		f float64
		s string
		b bool
	)
	if err := db.QueryRow("SELECT i, f, s, b FROM t WHERE id = $1", 1).Scan(&i, &f, &s, &b); err != nil {
		t.Fatal(err)
	}
	if i != -7 || f != 2.5 || s != "Robert'); DROP TABLE t;--" || !b {
		t.Fatalf("got %d %g %q %t", i, f, s, b)
	}
	var nulls int
	if err := db.QueryRow("SELECT COUNT(*) FROM t WHERE i IS NULL AND f IS NULL AND s IS NULL AND b IS NULL").Scan(&nulls); err != nil || nulls != 1 {
		t.Fatalf("%d all-NULL rows, %v", nulls, err)
	}
	if err := db.QueryRow("SELECT i FROM t WHERE id = ?", 99).Scan(&i); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing row: %v", err)
	}
	rows, err := db.Query("SELECT id, s AS name FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if cols, _ := rows.Columns(); strings.Join(cols, ",") != "id,name" {
		t.Fatalf("columns %v", cols)
	}

	for want, args := range map[string][]any{
		"named parameters":    {sql.Named("id", 1)},
		"has no SQL type":     {time.Now()},
		"takes 1 parameters":  {1, 2},
		"unsupported type":    {struct{}{}},
		"high bit set":        {uint64(1 << 63)},
		"takes 1 parameters,": {1, 2, 3},
	} {
		if _, err := db.Exec("DELETE FROM t WHERE id = ?", args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("args %v: got %v, want %q", args, err, want)
		}
	}
	var ce *ConstraintError
	if _, err := db.Exec("INSERT INTO t (id) VALUES (?)", 1); !errors.As(err, &ce) {
		t.Fatalf("duplicate key: %v", err)
	}
}

func TestTransactions(t *testing.T) {
	db := open(t, ":memory:?lock_timeout=2s")
	exec(t, db, "CREATE TABLE t (a INTEGER); INSERT INTO t VALUES (1)")
	count := func() (n int) {
		t.Helper()
		if err := db.QueryRow("SELECT COUNT(*) FROM t").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, commit := range []bool{false, true} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		exec(t, tx, "INSERT INTO t VALUES (?)", 2)
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if commit {
			want = 2
		}
		if n := count(); n != want {
			t.Fatalf("commit=%t: %d rows, want %d", commit, n, want)
		}
	}

	ro, err := db.BeginTx(bg, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.Exec("DELETE FROM t"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("write in a read-only transaction: %v", err)
	}
	_ = ro.Rollback()
	if _, err := db.BeginTx(bg, &sql.TxOptions{Isolation: sql.LevelLinearizable}); err == nil {
		t.Fatal("linearizable accepted")
	}

	// A canceled context rolls back and frees the locks.
	ctx, cancel := context.WithCancel(bg)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, tx, "DELETE FROM t")
	cancel()
	if n := count(); n != 2 {
		t.Fatalf("%d rows after cancel", n)
	}

	// So does a BEGIN left open on a pooled connection.
	exec(t, db, "BEGIN; DELETE FROM t")
	if n := count(); n != 2 {
		t.Fatalf("%d rows after abandoned BEGIN", n)
	}
}

// TestDeadlockVictim checks that after the engine rolls a transaction back,
// its later statements fail instead of running outside any transaction.
func TestDeadlockVictim(t *testing.T) {
	db := open(t, ":memory:")
	exec(t, db, "CREATE TABLE a (x INTEGER); CREATE TABLE b (x INTEGER); INSERT INTO a VALUES (0); INSERT INTO b VALUES (0)")
	t1, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t2, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	exec(t, t1, "UPDATE a SET x = 1")
	exec(t, t2, "UPDATE b SET x = 2")
	// Each now wants the other's table. Whichever waits second is the victim.
	type outcome struct {
		tx  *sql.Tx
		err error
	}
	done := make(chan outcome, 2)
	go func() { _, err := t1.Exec("UPDATE b SET x = 1"); done <- outcome{t1, err} }()
	go func() { _, err := t2.Exec("UPDATE a SET x = 2"); done <- outcome{t2, err} }()
	victim, winner := <-done, <-done
	if victim.err == nil {
		victim, winner = winner, victim
	}
	if !errors.Is(victim.err, ErrDeadlock) || winner.err != nil {
		t.Fatalf("victim: %v, winner: %v", victim.err, winner.err)
	}
	if _, err := victim.tx.Exec("INSERT INTO a VALUES (99)"); !errors.Is(err, ErrTxAborted) {
		t.Fatalf("statement after deadlock: %v", err)
	}
	if err := victim.tx.Commit(); !errors.Is(err, ErrTxAborted) {
		t.Fatalf("commit after deadlock: %v", err)
	}
	if err := winner.tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var rows, same int
	if err := db.QueryRow("SELECT COUNT(*) FROM a").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("%d rows in a, %v", rows, err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM a JOIN b ON a.x = b.x WHERE a.x > 0").Scan(&same); err != nil || same != 1 {
		t.Fatalf("tables disagree: %d, %v", same, err)
	}
}

// TestConcurrentPool drives one *sql.DB and one *sql.Stmt from many
// goroutines, as a web server would.
func TestConcurrentPool(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "pool.db"))
	exec(t, db, "CREATE TABLE hits (id INTEGER PRIMARY KEY, worker INTEGER, n INTEGER)")
	ins, err := db.Prepare("INSERT INTO hits (worker, n) VALUES (?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	defer ins.Close()
	const workers, each = 8, 40
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Go(func() {
			for i := range each {
				if _, err := ins.Exec(w, i); err != nil {
					errs <- err
					return
				}
				var n int
				if err := db.QueryRow("SELECT COUNT(*) FROM hits WHERE worker = ?", w).Scan(&n); err != nil {
					errs <- err
					return
				}
				if n != i+1 {
					errs <- fmt.Errorf("worker %d sees %d rows, want %d", w, n, i+1)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestOpenAndClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	db := open(t, path+"?pool_pages=64")
	exec(t, db, "CREATE TABLE t (a INTEGER); INSERT INTO t VALUES (42)")
	if err := open(t, path).Ping(); !errors.Is(err, ErrDatabaseOpen) {
		t.Fatalf("second open of a live file: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var a int
	if err := open(t, path).QueryRow("SELECT a FROM t").Scan(&a); err != nil || a != 42 {
		t.Fatalf("after reopen: %d, %v", a, err)
	}

	// Two in-memory databases are independent.
	m1, m2 := open(t, ":memory:"), open(t, "")
	exec(t, m1, "CREATE TABLE t (a INTEGER)")
	exec(t, m2, "CREATE TABLE t (a INTEGER)")

	for _, dsn := range []string{"x?pool_pages=0", "x?pool_pages=many", "x?lock_timeout=5", "x?lock_timeout=-1s", "x?mode=ro", "x?%zz"} {
		if _, err := sql.Open("sqe", dsn); err == nil {
			t.Errorf("%s: no error", dsn)
		}
	}

	// The connector-less entry point owns its database.
	c, err := Driver{}.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.(driver.ExecerContext).ExecContext(bg, "CREATE TABLE t (a INTEGER)", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}
