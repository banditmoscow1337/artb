package artb

import (
	"math"
	"math/rand"
	"slices"
	"testing"
	"unsafe"

	"github.com/banditmoscow1337/arena"
)

func perfSessions(t *testing.T) (*AdaptiveRadixTree[uint64], *Session[uint64], *Session[uint64]) {
	t.Helper()
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	writer, reader := tree.NewSession(), tree.NewSession()
	t.Cleanup(writer.Close)
	t.Cleanup(reader.Close)
	return tree, writer, reader
}

func TestReadCursorTracksMutations(t *testing.T) {
	_, writer, reader := perfSessions(t)
	for key := uint64(0); key < 64; key++ {
		writer.ReplaceOrInsert(key, key+1000)
	}
	check := func(key, want uint64, present bool) {
		t.Helper()
		value, found := reader.Get(key)
		if found != present || (found && value != want) {
			t.Fatalf("Get(%d)=(%d,%v); want (%d,%v)", key, value, found, want, present)
		}
	}
	check(31, 1031, true)
	writer.ReplaceOrInsert(31, 9999)
	check(31, 9999, true)
	if !writer.Delete(31) {
		t.Fatal("Delete(31) failed")
	}
	check(31, 0, false)
	check(32, 1032, true)
	writer.ReplaceOrInsert(64, 1064)
	check(64, 1064, true) // Cache the full leaf before it splits.
	writer.ReplaceOrInsert(65, 1065)
	check(64, 1064, true)
	check(65, 1065, true)
	check(0, 1000, true)
}

func TestReadCursorGapsAndWraparound(t *testing.T) {
	_, writer, reader := perfSessions(t)
	for key := uint64(0); key <= 600; key += 3 {
		writer.ReplaceOrInsert(key, key+1000)
	}
	writer.ReplaceOrInsert(math.MaxUint64, 777)
	check := func(key uint64) {
		t.Helper()
		wantFound := key <= 600 && key%3 == 0
		value, found := reader.Get(key)
		if found != wantFound || (found && value != key+1000) {
			t.Fatalf("Get(%d)=(%d,%v)", key, value, found)
		}
	}
	for key := uint64(0); key <= 602; key++ {
		check(key)
	}
	for key := 602; key >= 0; key-- {
		check(uint64(key))
	}
	if value, found := reader.Get(math.MaxUint64); !found || value != 777 {
		t.Fatalf("Get(MaxUint64)=(%d,%v)", value, found)
	}
	check(0)
}

func TestReadCursorSurvivesAddressReuse(t *testing.T) {
	tree, writer, reader := perfSessions(t)
	for key := uint64(0); key <= 64; key++ {
		writer.ReplaceOrInsert(key, key+1000)
	}
	if value, found := reader.Get(64); !found || value != 1064 {
		t.Fatal("could not prime the right-leaf cursor")
	}
	old := reader.readCursor
	if old.offset == 0 || old.offset == tree.leafHeadOffset {
		t.Fatal("setup: expected a cached non-head leaf")
	}
	writer.Delete(63)
	writer.Delete(64)
	writer.PruneEmptyLeaves()
	// Retire additional unpublished nodes to reach the normal reclaim threshold.
	for i := 0; i < 256; i++ {
		writer.retireNode(type4, writer.allocNode4())
	}
	writer.flushNodes()
	tree.hebr.tryReclaim(tree)
	tree.hebr.tryReclaim(tree)

	off, err := tree.arena.AllocDense(uint64(unsafe.Sizeof(borderNode[uint64]{})))
	if err != nil {
		t.Fatal(err)
	}
	defer tree.arena.Free(off)
	if off != old.offset {
		t.Fatalf("setup: wanted reuse of %d; got %d", old.offset, off)
	}
	// The block now belongs to a different, unlinked object with an ABA version.
	ghost := (*borderNode[uint64])(tree.arena.GetPtr(off))
	*ghost = borderNode[uint64]{version: old.version, fenceKey: 63, count: 2}
	for i := range ghost.keys {
		ghost.keys[i] = math.MaxUint64
	}
	ghost.keys[0], ghost.keys[1] = 63, 64
	ghost.vals[0], ghost.vals[1] = 8888, 9999
	if value, found := reader.Get(64); found {
		t.Fatalf("stale cursor read the reused block: value=%d", value)
	}
	if value, found := reader.Get(1); !found || value != 1001 {
		t.Fatalf("live key lost after reclaim: value=%d found=%v", value, found)
	}
}

func TestWriteHintAfterPrune(t *testing.T) {
	tree, writer, reader := perfSessions(t)
	const n = 512
	keys := make([]uint64, n)
	for i := range keys {
		keys[i] = uint64(i) * uint64(0x9e3779b97f4a7c15)
	}
	rng := rand.New(rand.NewSource(17))
	for _, i := range rng.Perm(n) {
		writer.ReplaceOrInsert(keys[i], keys[i]^0x1234)
	}
	slices.Sort(keys)
	for _, key := range keys[n/2:] {
		if !writer.Delete(key) {
			t.Fatalf("Delete(%d) failed", key)
		}
	}
	writer.PruneEmptyLeaves()
	for _, i := range rng.Perm(n / 2) {
		key := keys[n/2+i]
		writer.ReplaceOrInsert(key, key^0x1234)
	}
	for _, i := range rng.Perm(n) {
		key := keys[i]
		writer.ReplaceOrInsert(key, key^0x5678)
	}
	if tree.Size() != n {
		t.Fatalf("Size=%d; want %d", tree.Size(), n)
	}
	for _, key := range keys {
		value, found := reader.Get(key)
		if !found || value != key^0x5678 {
			t.Fatalf("Get(%d)=(%d,%v)", key, value, found)
		}
	}
}

func TestCursorKeepsMatchingBounds(t *testing.T) {
	tree, s := reviewTree[uint64](t)
	for k := uint64(0); k <= 128; k += 2 {
		s.ReplaceOrInsert(k, k)
	}
	s.ReplaceOrInsert(1, 1)
	s.ReplaceOrInsert(128, 999)
	s.ReplaceOrInsert(2, 888)
	if tree.Size() != 66 {
		t.Errorf("updating an existing key increased size to %d; want 66", tree.Size())
	}
	if v, ok := s.Get(100); !ok || v != 100 {
		t.Errorf("unmodified key 100 hidden: value=%d found=%v", v, ok)
	}
}
