package artb

import (
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/banditmoscow1337/arena"
)

const testArenaSize = uint64(4) << 30

func TestTree_BasicInsertAndGet(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	session := tree.NewSession()
	defer session.Close()

	ReplaceOrInsert(session, 42, 42)

	val, found := Get(session, 42)
	if !found || val != 42 {
		t.Fatalf("expected to find 42, got %v (found: %v)", val, found)
	}

	_, found = Get(session, 99)
	if found {
		t.Fatal("found key that was not inserted")
	}
}

func TestTree_PrefixSplitting(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	session := tree.NewSession()
	defer session.Close()

	k1 := 0x11_22_33_44
	k2 := 0x11_22_33_99
	k3 := 0x11_22_99_00

	ReplaceOrInsert(session, k1, 1)
	ReplaceOrInsert(session, k2, 2)
	ReplaceOrInsert(session, k3, 3)

	tests := []struct {
		key int
		val int
	}{
		{k1, 1},
		{k2, 2},
		{k3, 3},
	}

	for _, tc := range tests {
		val, found := Get(session, tc.key)
		if !found || val != tc.val {
			t.Errorf("failed on key %x: expected %d, got %d", tc.key, tc.val, val)
		}
	}
}

// TestTree_FullNodeHierarchyGrowth forces a single radix node to grow from
// Node4 -> Node16 -> Node48 -> Node256 by inserting 256 keys sharing a 7-byte prefix.
func TestTree_FullNodeHierarchyGrowth(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	session := tree.NewSession()
	defer session.Close()

	// Base prefix: 0x01_02_03_04_05_06_07_00
	const basePrefix uint64 = 0x0102030405060700

	// Insert 256 keys varying only in the last byte
	for i := 0; i < 256; i++ {
		key := basePrefix | uint64(i)
		session.ReplaceOrInsert(key, i*10)
	}

	// Verify all 256 keys are retrievable
	for i := 0; i < 256; i++ {
		key := basePrefix | uint64(i)
		val, found := session.Get(key)
		if !found {
			t.Fatalf("failed to retrieve key 0x%X at Node256 level", key)
		}
		if val != i*10 {
			t.Fatalf("value mismatch for key 0x%X: expected %d, got %d", key, i*10, val)
		}
	}
}

// TestTree_LeafSplittingAndLinkedList verifies that inserting >64 keys under
// a shared path splits border nodes and correctly links nextOffset/prevOffset pointers.
func TestTree_LeafSplittingAndLinkedList(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	session := tree.NewSession()
	defer session.Close()

	const itemCount = 500 // Requires at least 8 border node splits (500 / 64)
	for i := 1; i <= itemCount; i++ {
		session.ReplaceOrInsert(uint64(i), i)
	}

	// Walk forward along the leaf linked list starting from leafHeadOffset
	currOff := tree.leafHeadOffset
	visitedKeys := 0
	var prevOff uint64 = 0

	for currOff != 0 {
		leaf := (*borderNode[int])(a.GetPtr(currOff))

		// Check back-pointer consistency
		if leaf.prevOffset != prevOff {
			t.Fatalf("leaf back-pointer mismatch at offset %d: expected prev %d, got %d",
				currOff, prevOff, leaf.prevOffset)
		}

		// Ensure active keys in this leaf are sorted
		for i := 0; i < int(leaf.count)-1; i++ {
			if leaf.keys[i] >= leaf.keys[i+1] {
				t.Fatalf("unsorted keys detected inside leaf node at offset %d", currOff)
			}
		}

		visitedKeys += int(leaf.count)
		prevOff = currOff
		currOff = leaf.nextOffset
	}

	if visitedKeys != itemCount {
		t.Fatalf("linked list traversal missed keys: expected %d, traversed %d", itemCount, visitedKeys)
	}
}

// TestTree_NodeHierarchyDeletion verifies sequential deletion across multiple
// border leaves while preserving remaining keys.
func TestTree_NodeHierarchyDeletion(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	session := tree.NewSession()
	defer session.Close()

	const basePrefix uint64 = 0x0A0B0C0D0E0F0000
	const keyCount = 200

	// Populate tree to expand inner node structure
	for i := 0; i < keyCount; i++ {
		session.ReplaceOrInsert(basePrefix|uint64(i), i)
	}

	// Sequentially delete half of the keys
	for i := 0; i < keyCount/2; i++ {
		deleted := session.Delete(basePrefix | uint64(i))
		if !deleted {
			t.Fatalf("failed to delete key 0x%X", basePrefix|uint64(i))
		}
	}

	// Verify deleted keys return false, remaining keys return true
	for i := 0; i < keyCount; i++ {
		val, found := session.Get(basePrefix | uint64(i))
		if i < keyCount/2 {
			if found {
				t.Fatalf("key 0x%X should be deleted, but was found with val %d", basePrefix|uint64(i), val)
			}
		} else {
			if !found || val != i {
				t.Fatalf("expected key 0x%X to exist with val %d, got %d (found: %v)", basePrefix|uint64(i), i, val, found)
			}
		}
	}
}

func newScanTree(tb testing.TB) (*AdaptiveRadixTree[uint64], *Session[uint64]) {
	tb.Helper()
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = a.Close() })
	tree, err := New[uint64](a)
	if err != nil {
		tb.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	tb.Cleanup(s.Close)
	return tree, s
}

func TestTree_NodeExpansion(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	session := tree.NewSession()
	defer session.Close()

	for i := 0; i < 300; i++ {
		ReplaceOrInsert(session, i, i)
	}

	for i := 0; i < 300; i++ {
		val, found := Get(session, i)
		if !found || val != i {
			t.Errorf("missing or incorrect value for key %d", i)
		}
	}
}

func TestOCC_DataRace_Torture(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()
	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(100)

	for i := 0; i < 50; i++ {
		go func() {
			defer wg.Done()
			session := tree.NewSession()
			defer session.Close()
			for j := 0; j < 10000; j++ {
				session.ReplaceOrInsert(uint64((j%512)+1), j)
			}
		}()
	}

	for i := 0; i < 50; i++ {
		go func() {
			defer wg.Done()
			session := tree.NewSession()
			defer session.Close()
			for j := 0; j < 10000; j++ {
				session.Get(uint64((j % 512) + 1))
			}
		}()
	}

	wg.Wait()
}

func TestTree_ConcurrentMutations(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	const numGoroutines = 8
	const numOps = 2000

	var wg sync.WaitGroup
	wg.Add(numGoroutines)

	for i := 0; i < numGoroutines; i++ {
		go func(gID int) {
			defer wg.Done()
			session := tree.NewSession()
			defer session.Close()

			for j := 0; j < numOps; j++ {
				ReplaceOrInsert(session, gID*numOps+j, j)
			}
		}(i)
	}
	wg.Wait()

	if tree.Size() != numGoroutines*numOps {
		t.Fatalf("expected tree size %d, got %d", numGoroutines*numOps, tree.Size())
	}
}

func reviewTree[T any](t *testing.T) (*AdaptiveRadixTree[T], *Session[T]) {
	t.Helper()
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	tree, err := New[T](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	t.Cleanup(s.Close)
	return tree, s
}

func TestEmptyRightLeafHidesLiveKeys(t *testing.T) {
	tree, s := reviewTree[uint64](t)
	for k := uint64(0); k <= 64; k++ {
		s.ReplaceOrInsert(k, k+1000)
	}
	for _, k := range []uint64{63, 64} {
		if !s.Delete(k) {
			t.Fatalf("Delete(%d) failed", k)
		}
	}
	if tree.Size() != 63 {
		t.Fatalf("size=%d", tree.Size())
	}
	if v, ok := s.Get(1); !ok || v != 1001 {
		t.Fatalf("live key 1 hidden: value=%d found=%v", v, ok)
	}
}

func TestSessionSupportsNinthSizeClass(t *testing.T) {
	_, s := reviewTree[[64]byte](t)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("valid pointer-free value type caused panic: %v", r)
		}
	}()
	for k := uint64(0); k <= 64; k++ {
		s.ReplaceOrInsert(k, [64]byte{byte(k)})
	}
}

func TestLargeSessionAllocationsDoNotOverlap(t *testing.T) {
	_, s := reviewTree[uint64](t)
	const size = uint64(64*1024 + 1024)
	a := s.alloc(size)
	b := s.alloc(9000)
	if uint64(b) < uint64(a)+uint64(size) && uint64(a) < uint64(b)+9000 {
		t.Fatalf("allocations overlap: first=[%d,%d), second=[%d,%d)", a, uint64(a)+uint64(size), b, uint64(b)+9000)
	}
}

func TestArenaOffsetsAboveFourGiB(t *testing.T) {
	const boundary = uint64(1) << 32
	a, err := arena.New(boundary + 8*arena.RegionSize)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	if tree.leafHeadOffset >= boundary {
		t.Fatal("expected the initial leaf below 4 GiB")
	}

	// AllocChunk reserves virtual address space without touching every page.
	// Keep the head leaf below the boundary, then allocate its siblings above it.
	for {
		off, err := a.AllocChunk(arena.RegionSize, 1)
		if err != nil {
			t.Fatal(err)
		}
		if off >= boundary {
			break
		}
	}
	s := tree.NewSession()
	defer s.Close()
	for key := uint64(0); key < 192; key++ {
		s.ReplaceOrInsert(key, key+1)
	}
	if off := tree.getRootOffset(); off < boundary {
		t.Fatalf("ART root offset %d is below 4 GiB", off)
	}
	head := (*borderNode[uint64])(a.GetPtr(tree.leafHeadOffset))
	if off := atomic.LoadUint64(&head.nextOffset); off < boundary {
		t.Fatalf("sibling offset %d is below 4 GiB", off)
	}
	for key := uint64(0); key < 192; key++ {
		if value, ok := s.Get(key); !ok || value != key+1 {
			t.Fatalf("Get(%d) = (%d, %v)", key, value, ok)
		}
	}
	var values []uint64
	s.Range(0, 192, func(batch []uint64) bool {
		values = append(values, batch...)
		return true
	})
	if len(values) != 192 {
		t.Fatalf("range returned %d values, want 192", len(values))
	}
	for i, value := range values {
		if value != uint64(i+1) {
			t.Fatalf("range value %d = %d", i, value)
		}
	}
	if !s.Delete(191) {
		t.Fatal("failed to delete a key above the boundary")
	}
	if _, ok := s.Get(191); ok {
		t.Fatal("deleted key remains visible")
	}

	// Recycled blocks must also preserve their full-width free-list links.
	off := s.allocNode4()
	if off < boundary {
		t.Fatalf("node offset %d is below 4 GiB", off)
	}
	a.Free(off)
	reused, err := a.AllocDense(uint64(unsafe.Sizeof(node4{})))
	if err != nil {
		t.Fatal(err)
	}
	if reused != off {
		t.Fatalf("reused offset = %d, want %d", reused, off)
	}
	a.Free(reused)
}

func TestFullLeafUpdateDoesNotSplit(t *testing.T) {
	tree, s := reviewTree[uint64](t)
	for k := uint64(0); k < 64; k++ {
		s.ReplaceOrInsert(k, k)
	}
	s.ReplaceOrInsert(31, 999)
	head := (*borderNode[uint64])(tree.arena.GetPtr(tree.leafHeadOffset))
	if head.nextOffset != 0 {
		t.Fatal("updating existing key split a full leaf")
	}
}
