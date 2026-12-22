# Progress

Handoff notes between build runs (Dec 19 2026 slot: three runs).

## Run 1 (Dec 19, 12:50 PM IST) — first build

Built the whole engine from an empty repo, standard library only (Go 1.26):

- `internal/types`: values, three-valued comparison, checked arithmetic,
  row encoding, order-preserving key encoding (ints and reals share one
  numeric encoding; prefix-free text).
- `internal/storage`: page file, LRU buffer pool with pins and no-steal,
  redo-only WAL of page images with CRC32C, recovery that ignores torn tails,
  checkpoints that write committed versions of pages held by open
  transactions, page transactions with statement savepoints, `MemFile` that
  simulates crashes.
- `internal/btree`: B+tree with stable root, linked leaves, in-place search
  for lookups and insert descent, no merge on delete, `Check` invariant walker.
- `internal/lock`: table S/X locks, upgrades, FIFO queue (no barging),
  deadlock detection on the wait-for graph, context timeouts.
- `internal/sql`: lexer and recursive-descent parser; AST renders canonical SQL.
- `internal/catalog`: schema and ANALYZE stats as JSON in the system tree.
- `internal/plan`: binder (global column ids), conjunct pushdown, aggregate
  extraction, ORDER BY by alias/position/hidden column, access paths (seq,
  rowid point/range, secondary index eq-prefix + range), DP join ordering,
  hash / index-NL / NL join selection, cost model, EXPLAIN rendering,
  expression compiler.
- `internal/exec`: Volcano iterators incl. EXPLAIN ANALYZE instrumentation.
- `internal/engine`: sessions, autocommit and explicit transactions,
  statement-level atomicity, DDL incl. transactional DDL, constraints,
  INSERT...SELECT, UPDATE/DELETE via planned target scans, live row counts.
- WHERE conjuncts on the preserved side of a LEFT JOIN are pushed below it
  (LEFT JOINs are planned lazily inside their region).
- Randomized crash-recovery test (12 seeds of random transactions, tiny
  pool, frequent checkpoints, torn data-file writes).
- Top-N heap for ORDER BY ... LIMIT; key-buffer reuse in hash join/aggregate.
- `cmd/sqe` REPL, `examples/shop.sql`, Dockerfile, CI (lint, race tests,
  fuzz, bench smoke, demo script, docker smoke), README with architecture,
  design decisions and benchmark table.

### Test status

- `go test -race ./...`: all pass. 57 top-level Go tests + 6 logic files
  (159 records) run with two pool sizes + 3 fuzz targets. `golangci-lint`
  v2.16.0: 0 issues.

## Run 2 (Dec 19, 5:50 PM IST) — subqueries and set operations

- Parser: scalar `(SELECT ...)`, `[NOT] EXISTS`, `x [NOT] IN (SELECT ...)`,
  derived tables `(SELECT ...) AS t` in FROM, `UNION [ALL]` / `INTERSECT` /
  `EXCEPT` with ORDER BY / LIMIT over the whole compound; `sql.TablesRead`
  walks every nested SELECT (used for locking).
- Planner: scopes chain to enclosing queries. Correlated references become
  `OuterRef` parameters of a `SubPlan`; `EXISTS` / `NOT EXISTS` / `IN`
  conjuncts in WHERE without aggregation are decorrelated into semi / anti
  joins (hash, index-NL or NL chosen by cost). `NOT IN` stays a NULL-aware
  hashed subplan.
- Index key ranges are now expressions evaluated when the scan opens, so
  `o.customer_id = $c.id` and `id = (SELECT MAX(id) ...)` use indexes.
- Executor: semi/anti modes in all three join operators, `SetOp` iterator,
  subplans built once and re-opened per run, correlated results memoized per
  parameter tuple (bounded), EXPLAIN [ANALYZE] lists SubPlans with loops.
- Engine: tables read only in subqueries are share-locked; UPDATE computes
  all new rows before writing (SET subqueries see statement-start state);
  DEFAULT rejects subqueries.
- GROUP BY now matches `t.c` and `c` as the same column.
- Tests: `subqueries.slt`, `setops.slt`, plan-shape test, 300-query
  differential test (decorrelated vs SubPlan path vs brute force in Go),
  lock test; parser round-trip cases and fuzz seeds. Benchmarks for semi
  join vs correlated subplan (17.4 ms vs 62.2 ms), correlated scalar, UNION.

### Test status

- `go test -race ./...`: all pass. 52 Go test functions + 8 logic files
  (235 records, each run with two pool sizes) + 3 fuzz targets (FuzzParse
  fuzzed 45 s locally). `golangci-lint` v2.16.0: 0 issues.

## Run 3 (Dec 19, 11:50 PM IST) — final polish

- `ALTER TABLE ADD [COLUMN] [IF NOT EXISTS]`: O(1) "fast default". Stored
  rows carry their column count; the catalog keeps the encoded value older,
  shorter rows read for each added column (`Column.Missing`) and
  `exec.DecodeTableRow` fills it in. `NOT NULL` needs a non-NULL default on a
  non-empty table; `UNIQUE` builds an implicit index over existing rows
  (shared `backfillIndex` with `CREATE INDEX`); `PRIMARY KEY` is rejected.
- `ALTER TABLE RENAME [COLUMN] a TO b` and `ALTER TABLE RENAME TO t2`
  (indexes, stats and the session's rowid counter follow the table).
  Catalog updates are copy-on-write; all of it is transactional DDL.
- New keywords ALTER/ADD/COLUMN/RENAME/TO are non-reserved (still usable as
  identifiers).
- Tests: `alter.slt` (incl. rollback of a failed ALTER inside a transaction),
  `edgecases.slt` (NULL ordering via indexes, `IN (..., NULL)`, 200-element
  IN lists, empty aggregates, LIMIT/OFFSET bounds, 4-deep correlated
  nesting), `TestAlterTableSurvivesReopen`, parser round-trip cases.
- README: schema-change design section, SQL table, limits; REPL help.

### Test status (final)

- `go test -race ./...`: all pass. 53 Go test functions + 10 logic files
  (301 records, each run with two pool sizes) + 3 fuzz targets (FuzzParse
  fuzzed 30 s after the parser change). `golangci-lint` v2.16.0: 0 issues.

## Improvement run (Dec 22): parameters, prepared statements, database/sql

- `?` / `$n` parameters: `sql.Param`, `sql.ParsePrepared` (counts them),
  `plan.Param` reading a `plan.ParamSet` at run time. `LIMIT` / `OFFSET` are now
  plan expressions evaluated at Open, so they take parameters and subqueries.
- `engine.Stmt`: one plan per prepared statement, dropped when
  `catalog.Version()` changes or a table more than doubles/halves
  (`Session.usable`). INSERT/UPDATE/DELETE were split into a planning step
  (`insertPlan`, `updatePlan`, `deletePlan`) and a run step. Plans must stay
  free of execution state: `exec.AttachSubqueries` wires SubPlans per run.
  Any new catalog mutator has to call `c.changed()`.
- `Session.QueryArgs`: LRU of 128 prepared statements per session.
- `sqedriver`: public `database/sql` driver. The old README showed importing
  `internal/engine`, which other modules cannot do.
- Database files are `flock`ed, so a file can only be opened once.
- Tests: `stmt_test.go` (incl. the prepared-vs-literal differential test and
  plan invalidation), driver tests under `-race`, parser cases.

## Slot finished

This was the last run of the Dec 19 slot. Ideas if the project is revisited:

1. Executor speed: fewer allocations per row in scans (reuse row buffers,
   decode only needed columns, shrink types.Value).
2. A free list so `DROP TABLE` pages get reused; `DROP COLUMN`.
3. Add subplan costs to the outer estimate; decorrelate scalar aggregates
   into grouped left joins.
4. A comparison benchmark against SQLite through `database/sql` (separate
   module to keep the engine dependency-free).
5. Index lookups for `IN` lists; streaming results instead of materializing.
