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

## Next steps (runs 2 and 3)

1. Executor speed: fewer allocations per row in scans (reuse row buffers,
   decode only needed columns, shrink types.Value). Top-N heap is done.
2. Overflow pages for large rows; a free list so `DROP TABLE` pages get reused.
3. Subqueries (`IN (SELECT ...)`, scalar subqueries, `EXISTS`), `ALTER TABLE
   ADD COLUMN` (row decoding already pads missing columns), `UNION ALL`.
4. A `database/sql` driver and a comparison benchmark against SQLite
   (modernc.org/sqlite, in a separate module to keep the engine dependency-free).
5. More sqllogictest files for edge cases (NULL ordering in indexes, large
   IN lists, deep expression nesting).
