// Command sqe is an interactive SQL shell for the engine.
//
//	sqe [flags] [database-file]
//
// With no file the database lives in memory. Statements end with ';'. Lines
// starting with '.' are shell commands (.help lists them).
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/mananbatraa/sql-query-engine/internal/engine"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
)

func main() {
	command := flag.String("c", "", "run these statements and exit")
	file := flag.String("f", "", "run statements from a file and exit")
	pool := flag.Int("pool", envInt("SQE_POOL_PAGES", 1024), "buffer pool size in 4 KiB pages (env SQE_POOL_PAGES)")
	timer := flag.Bool("timer", false, "print execution time after each statement")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: sqe [flags] [database-file]\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	path := ":memory:"
	if flag.NArg() > 0 {
		path = flag.Arg(0)
	} else if p := os.Getenv("SQE_DB"); p != "" {
		path = p
	}
	db, err := engine.Open(path, engine.Options{PoolPages: *pool})
	if err != nil {
		fmt.Fprintln(os.Stderr, "sqe:", err)
		os.Exit(1)
	}
	sh := &shell{db: db, sess: db.NewSession(), out: os.Stdout, timer: *timer}
	code := 0
	switch {
	case *command != "":
		if !sh.runScript(*command) {
			code = 1
		}
	case *file != "":
		b, err := os.ReadFile(*file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "sqe:", err)
			code = 1
		} else if !sh.runScript(string(b)) {
			code = 1
		}
	default:
		if rec := db.Store().Recovery(); rec.CommittedTxns > 0 || rec.TornTailBytes > 0 {
			fmt.Printf("recovered %d committed transactions (%d pages) from the WAL; discarded %d bytes of torn tail\n",
				rec.CommittedTxns, rec.PagesReplayed, rec.TornTailBytes)
		}
		sh.repl(os.Stdin, isTerminal(os.Stdin))
	}
	sh.sess.Close()
	if err := db.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "sqe: close:", err)
		code = 1
	}
	os.Exit(code)
}

func envInt(name string, def int) int {
	var v int
	if s := os.Getenv(name); s != "" {
		if _, err := fmt.Sscan(s, &v); err == nil && v > 0 {
			return v
		}
	}
	return def
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

type shell struct {
	db    *engine.DB
	sess  *engine.Session
	out   io.Writer
	timer bool
}

func (sh *shell) repl(in io.Reader, interactive bool) {
	if interactive {
		fmt.Fprintln(sh.out, `sqe: a small SQL database. Enter ".help" for usage hints.`)
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var buf strings.Builder
	prompt := func() {
		if !interactive {
			return
		}
		switch {
		case buf.Len() > 0:
			fmt.Fprint(sh.out, "   ...> ")
		case sh.sess.InTransaction():
			fmt.Fprint(sh.out, "sqe*> ")
		default:
			fmt.Fprint(sh.out, "sqe> ")
		}
	}
	prompt()
	for sc.Scan() {
		line := sc.Text()
		if buf.Len() == 0 && strings.HasPrefix(strings.TrimSpace(line), ".") {
			if !sh.meta(strings.TrimSpace(line)) {
				return
			}
			prompt()
			continue
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
		stmts, rest := sql.SplitStatements(buf.String())
		for _, st := range stmts {
			sh.runScript(st)
		}
		buf.Reset()
		if strings.TrimSpace(rest) != "" {
			buf.WriteString(rest)
		}
		prompt()
	}
	if strings.TrimSpace(buf.String()) != "" {
		sh.runScript(buf.String())
	}
	if interactive {
		fmt.Fprintln(sh.out)
	}
}

// runScript executes statements one by one, printing results; it reports
// whether all succeeded.
func (sh *shell) runScript(script string) bool {
	stmts, err := sql.ParseAll(script)
	if err != nil {
		fmt.Fprintln(sh.out, "Error:", err)
		return false
	}
	ok := true
	for _, st := range stmts {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		start := time.Now()
		res, err := sh.sess.ExecStatement(ctx, st)
		elapsed := time.Since(start)
		stop()
		if err != nil {
			if errors.Is(err, context.Canceled) {
				err = errors.New("interrupted")
			}
			fmt.Fprintln(sh.out, "Error:", err)
			ok = false
			continue
		}
		sh.print(res)
		if sh.timer {
			fmt.Fprintf(sh.out, "Time: %s\n", elapsed.Round(time.Microsecond))
		}
	}
	return ok
}

func (sh *shell) print(res *engine.Result) {
	if res.Columns == nil {
		fmt.Fprintln(sh.out, res.Tag)
		return
	}
	if len(res.Columns) == 1 && res.Columns[0] == "plan" {
		for _, r := range res.Rows {
			fmt.Fprintln(sh.out, r[0].String())
		}
		return
	}
	fmt.Fprint(sh.out, FormatTable(res))
	n := len(res.Rows)
	if n == 1 {
		fmt.Fprintln(sh.out, "(1 row)")
	} else {
		fmt.Fprintf(sh.out, "(%d rows)\n", n)
	}
}

// FormatTable renders rows as an aligned text table.
func FormatTable(res *engine.Result) string {
	widths := make([]int, len(res.Columns))
	cells := make([][]string, len(res.Rows))
	for i, c := range res.Columns {
		widths[i] = len([]rune(c))
	}
	numeric := make([]bool, len(res.Columns))
	for i := range numeric {
		numeric[i] = true
	}
	for r, row := range res.Rows {
		cells[r] = make([]string, len(row))
		for i, v := range row {
			s := v.String()
			cells[r][i] = s
			widths[i] = max(widths[i], len([]rune(s)))
			if !v.IsNull() && !v.IsNumeric() {
				numeric[i] = false
			}
		}
	}
	var b strings.Builder
	pad := func(s string, w int, right bool) string {
		gap := strings.Repeat(" ", w-len([]rune(s)))
		if right {
			return gap + s
		}
		return s + gap
	}
	for i, c := range res.Columns {
		if i > 0 {
			b.WriteString(" | ")
		}
		b.WriteString(pad(c, widths[i], false))
	}
	b.WriteString("\n")
	for i := range res.Columns {
		if i > 0 {
			b.WriteString("-+-")
		}
		b.WriteString(strings.Repeat("-", widths[i]))
	}
	b.WriteString("\n")
	for _, row := range cells {
		for i, s := range row {
			if i > 0 {
				b.WriteString(" | ")
			}
			b.WriteString(pad(s, widths[i], numeric[i]))
		}
		b.WriteString("\n")
	}
	return b.String()
}

const help = `Statements end with ';'. Supported SQL: CREATE/DROP TABLE, ALTER TABLE (ADD COLUMN, RENAME COLUMN, RENAME TO),
CREATE [UNIQUE]/DROP INDEX, INSERT (VALUES or SELECT), SELECT (joins, GROUP BY, HAVING, ORDER BY, LIMIT), UPDATE, DELETE,
BEGIN/COMMIT/ROLLBACK, EXPLAIN [ANALYZE], ANALYZE.

Shell commands:
  .help             show this help
  .tables           list tables
  .schema [TABLE]   show table definitions and indexes
  .stats            buffer pool, WAL and transaction counters
  .checkpoint       flush dirty pages and truncate the WAL
  .timer on|off     print execution time per statement
  .read FILE        run statements from FILE
  .quit             exit`

// meta runs a dot command; it returns false to exit.
func (sh *shell) meta(line string) bool {
	fields := strings.Fields(line)
	switch fields[0] {
	case ".quit", ".exit", ".q":
		return false
	case ".help":
		fmt.Fprintln(sh.out, help)
	case ".tables":
		for _, t := range sh.db.Schema() {
			fmt.Fprintln(sh.out, t.Name)
		}
	case ".schema":
		for _, t := range sh.db.Schema() {
			if len(fields) > 1 && fields[1] != t.Name {
				continue
			}
			fmt.Fprintln(sh.out, t.DDL+";")
			for _, ix := range t.Indexes {
				fmt.Fprintln(sh.out, ix+";")
			}
		}
	case ".stats":
		st := sh.db.Store().Stats()
		hitRate := 0.0
		if st.Hits+st.Misses > 0 {
			hitRate = 100 * float64(st.Hits) / float64(st.Hits+st.Misses)
		}
		fmt.Fprintf(sh.out, "pages: %d (%.1f MiB)\nbuffer pool: %d/%d frames, %d hits, %d misses (%.1f%% hit rate), %d evictions\n",
			st.DataPages, float64(st.DataPages)*4/1024, st.PoolFrames, st.PoolCapacity, st.Hits, st.Misses, hitRate, st.Evictions)
		fmt.Fprintf(sh.out, "wal: %d bytes; %d commits, %d rollbacks, %d checkpoints, %d page writes\n",
			st.WALBytes, st.Commits, st.Rollbacks, st.Checkpoints, st.PageWrites)
	case ".checkpoint":
		if err := sh.db.Store().Checkpoint(); err != nil {
			fmt.Fprintln(sh.out, "Error:", err)
		}
	case ".timer":
		sh.timer = len(fields) > 1 && fields[1] == "on"
	case ".read":
		if len(fields) < 2 {
			fmt.Fprintln(sh.out, "usage: .read FILE")
			break
		}
		b, err := os.ReadFile(fields[1])
		if err != nil {
			fmt.Fprintln(sh.out, "Error:", err)
			break
		}
		sh.runScript(string(b))
	default:
		fmt.Fprintf(sh.out, "unknown command %s (try .help)\n", fields[0])
	}
	return true
}
