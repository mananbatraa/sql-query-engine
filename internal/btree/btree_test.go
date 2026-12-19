package btree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/mananbatraa/sql-query-engine/internal/storage"
)

func newTx(t testing.TB, poolPages int) (*storage.Store, *storage.Tx) {
	t.Helper()
	s, _, err := storage.Open(storage.NewMemFile(), storage.NewMemFile(), storage.Options{PoolPages: poolPages})
	if err != nil {
		t.Fatal(err)
	}
	tx := s.Begin()
	if _, err := tx.AllocPage(); err != nil { // page 0: meta
		t.Fatal(err)
	}
	return s, tx
}

func key(i int) []byte { return binary.BigEndian.AppendUint64(nil, uint64(i)) }

func TestInsertGetDeleteScan(t *testing.T) {
	_, tx := newTx(t, 16)
	root, err := Create(tx)
	if err != nil {
		t.Fatal(err)
	}
	tr := Open(tx, root)
	const n = 5000
	perm := rand.New(rand.NewPCG(1, 2)).Perm(n)
	for _, i := range perm {
		if err := tr.Insert(key(i), fmt.Appendf(nil, "value-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tr.Insert(key(42), nil); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate insert: %v", err)
	}
	if cnt, err := tr.Check(); err != nil || cnt != n {
		t.Fatalf("check: %d %v", cnt, err)
	}
	if h, _ := tr.Height(); h < 2 {
		t.Fatalf("height %d, expected a multi-level tree", h)
	}
	for i := range n {
		v, ok, err := tr.Get(key(i))
		if err != nil || !ok || string(v) != fmt.Sprintf("value-%d", i) {
			t.Fatalf("get %d: %q %v %v", i, v, ok, err)
		}
	}
	// Range scan from the middle.
	c := tr.Seek(key(2500))
	for i := 2500; i < n; i++ {
		if !c.Valid() || !bytes.Equal(c.Key(), key(i)) {
			t.Fatalf("scan at %d", i)
		}
		c.Next()
	}
	if c.Valid() {
		t.Fatal("scan past end")
	}
	// Delete the upper half, then check Last skips the emptied leaves.
	for i := n / 2; i < n; i++ {
		if ok, err := tr.Delete(key(i)); err != nil || !ok {
			t.Fatalf("delete %d: %v %v", i, ok, err)
		}
	}
	if ok, _ := tr.Delete(key(n)); ok {
		t.Fatal("deleted missing key")
	}
	k, _, ok, err := tr.Last()
	if err != nil || !ok || !bytes.Equal(k, key(n/2-1)) {
		t.Fatalf("last = %x %v %v", k, ok, err)
	}
	if cnt, err := tr.Check(); err != nil || cnt != n/2 {
		t.Fatalf("check after delete: %d %v", cnt, err)
	}
}

func TestRootStaysPut(t *testing.T) {
	_, tx := newTx(t, 64)
	root, _ := Create(tx)
	tr := Open(tx, root)
	for i := range 2000 {
		if _, err := tr.Put(key(i), make([]byte, 100)); err != nil {
			t.Fatal(err)
		}
	}
	if tr.Root() != root {
		t.Fatal("root moved")
	}
	// Reopen through the root id only.
	if cnt, err := Open(tx, root).Check(); err != nil || cnt != 2000 {
		t.Fatalf("%d %v", cnt, err)
	}
}

func TestLargeEntries(t *testing.T) {
	_, tx := newTx(t, 64)
	root, _ := Create(tx)
	tr := Open(tx, root)
	big := bytes.Repeat([]byte{'x'}, MaxCellSize-20)
	for i := range 200 {
		if err := tr.Insert(key(i), big); err != nil {
			t.Fatal(err)
		}
	}
	if cnt, err := tr.Check(); err != nil || cnt != 200 {
		t.Fatalf("%d %v", cnt, err)
	}
	if err := tr.Insert(key(999), make([]byte, MaxCellSize)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized: %v", err)
	}
	// Large keys force internal splits with few separators per node.
	root2, _ := Create(tx)
	tr2 := Open(tx, root2)
	for i := range 300 {
		k := append(bytes.Repeat([]byte{'k'}, MaxKeySize-8), key(i)...)
		if err := tr2.Insert(k, []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if h, _ := tr2.Height(); h < 3 {
		t.Fatalf("height %d with large keys", h)
	}
	if cnt, err := tr2.Check(); err != nil || cnt != 300 {
		t.Fatalf("%d %v", cnt, err)
	}
}

func TestPutReplaces(t *testing.T) {
	_, tx := newTx(t, 16)
	root, _ := Create(tx)
	tr := Open(tx, root)
	if r, _ := tr.Put([]byte("a"), []byte("1")); r {
		t.Fatal("replaced on first put")
	}
	if r, _ := tr.Put([]byte("a"), []byte("2")); !r {
		t.Fatal("not replaced")
	}
	v, _, _ := tr.Get([]byte("a"))
	if string(v) != "2" {
		t.Fatalf("got %q", v)
	}
}

// TestRandomOpsAgainstModel compares the tree with a map under a random mix
// of inserts, overwrites and deletes, with a tiny buffer pool so pages are
// constantly evicted and re-read.
func TestRandomOpsAgainstModel(t *testing.T) {
	for seed := range uint64(5) {
		runModel(t, rand.New(rand.NewPCG(seed, 99)), 4000)
	}
}

func runModel(t testing.TB, r *rand.Rand, ops int) {
	s, tx := newTx(t, 8)
	root, err := Create(tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	model := map[string]string{}
	tx = s.Begin()
	tr := Open(tx, root)
	for op := range ops {
		k := fmt.Sprintf("k%05d", r.IntN(1500))
		switch r.IntN(10) {
		case 0, 1, 2:
			ok, err := tr.Delete([]byte(k))
			if err != nil {
				t.Fatal(err)
			}
			_, want := model[k]
			if ok != want {
				t.Fatalf("delete %s: %v want %v", k, ok, want)
			}
			delete(model, k)
		default:
			v := fmt.Sprintf("v%d-%s", op, bytes.Repeat([]byte{'.'}, r.IntN(200)))
			if _, err := tr.Put([]byte(k), []byte(v)); err != nil {
				t.Fatal(err)
			}
			model[k] = v
		}
		if op%500 == 499 {
			// Commit periodically so eviction can kick in.
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			tx = s.Begin()
			tr = Open(tx, root)
		}
	}
	cnt, err := tr.Check()
	if err != nil {
		t.Fatal(err)
	}
	if cnt != len(model) {
		t.Fatalf("tree has %d entries, model %d", cnt, len(model))
	}
	keys := make([]string, 0, len(model))
	for k := range model {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	c := tr.First()
	for _, k := range keys {
		if !c.Valid() || string(c.Key()) != k || string(c.Value()) != model[k] {
			t.Fatalf("scan mismatch at %s", k)
		}
		c.Next()
	}
}

func FuzzTreeOps(f *testing.F) {
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add(bytes.Repeat([]byte{0xff, 0x10, 0x80}, 50))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, tx := newTx(t, 8)
		root, _ := Create(tx)
		tr := Open(tx, root)
		model := map[string]int{}
		for i := 0; i+1 < len(data); i += 2 {
			k := []byte{data[i] % 64}
			k = append(k, bytes.Repeat([]byte{'p'}, int(data[i])%40)...)
			if data[i+1]%4 == 0 {
				ok, err := tr.Delete(k)
				if err != nil {
					t.Fatal(err)
				}
				if _, want := model[string(k)]; ok != want {
					t.Fatalf("delete mismatch")
				}
				delete(model, string(k))
				continue
			}
			val := bytes.Repeat([]byte{data[i+1]}, int(data[i+1])*3)
			if _, err := tr.Put(k, val); err != nil {
				t.Fatal(err)
			}
			model[string(k)] = len(val)
		}
		cnt, err := tr.Check()
		if err != nil {
			t.Fatal(err)
		}
		if cnt != len(model) {
			t.Fatalf("count %d want %d", cnt, len(model))
		}
	})
}
