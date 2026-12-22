# sql-query-engine

A small relational database written from scratch in Go, with no dependencies
outside the standard library. It parses SQL, plans queries with a cost-based
optimizer, runs them with Volcano-style iterators, and stores data in
page-based B+trees behind a buffer pool, a write-ahead log with crash recovery,
and serializable transactions.

```
$ go run ./cmd/sqe shop.db
sqe> CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_id INTEGER, total INTEGER);
sqe> CREATE INDEX orders_customer ON orders (customer_id);
sqe> EXPLAIN SELECT o.id FROM customers c JOIN orders o ON o.customer_id = c.id WHERE c.id = 42;
Project o.id  (rows=10 cost=6.27)
└─ IndexJoin inner orders AS o using orders_customer (key = c.id)  (rows=10 cost=6.22)
   └─ IndexScan customers AS c using rowid (id = 42)  (rows=1 cost=0.52)
```

## What it does

| Area | Implemented |
| --- | --- |
| SQL | `CREATE/DROP TABLE`, `ALTER TABLE` (`ADD COLUMN`, `RENAME COLUMN`, `RENAME TO`), `CREATE [UNIQUE]/DROP INDEX`, `INSERT ... VALUES` and `INSERT ... SELECT`, `SELECT` with `WHERE`, inner/left/cross joins, `GROUP BY`, `HAVING`, `DISTINCT`, `ORDER BY` (by expression, alias or position), `LIMIT`/`OFFSET`, `UNION [ALL]`/`INTERSECT`/`EXCEPT`, subqueries (scalar, `[NOT] IN`, `[NOT] EXISTS`, correlated to any depth, in `SELECT`, `WHERE`, `HAVING`, `ORDER BY` and DML), derived tables in `FROM`, `UPDATE`, `DELETE`, `BEGIN`/`COMMIT`/`ROLLBACK`, `EXPLAIN [ANALYZE]`, `ANALYZE` |
| Types | `INTEGER`, `REAL`, `TEXT`, `BOOLEAN`, `NULL` with three-valued logic |
| Expressions | arithmetic with overflow checks, comparisons, `AND/OR/NOT`, `IS [NOT] NULL`, `[NOT] IN`, `[NOT] BETWEEN`, `[NOT] LIKE`, `CASE`, `CAST`, `\|\|`, scalar functions (`ABS`, `LOWER`, `UPPER`, `LENGTH`, `SUBSTR`, `TRIM`, `REPLACE`, `ROUND`, `COALESCE`, `IFNULL`, `NULLIF`, `TYPEOF`), aggregates `COUNT/SUM/AVG/MIN/MAX` with `DISTINCT` |
| Constraints | `PRIMARY KEY` (single or composite), `UNIQUE`, `NOT NULL`, `DEFAULT` |
| Planner | predicate pushdown (including into the preserved side of a `LEFT JOIN`), subquery decorrelation into semi/anti joins, rowid point/range lookups (bounds may be run-time parameters), secondary index scans (equality prefix + range), cost-based join ordering (dynamic programming up to 10 tables, greedy beyond), hash join / index nested-loop join / nested-loop join selection, statistics from `ANALYZE` |
| Executor | Volcano `Open/Next/Close` iterators: sequential scan, index scan, filter, project, three join operators (inner, left, semi, anti), hash aggregate, sort and top-N, distinct, limit, set operations, memoized subplans |
| Storage | 4 KiB slotless pages, B+trees with linked leaves, LRU buffer pool with pin counts |
| Durability | redo-only WAL of page images with CRC32C framing, fsync on commit, crash recovery that replays committed transactions and ignores torn tails, checkpoints |
| Transactions | strict two-phase locking on tables (serializable), deadlock detection on the wait-for graph, FIFO lock queues, statement-level atomicity inside transactions |
| Parameters | `?` and `$1` bind parameters anywhere an expression is allowed (including `LIMIT`), prepared statements that reuse their plan, per-connection statement cache |
| Go API | [`database/sql` driver](sqedriver/driver.go) with transactions, read-only transactions, context cancellation and typed errors |
| Tools | `sqe` REPL, sqllogictest-style test files, fuzz tests, Go benchmarks |

## Architecture

```mermaid
flowchart TD
    CLI["cmd/sqe<br/>REPL and script runner"] --> Engine
    Driver["sqedriver<br/>database/sql driver"] --> Engine
    subgraph Engine["internal/engine"]
        Session["Session<br/>autocommit or BEGIN...COMMIT"]
        Stmt["Stmt<br/>prepared statements,<br/>plan reuse"]
        DDL["DDL: tables, indexes, ANALYZE"]
        DML["DML: INSERT / UPDATE / DELETE<br/>constraints, index maintenance"]
    end
    Session --> Parser["internal/sql<br/>lexer + recursive-descent parser"]
    Session --> Planner
    Session --> Locks["internal/lock<br/>table S/X locks, strict 2PL,<br/>deadlock detection"]
    subgraph Planner["internal/plan"]
        Bind["binder<br/>names to column ids"] --> Rewrite["logical rewrite<br/>conjunct splitting, pushdown,<br/>aggregate extraction"]
        Rewrite --> Physical["physical planning<br/>access paths, join order (DP),<br/>join algorithms, cost model"]
    end
    Planner --> Exec["internal/exec<br/>Volcano iterators"]
    Planner --> Catalog["internal/catalog<br/>schema + statistics<br/>(system B+tree, page 1)"]
    Exec --> BTree["internal/btree<br/>B+tree over pages"]
    DML --> BTree
    Catalog --> BTree
    BTree --> Store
    subgraph Store["internal/storage"]
        Pool["buffer pool<br/>LRU, pins, no-steal"] --> DataFile[("data file")]
        Tx["page transactions<br/>before-images, savepoints"] --> Pool
        WAL["write-ahead log<br/>page images + commit records"] --> WalFile[("db-wal")]
        Tx --> WAL
    end
```

A statement goes through these steps:

1. **Parse** (`internal/sql`): a hand-written lexer and recursive-descent parser
   produce an AST. Every AST node renders back to canonical SQL; a fuzz test
   checks that rendering is a fixed point of parsing.
2. **Lock** (`internal/engine`): the session takes the catalog lock (shared for
   queries and DML, exclusive for DDL) and table locks (shared for reads,
   exclusive for writes) in name order.
3. **Bind and rewrite** (`internal/plan`): names resolve to globally unique
   column ids, so join reordering cannot confuse columns. `WHERE` and `ON`
   clauses split into conjuncts; each conjunct is attached to the lowest point
   in the plan where all its columns exist. Aggregates are pulled out of the
   select list, `HAVING` and `ORDER BY`, and group expressions are matched
   structurally. Subqueries are either joined into the outer query (semi and
   anti joins) or planned as separate subplans (see below).
4. **Physical planning**: for each base table the planner compares a
   sequential scan, a rowid lookup or range, and every usable secondary index.
   Joins are ordered by dynamic programming over subsets (left-deep, avoiding
   cross products when a join predicate exists), and each join step picks the
   cheapest of hash join, index nested-loop join and nested-loop join.
5. **Execute** (`internal/exec`): the physical plan is compiled into iterators;
   expressions are compiled into closures with column positions resolved once.
6. **Commit**: page after-images and a commit record are appended to the WAL
   and fsynced; locks are released.

## Storage design

**Pages and B+trees.** The data file is an array of 4 KiB pages. Page 0 holds
the format magic; page 1 is the root of the system catalog tree. Each table is
a B+tree keyed by an 8-byte rowid whose values are encoded rows; each secondary
index is a B+tree whose keys are the order-preserving encoding of the indexed
values followed by the rowid (so non-unique indexes need no duplicate
handling). A table with a single `INTEGER PRIMARY KEY` uses that column as the
rowid, so the table is clustered on it.

* Keys encode `NULL < BOOLEAN < numbers < TEXT`; integers and reals share one
  numeric encoding (a sortable float64 plus an int64 tie-breaker), so `3` and
  `3.0` are the same key and a `REAL` constant can probe an `INTEGER` index.
  Text escapes `0x00` so encodings are prefix-free, which lets an index range
  `col <= v` stop at `encode(v) || 0xFF`. A randomized test checks that
  `bytes.Compare` on encodings always agrees with value comparison.
* The root page id never changes: a root split moves both halves to new pages
  and rewrites the root as an internal node. Catalog entries never need
  updating after splits.
* Deletes remove entries without merging nodes; empty leaves stay linked and
  cursors skip them (PostgreSQL's nbtree makes the same trade-off).
* Point lookups and the descent of inserts search pages in place without
  decoding; only the leaf being modified is decoded.

**Buffer pool.** An LRU list of unpinned frames over a frame map. A page that
holds uncommitted changes is never evicted (no-steal). If every frame is
pinned or dirty-uncommitted, the pool grows temporarily and shrinks back once
frames become evictable, rather than failing the transaction.

**WAL and recovery.** The log is redo-only and physical. On commit, a
transaction appends a full image of every page it changed, then a commit
record, then fsyncs; each record carries a length and a CRC32C. Because
uncommitted pages never reach the data file, no undo log is needed. Recovery
scans the log, applies the pages of every transaction whose commit record is
intact, stops at the first torn or corrupt record, fsyncs the data file and
truncates the log. Checkpoints (automatic once the WAL passes 8 MiB, on
`Close`, or `.checkpoint` in the shell) write dirty pages and truncate the
log; a page that has uncommitted changes is written as its last committed
version, so checkpoints never wait for open transactions.

Full-page images make the log larger than a logical log would be, in exchange
for recovery that is simple to reason about: replay is idempotent, and torn
data-file writes are repaired by the next replay.

### Schema changes without rewriting rows

`ALTER TABLE ... ADD COLUMN c ... DEFAULT x` is O(1), like PostgreSQL's
"fast default": rows are stored with a column count, so rows written before
the column existed are simply shorter. The catalog keeps, per column, the
encoded value such rows read for it (`Column.Missing`), and the row decoder
fills it in. New rows get the full width. `NOT NULL` without a non-NULL
default is rejected on a non-empty table, and `UNIQUE` builds its index over
the existing rows in the same transaction (so a shared non-NULL default
fails). `RENAME COLUMN` only touches the catalog because indexes and stats
refer to columns by position; `RENAME TO` repoints the table's indexes and
stats. All of it is transactional DDL: a `ROLLBACK` or a failed statement
restores the old catalog from the restored pages.

## Transactions and isolation: strict 2PL

Transactions use **strict two-phase locking at table granularity**, which
gives serializable execution:

* every statement takes the catalog lock in shared mode (DDL takes it
  exclusively, so schema changes are isolated and transactional too);
* reads take shared table locks, writes take exclusive table locks, and
  `SELECT` followed by `UPDATE` upgrades shared to exclusive;
* all locks are held until `COMMIT` or `ROLLBACK`, so no transaction can see
  another's uncommitted data and there are no phantoms (the lock covers the
  whole table);
* waits are queued FIFO per table, except that a holder upgrading its own lock
  skips the queue. Without the queue, a stream of readers can starve a
  writer forever; a test with 8 workers doing read-then-update transfers
  went from 26 s to 0.5 s once barging was removed;
* deadlocks are detected when a wait would close a cycle in the wait-for
  graph; the transaction that closes the cycle is rolled back and gets
  `ErrDeadlock`, and the application retries. Lock waits also time out
  (10 s by default).

Inside an explicit transaction, a failing statement is undone on its own
through a page-level savepoint (pages are restored to their content at the
start of the statement) and the transaction stays usable, as in SQLite or
MySQL. An autocommit statement that fails rolls back its implicit
transaction.

**Why 2PL rather than MVCC?** MVCC lets readers proceed without blocking
writers, which is the better choice for mixed workloads, but it needs
versioned tuples, visibility rules, and garbage collection of old versions,
and it is not serializable without extra machinery (SSI). Table-level 2PL is
serializable by construction, fits the page-image WAL (one writer per table
means page ownership never conflicts), and its costs are easy to see: readers
and writers of the same table wait for each other. Row-level locks with
next-key locking, or MVCC, would be the next step.

## Query planning and the cost model

Costs are in units of one sequential page read. The buffer pool usually holds
the upper levels of every tree, so index probes are cheaper than cold random
reads.

| Operation | Cost |
| --- | --- |
| sequential scan | pages + rows × 0.01 + rows × predicates × 0.0025 |
| rowid lookup / range | 0.5 + fraction of pages read |
| secondary index scan | 0.5 + matches × (0.5 fetch + 0.01) |
| hash join | inputs + (left rows + 2 × right rows) × 0.01 + output × 0.01 |
| index nested-loop join | left + left rows × (probe + matches × fetch) |
| nested-loop join | inputs + left rows × right rows × 0.0025 |

Cardinalities come from `ANALYZE` (row count, page count, distinct values and
NULL counts per column) and live row counts the engine maintains between
`ANALYZE` runs. Without statistics, equality selects `1/ndv` (`ndv` = rows
for unique columns, rows/10 otherwise), ranges 30%, `LIKE` 10%; equi-joins
use `1/max(ndv_left, ndv_right)`.

Two examples from the planner tests (5,000 orders over 200 customers, 4
statuses):

* `WHERE customer_id = 7` uses `orders_customer` (about 25 matching rows), but
  `WHERE status = 'paid'` scans the table even though `status` is indexed:
  25% selectivity makes 1,250 random fetches dearer than reading every page.
* `orders o JOIN customers c ... WHERE c.id = 5` is reordered so the single
  customer drives an index nested-loop join into `orders`; without the filter,
  the same join becomes a hash join.
* In a four-way join of orders, customers, countries and a 3-row `notes`
  table, `notes` drives the plan and every other table is reached by index
  lookups, whatever order the `FROM` clause lists them in.
* `customers c LEFT JOIN orders o ... WHERE c.id = 9 AND o.id IS NULL`: the
  `c.id` filter is pushed below the join into a rowid lookup, while
  `o.id IS NULL` (on the null-padded side) has to stay above it.

Index ranges are allowed to be supersets: range bounds are inclusive and the
original predicates are re-checked, while equalities an index enforces exactly
are dropped from the filter.

## Subqueries

A subquery is planned one of two ways.

**Decorrelation.** An `EXISTS`, `NOT EXISTS` or `IN` subquery that is a
top-level `WHERE` conjunct, with no aggregation, `GROUP BY`, `LIMIT` or set
operation, is joined into the outer query. Its tables are bound in a scope
that sees the outer columns directly, its conditions that mention outer
columns become join conditions, and the join is a **semi join** (emit the
outer row once, at its first match) or an **anti join** (emit it only if
nothing matches). The ordinary join planner then picks hash, index
nested-loop or nested-loop for it:

```
sqe> EXPLAIN SELECT COUNT(*) FROM customers c
     WHERE NOT EXISTS (SELECT 1 FROM orders o WHERE o.customer_id = c.id AND o.status = 'void');
Project COUNT(*)  (rows=1 cost=323.67)
└─ HashAggregate aggs: COUNT(*)  (rows=1 cost=323.67)
   └─ HashJoin anti on c.id = o.customer_id  (rows=100 cost=321.67)
      ├─ SeqScan customers AS c  (rows=1000 cost=21.00)
      └─ SeqScan orders AS o filter: o.status = 'void'  (rows=3333 cost=223.00)
```

`NOT IN` is deliberately *not* an anti join: if the subquery returns a NULL,
`x NOT IN (...)` is NULL rather than true, so it stays a subplan.

**SubPlans.** Everything else (scalar subqueries, subqueries under `OR` or in
the select list, `NOT IN`, aggregating subqueries) is planned separately and
referenced from an expression as `(SubPlan n)`. Outer columns it uses become
parameters (`$c.id`). An uncorrelated subplan runs once per statement; `IN`
builds a hash set of its results. A correlated one is re-run when the
parameter values change, with results memoized per distinct parameter
tuple. Index key ranges may hold parameters, evaluated each time the scan
opens, so correlated lookups use indexes:

```
sqe> EXPLAIN ANALYZE SELECT c.id, (SELECT MAX(o.total) FROM orders o WHERE o.customer_id = c.id)
     FROM customers c WHERE c.country = 'jp';
Project c.id, (SubPlan 1)  (rows=250 cost=24.75) (actual rows=200 loops=1 time=5.12ms)
└─ SeqScan customers AS c filter: c.country = 'jp'  (rows=250 cost=23.50) (actual rows=200 loops=1 time=258.8µs)
SubPlan 1 (correlated on c.id)
└─ Project MAX(o.total)  (rows=1 cost=5.83) (actual rows=200 loops=200 time=4.64ms)
   └─ HashAggregate aggs: MAX(o.total)  (rows=1 cost=5.83) (actual rows=200 loops=200 time=4.55ms)
      └─ IndexScan orders AS o using orders_customer (customer_id = $c.id)  (rows=10 cost=5.62) (actual rows=2000 loops=200 time=4.21ms)
```

The same mechanism lets an uncorrelated scalar subquery drive an index:
`WHERE id = (SELECT MAX(id) FROM orders)` is a rowid lookup. Tables read only
inside subqueries are still share-locked for the transaction, and
`UPDATE ... SET x = (subquery)` computes every new row before writing any, so
the subquery sees the table as of the start of the statement.

Set operations (`UNION`, `UNION ALL`, `INTERSECT`, `EXCEPT`) evaluate left to
right; `ORDER BY` and `LIMIT` apply to the combined result and name output
columns by name or position. Duplicates are found by hashing the
order-preserving key encoding of whole rows, so NULLs match each other and
`1` matches `1.0`.

## Prepared statements and plan reuse

A statement with `?` or `$n` parameters is parsed once and its physical plan is
kept. Parameters are plan expressions that read the values bound to the
current run, so the same plan serves every execution, and they can bound index
ranges the way outer references of a subquery do.
`EXPLAIN` shows them by number, as in `IndexScan customers AS c using rowid (id = $1)`.

* **A generic plan loses nothing here.** PostgreSQL has to weigh generic plans
  against ones built for specific values, because its histograms make
  selectivity depend on the value. This cost model only uses distinct counts
  and fixed range fractions, so the plan for `customer_id = $1` is the plan
  for any customer. The exceptions are `LIMIT $1` (estimated at 10% of the
  input) and two bounds on the same side of a range (the first is used for the
  scan, the filter checks the other).
* **When a plan is thrown away.** Every catalog state has a version number,
  unique in the process; any DDL or `ANALYZE` by any session changes it, and so
  does rolling one back. A plan is also rebuilt when a table it reads has more
  than doubled or halved since. Otherwise a statement prepared at startup
  against an empty table would scan it sequentially forever.
* **What is not shared.** A plan holds no execution state: iterators, hash
  tables and memoized subquery results are built per run, so results cannot
  leak from one set of values into the next.

Connections keep their 128 most recently used parameterized statements
prepared, so plain `db.Query(sql, args...)` gets this too.

## Running it

Requires Go 1.26.

```sh
go run ./cmd/sqe                    # in-memory database
go run ./cmd/sqe shop.db            # file-backed (creates shop.db and shop.db-wal)
go run ./cmd/sqe -f examples/shop.sql
go run ./cmd/sqe -c "SELECT 1 + 1"
```

Shell commands: `.tables`, `.schema [table]`, `.stats` (buffer pool hit rate,
WAL size, commits), `.checkpoint`, `.timer on|off`, `.read FILE`, `.quit`.
Ctrl-C cancels the running statement.

| Setting | Flag | Environment |
| --- | --- | --- |
| database file | first argument | `SQE_DB` |
| buffer pool pages (4 KiB each) | `-pool` | `SQE_POOL_PAGES` |

Docker:

```sh
docker build -t sqe .
docker run --rm -it -v "$PWD/data:/data" sqe /data/shop.db
docker run --rm sqe -f /examples/shop.sql
```

From Go, through `database/sql`:

```sh
go get github.com/mananbatraa/sql-query-engine
```

```go
import (
	"database/sql"

	"github.com/mananbatraa/sql-query-engine/sqedriver"
)

db, err := sql.Open("sqe", "app.db?pool_pages=4096&lock_timeout=5s") // or ":memory:"

_, err = db.Exec("INSERT INTO users (name, age) VALUES (?, ?)", name, age)
rows, err := db.Query("SELECT name FROM users WHERE age > ? LIMIT ?", 40, 10)

tx, err := db.BeginTx(ctx, nil) // serializable
_, err = tx.Exec("UPDATE accounts SET balance = balance - $1 WHERE id = $2", 10, 1)
if errors.Is(err, sqedriver.ErrDeadlock) {
	tx.Rollback() // already undone by the engine: run the transaction again
}
```

After a deadlock the engine has already rolled the transaction back. The
driver then refuses further statements on that `*sql.Tx` (`ErrTxAborted`), which
would otherwise run and commit one by one. A connection returned to the pool
with a stray `BEGIN` is closed, which releases its locks. `[]byte` is stored as
`TEXT`; `time.Time` is rejected because there is no date type.

A database file can be open once: `flock` keeps a second process (or a second
`sql.Open`) from corrupting it, on Linux, macOS and the BSDs.

## Testing

```sh
go test -race ./...                                              # everything
go test ./internal/slt                                           # logic tests only
go test ./internal/sql -run '^$' -fuzz FuzzParse -fuzztime 60s   # fuzzing
go test ./internal/engine -run '^$' -bench . -benchmem           # benchmarks
```

* **Logic tests** (`testdata/slt/*.slt`): sqllogictest-style files covering
  DDL/DML, expressions and NULL semantics, joins, aggregates, indexes,
  transactions, subqueries, set operations, `ALTER TABLE` and edge cases
  (NULL ordering through indexes, long `IN` lists, deep nesting, empty
  inputs). Each file runs twice, with a 1,024-page pool and with an
  8-page pool that forces constant eviction.
* **Differential tests**: 400 random predicates (mixed types, NULLs, ranges)
  run against an indexed table and an identical unindexed one; results must
  match. 300 random `EXISTS` / `NOT EXISTS` / `IN` / `NOT IN` / correlated
  `COUNT(*)` subqueries over NULL-heavy data run as written (decorrelated),
  forced onto the subplan path (`... OR FALSE`), and against a brute-force
  three-valued evaluation in Go; all three must agree.
* **Prepared vs. literal**: 1,500 random runs of 19 query shapes, each prepared
  once and re-run with random values of mixed types and NULLs, must match the
  same SQL with the values written in, while rows change and indexes are
  dropped in between.
* **Driver tests**: value round-trips, pool use from many goroutines, deadlock
  victims, canceled contexts, abandoned `BEGIN`s and reopening files.
* **Crash tests**: an in-memory file type drops every write that was not
  fsynced. Tests commit work, leave a transaction open, "crash", recover, and
  check that exactly the committed work survived; another truncates the WAL
  at many offsets inside a large commit and checks it is all-or-nothing.
* **Concurrency tests**: concurrent transfer transactions with deadlock
  retries keep the total balance invariant; lock tests cover upgrades,
  deadlock cycles, timeouts and FIFO fairness.
* **Fuzz tests**: parser round-trips, B+tree operations against a map model,
  row decoding.

## Benchmarks

`go test ./internal/engine -run '^$' -bench . -benchtime 2s -benchmem` on a
4-vCPU Intel Xeon @ 2.10 GHz cloud VM, file-backed database, 50,000 orders
over 1,000 customers, 4,096-page buffer pool, after `ANALYZE`. Each operation
includes parsing, planning and execution.

| Benchmark | Plan | Time/op | Allocs/op |
| --- | --- | ---: | ---: |
| Insert, autocommit (fsync per row) | rowid append | 201 µs | 96 |
| Insert, 1,000 rows per transaction, 1 index | rowid append + index | 46 µs | 104 |
| `WHERE id = ?` | rowid lookup | 17 µs | 132 |
| `COUNT(*) WHERE customer_id = ?` (~50 rows) | secondary index scan | 166 µs | 958 |
| `GROUP BY status` over 50k rows | seq scan + hash aggregate | 20.7 ms | 154,804 |
| customers ⋈ orders, `GROUP BY country` | hash join + hash aggregate | 33.6 ms | 210,097 |
| customers ⋈ orders `WHERE c.id = ?` | rowid lookup + index NL join | 194 µs | 1,260 |
| `ORDER BY total DESC LIMIT 10` | seq scan + top-N heap | 18.1 ms | 204,774 |
| `EXISTS (... o.customer_id = c.id ...)` | hash semi join | 17.4 ms | 112,123 |
| same query, kept as a correlated subplan | 1,000 index probes | 62.2 ms | 420,547 |
| correlated `MAX(total)` per customer (250) | subplan + parameterized index scan | 30.7 ms | 213,082 |
| `UNION` of two filtered scans | hash set operation | 19.4 ms | 193,846 |

The index lookup for one customer (166 µs) is over 100 times faster than the
sequential scan the planner would otherwise need (a full pass over the table
is about 20 ms). Two optimizations from this first round of profiling:

* `ORDER BY ... LIMIT n` became a bounded heap (`TopN` in `EXPLAIN`) instead
  of a full sort: 67 ms to 18 ms.
* hash join and hash aggregate reuse one key buffer, and decoded rows reserve
  exactly one extra slot for the rowid: the join went from 42.5 ms to 33.6 ms
  and allocations per join dropped from 463k to 210k.

Decorrelating `EXISTS` into a semi join is 3.6 times faster than running the
subquery once per customer, even though each of those runs is an index probe:
one pass over `orders` beats 1,000 descents of the index plus fetches.

Rows are still decoded into freshly allocated slices (about 3 allocations per
row), which is where the remaining scan time goes.

Preparing a statement saves parsing and planning, so it helps most where those
dominate. Measured later on a 4-vCPU Xeon @ 2.30 GHz, medians of 5 runs
alternating between the two:

| Query | Literal values | Prepared | Allocs/op |
| --- | ---: | ---: | ---: |
| `WHERE id = ?` | 14.8 µs | 7.7 µs | 142 → 77 |
| customers ⋈ orders `WHERE c.id = ?` | 173 µs | 148 µs | 1,274 → 1,088 |
| Insert, 1,000 rows per transaction, 1 index | 51 µs | 48 µs | 112 → 78 |

Inserts gain little because most of their time goes to B+tree pages.

## Limits and trade-offs

* A row must fit in one B+tree cell (about 1 KB encoded); there are no
  overflow pages yet, and an index key is limited to 512 bytes.
* Pages freed by `DROP TABLE` are not reused (no free list), and deleted space
  inside a tree is only reused by later inserts into the same key range.
* Locks are per table, so writers to the same table serialize.
* `ALTER TABLE` has no `DROP COLUMN` or type changes, and an added column
  cannot be a `PRIMARY KEY`.
* Query results are materialized before the first row is returned.
* `IN (?, ?)` lists are filters; they do not drive index lookups.
* No views, outer joins other than `LEFT`, `LATERAL` or
  correlated derived tables yet. Subquery costs are
  not added to the outer plan's estimates.

## Layout

```
cmd/sqe/            REPL and script runner
sqedriver/          database/sql driver (the public Go API)
internal/types/     values, comparison, arithmetic, row and key encodings
internal/storage/   files, buffer pool, WAL, recovery, page transactions
internal/btree/     B+tree over pages
internal/lock/      lock manager (S/X, FIFO queues, deadlock detection)
internal/sql/       lexer, AST, parser
internal/catalog/   schema and statistics in the system tree
internal/plan/      binder, rewrites, cost model, physical plans, expression compiler
internal/exec/      Volcano iterators
internal/engine/    sessions, transactions, prepared statements, DDL, DML
internal/slt/       sqllogictest runner
testdata/slt/       logic test files
examples/           demo scripts
```
