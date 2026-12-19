package engine

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/mananbatraa/sql-query-engine/internal/storage"
)

// TestRandomWorkloadRecovery runs random transactions (commits, rollbacks,
// failing statements) with a tiny buffer pool and frequent checkpoints,
// crashes at a random point keeping a random amount of unsynced data-file
// writes, and checks that recovery yields exactly the committed state.
func TestRandomWorkloadRecovery(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runRecoveryWorkload(t, seed) })
	}
}

func runRecoveryWorkload(t *testing.T, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 42))
	data, wal := storage.NewMemFile(), storage.NewMemFile()
	db, err := OpenFiles(data, wal, Options{PoolPages: 8, CheckpointBytes: int64(64 << 10)})
	if err != nil {
		t.Fatal(err)
	}
	s := db.NewSession()
	mustExec(t, s, "CREATE TABLE kv (k INTEGER PRIMARY KEY, v TEXT, n INTEGER); CREATE INDEX kv_n ON kv (n)")
	committed := map[int]string{}
	for range 40 + r.IntN(40) {
		pending := map[int]string{}
		for k, v := range committed {
			pending[k] = v
		}
		mustExec(t, s, "BEGIN")
		for range 1 + r.IntN(30) {
			k := r.IntN(300)
			switch r.IntN(4) {
			case 0, 1:
				v := fmt.Sprintf("v%d-%d", k, r.IntN(1000))
				_, err := s.Exec(bg, fmt.Sprintf("INSERT INTO kv VALUES (%d, '%s', %d)", k, v, k%17))
				if _, exists := pending[k]; exists != (err != nil) {
					t.Fatalf("insert %d: exists=%v err=%v", k, exists, err)
				}
				if err == nil {
					pending[k] = v
				}
			case 2:
				v := fmt.Sprintf("u%d", r.IntN(1000))
				mustExec(t, s, fmt.Sprintf("UPDATE kv SET v = '%s' WHERE k = %d", v, k))
				if _, ok := pending[k]; ok {
					pending[k] = v
				}
			default:
				mustExec(t, s, fmt.Sprintf("DELETE FROM kv WHERE k = %d", k))
				delete(pending, k)
			}
		}
		if r.IntN(4) == 0 {
			mustExec(t, s, "ROLLBACK")
		} else {
			mustExec(t, s, "COMMIT")
			committed = pending
		}
	}
	// Leave a transaction open at the crash.
	mustExec(t, s, "BEGIN; DELETE FROM kv; INSERT INTO kv VALUES (999, 'ghost', 1)")

	db.Store().Abandon()
	data.Crash(r.IntN(64 << 10))
	wal.Crash(-1)
	data.Reopen()
	wal.Reopen()

	db2, err := OpenFiles(data, wal, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	s2 := db2.NewSession()
	got := query(t, s2, "SELECT k, v FROM kv ORDER BY k")
	var want []string
	keys := make([]int, 0, len(committed))
	for k := range committed {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		want = append(want, fmt.Sprintf("%d|%s", k, committed[k]))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("after recovery: %d rows, want %d\ngot  %v\nwant %v", len(got), len(want), got, want)
	}
	// The secondary index must agree with the table.
	for n := range 17 {
		viaIndex := query(t, s2, fmt.Sprintf("SELECT k FROM kv WHERE n = %d ORDER BY k", n))
		viaScan := query(t, s2, fmt.Sprintf("SELECT k FROM kv WHERE n + 0 = %d ORDER BY k", n))
		if !slices.Equal(viaIndex, viaScan) {
			t.Fatalf("index and table disagree for n=%d: %v vs %v", n, viaIndex, viaScan)
		}
	}
}
