package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSubqueryPlans(t *testing.T) {
	db := mustOpen(t, Options{})
	s := db.NewSession()
	setupShop(t, s, 200, 5000)

	cases := []struct {
		q    string
		want []string
	}{
		// Decorrelated into joins the join planner can choose algorithms for.
		{"SELECT name FROM customers c WHERE EXISTS (SELECT 1 FROM orders o WHERE o.customer_id = c.id AND o.status = 'void')",
			[]string{"HashJoin semi on c.id = o.customer_id"}},
		{"SELECT name FROM customers c WHERE NOT EXISTS (SELECT 1 FROM orders o WHERE o.customer_id = c.id)",
			[]string{"anti"}},
		{"SELECT name FROM customers WHERE id IN (SELECT customer_id FROM orders WHERE total > 990)",
			[]string{"semi", "id = customer_id"}},
		// NOT IN stays a hashed SubPlan (NULL-aware), run once.
		{"SELECT name FROM customers WHERE id NOT IN (SELECT customer_id FROM orders)",
			[]string{"NOT IN (SubPlan 1)", "SubPlan 1 (runs once)"}},
		// A correlated scalar subquery probes the index with the outer value.
		{"SELECT name, (SELECT SUM(total) FROM orders o WHERE o.customer_id = c.id) FROM customers c",
			[]string{"SubPlan 1 (correlated on c.id)", "IndexScan orders AS o using orders_customer (customer_id = $c.id)"}},
		// An uncorrelated scalar subquery can drive a rowid lookup.
		{"SELECT * FROM orders WHERE id = (SELECT MAX(id) FROM orders)",
			[]string{"IndexScan orders using rowid (id = (SubPlan 1))"}},
	}
	for _, c := range cases {
		out := explain(t, s, c.q)
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s\nwant %q in:\n%s", c.q, w, out)
			}
		}
	}

	// Memoization: 5000 outer rows but only 200 distinct customer ids.
	out := strings.Join(query(t, s, "EXPLAIN ANALYZE SELECT o.id, (SELECT name FROM customers c WHERE c.id = o.customer_id) FROM orders o"), "\n")
	if !strings.Contains(out, "loops=200 ") {
		t.Errorf("want the subplan to run once per distinct customer:\n%s", out)
	}
}

// TestSubqueriesMatchRewrites checks random EXISTS / NOT EXISTS / IN /
// NOT IN / scalar subqueries three ways: as written (usually decorrelated
// into semi and anti joins), forced onto the SubPlan path by wrapping the
// predicate in "OR FALSE", and against a brute-force answer computed in Go.
func TestSubqueriesMatchRewrites(t *testing.T) {
	db := mustOpen(t, Options{PoolPages: 64})
	s := db.NewSession()
	mustExec(t, s, `CREATE TABLE p (id INTEGER PRIMARY KEY, k INTEGER, v INTEGER);
		CREATE TABLE q (id INTEGER PRIMARY KEY, k INTEGER, v INTEGER);
		CREATE INDEX q_k ON q (k)`)
	r := rand.New(rand.NewPCG(3, 9))
	type row struct{ id, k, v *int }
	ptr := func(n int) *int {
		if r.IntN(8) == 0 {
			return nil
		}
		return &n
	}
	sqlv := func(p *int) string {
		if p == nil {
			return "NULL"
		}
		return fmt.Sprint(*p)
	}
	var ps, qs []row
	mustExec(t, s, "BEGIN")
	for i := 1; i <= 120; i++ {
		id := i
		pr := row{&id, ptr(r.IntN(15)), ptr(r.IntN(30))}
		ps = append(ps, pr)
		mustExec(t, s, fmt.Sprintf("INSERT INTO p VALUES (%d, %s, %s)", i, sqlv(pr.k), sqlv(pr.v)))
	}
	for i := 1; i <= 200; i++ {
		id := i
		qr := row{&id, ptr(r.IntN(20)), ptr(r.IntN(30))}
		qs = append(qs, qr)
		mustExec(t, s, fmt.Sprintf("INSERT INTO q VALUES (%d, %s, %s)", i, sqlv(qr.k), sqlv(qr.v)))
	}
	mustExec(t, s, "COMMIT; ANALYZE")

	// Three-valued helpers for the brute force.
	const (
		f = iota
		tr
		null
	)
	eq := func(a, b *int) int {
		if a == nil || b == nil {
			return null
		}
		if *a == *b {
			return tr
		}
		return f
	}
	lt := func(a, b *int) int {
		if a == nil || b == nil {
			return null
		}
		if *a < *b {
			return tr
		}
		return f
	}

	for i := range 300 {
		threshold := r.IntN(30)
		thr := &threshold
		// Inner filter, correlated or not.
		var innerSQL string
		var inner func(pr, qr row) int
		switch r.IntN(4) {
		case 0:
			innerSQL, inner = "q.k = p.k", func(pr, qr row) int { return eq(qr.k, pr.k) }
		case 1:
			innerSQL = fmt.Sprintf("q.k = p.k AND q.v < %d", threshold)
			inner = func(pr, qr row) int {
				a, b := eq(qr.k, pr.k), lt(qr.v, thr)
				if a == f || b == f {
					return f
				}
				if a == null || b == null {
					return null
				}
				return tr
			}
		case 2:
			innerSQL = fmt.Sprintf("q.v < %d", threshold)
			inner = func(_, qr row) int { return lt(qr.v, thr) }
		default:
			innerSQL, inner = "q.v < p.v", func(pr, qr row) int { return lt(qr.v, pr.v) }
		}
		var predSQL string
		var pred func(pr row) int
		switch form := r.IntN(5); form {
		case 0, 1:
			predSQL = "EXISTS (SELECT 1 FROM q WHERE " + innerSQL + ")"
			if form == 1 {
				predSQL = "NOT " + predSQL
			}
			pred = func(pr row) int {
				found := false
				for _, qr := range qs {
					if inner(pr, qr) == tr {
						found = true
						break
					}
				}
				if found == (form == 0) {
					return tr
				}
				return f
			}
		case 2, 3:
			not := form == 3
			predSQL = "p.v IN (SELECT q.v FROM q WHERE " + innerSQL + ")"
			if not {
				predSQL = "p.v NOT IN (SELECT q.v FROM q WHERE " + innerSQL + ")"
			}
			pred = func(pr row) int {
				res, any := f, false
				for _, qr := range qs {
					if inner(pr, qr) != tr {
						continue
					}
					any = true
					switch eq(pr.v, qr.v) {
					case tr:
						res = tr
					case null:
						if res != tr {
							res = null
						}
					}
				}
				if !any {
					res = f
				}
				if not {
					switch res {
					case tr:
						return f
					case f:
						return tr
					}
				}
				return res
			}
		default:
			predSQL = "(SELECT COUNT(*) FROM q WHERE " + innerSQL + fmt.Sprintf(") > %d", threshold%5)
			pred = func(pr row) int {
				n := 0
				for _, qr := range qs {
					if inner(pr, qr) == tr {
						n++
					}
				}
				if n > threshold%5 {
					return tr
				}
				return f
			}
		}
		var want []string
		for _, pr := range ps {
			if pred(pr) == tr {
				want = append(want, fmt.Sprint(*pr.id))
			}
		}
		q1 := "SELECT id FROM p WHERE " + predSQL + " ORDER BY id"
		q2 := "SELECT id FROM p WHERE (" + predSQL + ") OR FALSE ORDER BY id"
		got1, got2 := query(t, s, q1), query(t, s, q2)
		if !slices.Equal(got1, want) {
			t.Fatalf("query %d wrong:\n%s\n%s\ngot:  %v\nwant: %v", i, q1, explain(t, s, q1), got1, want)
		}
		if !slices.Equal(got2, want) {
			t.Fatalf("query %d wrong on the SubPlan path:\n%s\n%s\ngot:  %v\nwant: %v", i, q2, explain(t, s, q2), got2, want)
		}
	}
}

func TestSubqueryLocksInnerTables(t *testing.T) {
	db := mustOpen(t, Options{LockTimeout: 100 * time.Millisecond})
	a, b := db.NewSession(), db.NewSession()
	mustExec(t, a, "CREATE TABLE x (id INTEGER PRIMARY KEY); CREATE TABLE y (id INTEGER PRIMARY KEY); INSERT INTO y VALUES (1)")
	// a reads y only inside a subquery; b cannot write y until a commits.
	mustExec(t, a, "BEGIN")
	query(t, a, "SELECT COUNT(*) FROM x WHERE NOT EXISTS (SELECT 1 FROM y)")
	if _, err := b.Exec(bg, "INSERT INTO y VALUES (2)"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("write to a table read by an open transaction's subquery: %v", err)
	}
	mustExec(t, a, "COMMIT")
	mustExec(t, b, "INSERT INTO y VALUES (2)")
}
