package slt

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mananbatraa/sql-query-engine/internal/engine"
)

// TestLogicFiles runs every testdata/slt/*.slt file in a fresh database, once
// with a roomy buffer pool and once with a tiny one that forces eviction.
func TestLogicFiles(t *testing.T) {
	files, err := filepath.Glob("../../testdata/slt/*.slt")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no .slt files found")
	}
	for _, pool := range []int{1024, 8} {
		for _, f := range files {
			t.Run(filepath.Base(f)+"/pool"+strconv.Itoa(pool), func(t *testing.T) {
				recs, err := ParseFile(f)
				if err != nil {
					t.Fatal(err)
				}
				db, err := engine.Open(":memory:", engine.Options{PoolPages: pool})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				s := db.NewSession()
				defer s.Close()
				for _, msg := range Run(context.Background(), s, f, recs) {
					t.Error(msg)
				}
			})
		}
	}
}
