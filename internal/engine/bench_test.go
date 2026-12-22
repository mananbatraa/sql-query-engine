package engine

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
)

// benchDB builds a file-backed database with n orders across 1,000 customers.
func benchDB(b *testing.B, n int) (*DB, *Session) {
	b.Helper()
	db, err := Open(filepath.Join(b.TempDir(), "bench.db"), Options{PoolPages: 4096})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	s := db.NewSession()
	mustExec(b, s, `CREATE TABLE customers (id INTEGER PRIMARY KEY, name TEXT, country TEXT);
		CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_id INTEGER, total INTEGER, status TEXT);
		CREATE INDEX orders_customer ON orders (customer_id)`)
	r := rand.New(rand.NewPCG(1, 2))
	mustExec(b, s, "BEGIN")
	for i := 1; i <= 1000; i++ {
		mustExec(b, s, fmt.Sprintf("INSERT INTO customers VALUES (%d, 'customer-%d', '%s')", i, i, []string{"us", "de", "in", "jp"}[i%4]))
	}
	for i := 1; i <= n; i++ {
		mustExec(b, s, fmt.Sprintf("INSERT INTO orders VALUES (%d, %d, %d, '%s')", i, 1+r.IntN(1000), r.IntN(10000), []string{"paid", "open", "void"}[r.IntN(3)]))
	}
	mustExec(b, s, "COMMIT; ANALYZE")
	return db, s
}

func BenchmarkInsertAutocommit(b *testing.B) {
	db, err := Open(filepath.Join(b.TempDir(), "bench.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	s := db.NewSession()
	mustExec(b, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)")
	b.ResetTimer()
	for i := range b.N {
		mustExec(b, s, fmt.Sprintf("INSERT INTO t VALUES (%d, 'value')", i))
	}
}

func BenchmarkInsertBatched(b *testing.B) {
	db, err := Open(filepath.Join(b.TempDir(), "bench.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	s := db.NewSession()
	mustExec(b, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT, n INTEGER); CREATE INDEX t_n ON t (n)")
	b.ResetTimer()
	mustExec(b, s, "BEGIN")
	for i := range b.N {
		mustExec(b, s, fmt.Sprintf("INSERT INTO t VALUES (%d, 'value', %d)", i, i%997))
		if i%1000 == 999 {
			mustExec(b, s, "COMMIT; BEGIN")
		}
	}
	mustExec(b, s, "COMMIT")
}

func BenchmarkPointLookupPK(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for i := range b.N {
		query(b, s, fmt.Sprintf("SELECT total FROM orders WHERE id = %d", 1+i%50000))
	}
}

// The prepared benchmarks repeat a query with new parameter values, reusing
// its plan; the literal ones above parse and plan every time.

func BenchmarkPointLookupPKPrepared(b *testing.B) {
	_, s := benchDB(b, 50000)
	st := prepare(b, s, "SELECT total FROM orders WHERE id = ?")
	b.ResetTimer()
	for i := range b.N {
		run(b, st, 1+i%50000)
	}
}

func BenchmarkIndexJoinSelectivePrepared(b *testing.B) {
	_, s := benchDB(b, 50000)
	st := prepare(b, s, "SELECT o.id FROM customers c JOIN orders o ON o.customer_id = c.id WHERE c.id = ?")
	b.ResetTimer()
	for i := range b.N {
		run(b, st, 1+i%1000)
	}
}

func BenchmarkInsertBatchedPrepared(b *testing.B) {
	db, err := Open(filepath.Join(b.TempDir(), "bench.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	s := db.NewSession()
	mustExec(b, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT, n INTEGER); CREATE INDEX t_n ON t (n)")
	st := prepare(b, s, "INSERT INTO t VALUES (?, ?, ?)")
	b.ResetTimer()
	mustExec(b, s, "BEGIN")
	for i := range b.N {
		run(b, st, i, "value", i%997)
		if i%1000 == 999 {
			mustExec(b, s, "COMMIT; BEGIN")
		}
	}
	mustExec(b, s, "COMMIT")
}

func BenchmarkSecondaryIndexLookup(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for i := range b.N {
		query(b, s, fmt.Sprintf("SELECT COUNT(*) FROM orders WHERE customer_id = %d", 1+i%1000))
	}
}

func BenchmarkFullScanAggregate(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for range b.N {
		query(b, s, "SELECT status, COUNT(*), SUM(total) FROM orders GROUP BY status")
	}
}

func BenchmarkHashJoinAggregate(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for range b.N {
		query(b, s, "SELECT c.country, SUM(o.total) FROM customers c JOIN orders o ON o.customer_id = c.id GROUP BY c.country")
	}
}

func BenchmarkIndexJoinSelective(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for i := range b.N {
		query(b, s, fmt.Sprintf("SELECT o.id FROM customers c JOIN orders o ON o.customer_id = c.id WHERE c.id = %d", 1+i%1000))
	}
}

func BenchmarkSortLimit(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for range b.N {
		query(b, s, "SELECT id, total FROM orders ORDER BY total DESC LIMIT 10")
	}
}

// The three subquery benchmarks ask the same question (customers with a
// voided order over 9,000) through different plans.

func BenchmarkExistsSemiJoin(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for range b.N {
		query(b, s, "SELECT COUNT(*) FROM customers c WHERE EXISTS (SELECT 1 FROM orders o WHERE o.customer_id = c.id AND o.status = 'void' AND o.total > 9000)")
	}
}

func BenchmarkExistsCorrelatedSubPlan(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for range b.N {
		// OR FALSE keeps the planner from decorrelating: one index probe per
		// customer instead.
		query(b, s, "SELECT COUNT(*) FROM customers c WHERE EXISTS (SELECT 1 FROM orders o WHERE o.customer_id = c.id AND o.status = 'void' AND o.total > 9000) OR FALSE")
	}
}

func BenchmarkCorrelatedScalarSubquery(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for range b.N {
		query(b, s, "SELECT c.id, (SELECT MAX(total) FROM orders o WHERE o.customer_id = c.id) FROM customers c WHERE c.country = 'jp'")
	}
}

func BenchmarkUnion(b *testing.B) {
	_, s := benchDB(b, 50000)
	b.ResetTimer()
	for range b.N {
		query(b, s, "SELECT customer_id FROM orders WHERE status = 'void' UNION SELECT id FROM customers WHERE country = 'jp'")
	}
}
