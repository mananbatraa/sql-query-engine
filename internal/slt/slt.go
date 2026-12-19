// Package slt runs sqllogictest-style test files against the engine.
//
// File format (a subset of SQLite's sqllogictest, one row per line):
//
//	# comment
//	statement ok
//	CREATE TABLE t (a INTEGER, b TEXT)
//
//	statement error UNIQUE constraint failed
//	INSERT INTO t VALUES (1, 'x')
//
//	query IT rowsort
//	SELECT a, b FROM t
//	----
//	1 x
//	2 NULL
//
// The query header lists one type letter per column (I integer, R real,
// T text, B boolean; NULL is allowed for any). "rowsort" sorts the result
// lines before comparing; "nosort" (the default) compares in order. Values
// print with Value.String; an empty string prints as (empty). Records are
// separated by blank lines.
package slt

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/mananbatraa/sql-query-engine/internal/engine"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Record is one test case.
type Record struct {
	Line     int
	Kind     string // "statement" or "query"
	ExpectOK bool
	ErrorSub string
	Types    string
	Sort     string
	SQL      string
	Expected []string
}

// ParseFile reads a test file.
func ParseFile(path string) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var recs []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	line := 0
	next := func() (string, bool) {
		if !sc.Scan() {
			return "", false
		}
		line++
		return sc.Text(), true
	}
	for {
		l, ok := next()
		if !ok {
			break
		}
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		fields := strings.Fields(t)
		rec := Record{Line: line, Kind: fields[0]}
		switch fields[0] {
		case "statement":
			if len(fields) < 2 {
				return nil, fmt.Errorf("%s:%d: statement needs ok or error", path, line)
			}
			switch fields[1] {
			case "ok":
				rec.ExpectOK = true
			case "error":
				rec.ErrorSub = strings.TrimSpace(strings.TrimPrefix(t, "statement error"))
			default:
				return nil, fmt.Errorf("%s:%d: bad statement header", path, line)
			}
		case "query":
			if len(fields) < 2 {
				return nil, fmt.Errorf("%s:%d: query needs column types", path, line)
			}
			rec.Types = fields[1]
			rec.Sort = "nosort"
			if len(fields) > 2 {
				rec.Sort = fields[2]
			}
		default:
			return nil, fmt.Errorf("%s:%d: unknown record %q", path, line, fields[0])
		}
		var sqlLines []string
		inResult := false
		for {
			l, ok := next()
			if !ok || strings.TrimSpace(l) == "" {
				break
			}
			if rec.Kind == "query" && strings.TrimSpace(l) == "----" {
				inResult = true
				continue
			}
			if inResult {
				rec.Expected = append(rec.Expected, strings.TrimRight(l, " "))
			} else {
				sqlLines = append(sqlLines, l)
			}
		}
		rec.SQL = strings.Join(sqlLines, "\n")
		recs = append(recs, rec)
	}
	return recs, sc.Err()
}

// FormatValue renders a value the way test files spell it.
func FormatValue(v types.Value) string {
	if v.K == types.KindText && v.S == "" {
		return "(empty)"
	}
	return v.String()
}

// Run executes records against a session and returns a description of every
// failure.
func Run(ctx context.Context, s *engine.Session, path string, recs []Record) []string {
	var failures []string
	fail := func(r Record, format string, args ...any) {
		failures = append(failures, fmt.Sprintf("%s:%d: %s\n  sql: %s", path, r.Line, fmt.Sprintf(format, args...), r.SQL))
	}
	for _, r := range recs {
		res, err := s.Query(ctx, r.SQL)
		if r.Kind == "statement" {
			switch {
			case r.ExpectOK && err != nil:
				fail(r, "unexpected error: %v", err)
			case !r.ExpectOK && err == nil:
				fail(r, "expected an error containing %q, got success", r.ErrorSub)
			case !r.ExpectOK && !strings.Contains(err.Error(), r.ErrorSub):
				fail(r, "error %q does not contain %q", err, r.ErrorSub)
			}
			continue
		}
		if err != nil {
			fail(r, "query failed: %v", err)
			continue
		}
		if len(res.Columns) != len(r.Types) {
			fail(r, "query returned %d columns, header says %d", len(res.Columns), len(r.Types))
			continue
		}
		var got []string
		typeErr := ""
		for _, row := range res.Rows {
			vals := make([]string, len(row))
			for i, v := range row {
				vals[i] = FormatValue(v)
				if msg := checkType(r.Types[i], v); msg != "" && typeErr == "" {
					typeErr = fmt.Sprintf("column %d: %s", i+1, msg)
				}
			}
			got = append(got, strings.Join(vals, " "))
		}
		if typeErr != "" {
			fail(r, "%s", typeErr)
			continue
		}
		want := slices.Clone(r.Expected)
		if r.Sort == "rowsort" {
			slices.Sort(got)
			slices.Sort(want)
		}
		if !slices.Equal(got, want) {
			fail(r, "result mismatch\n  got:\n    %s\n  want:\n    %s",
				strings.Join(got, "\n    "), strings.Join(want, "\n    "))
		}
	}
	return failures
}

func checkType(letter byte, v types.Value) string {
	if v.IsNull() {
		return ""
	}
	want := map[byte]types.Kind{'I': types.KindInt, 'R': types.KindFloat, 'T': types.KindText, 'B': types.KindBool}[letter]
	if letter == '?' || v.K == want {
		return ""
	}
	return fmt.Sprintf("type %s, header says %c", v.K, letter)
}
