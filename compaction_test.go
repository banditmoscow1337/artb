package artb

import (
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/banditmoscow1337/arena"
)

type artTreeStats struct {
	counts         [4]int // indexed by type4..type256
	nonRootOneEdge int
	nonRootEmpty   int
	oversized      int
	artBytes       uintptr
}

func collectARTStats[T any](t *AdaptiveRadixTree[T]) artTreeStats {
	var st artTreeStats
	var walk func(off uint64, isRoot bool)
	walk = func(off uint64, isRoot bool) {
		if off == 0 || isLeafOffset(off) {
			return
		}
		n := (*artNode)(t.arena.GetPtr(off))
		st.counts[n.nodeType]++
		if !isRoot {
			if n.numEdges == 0 {
				st.nonRootEmpty++
			}
			if n.numEdges == 1 {
				st.nonRootOneEdge++
			}
		}
		if _, shouldDowngrade := downgradeTargetType(n.nodeType, n.numEdges); shouldDowngrade {
			st.oversized++
		}
		switch n.nodeType {
		case type4:
			st.artBytes += unsafe.Sizeof(node4{})
			n4 := (*node4)(unsafe.Pointer(n))
			for i := uint16(0); i < n.numEdges; i++ {
				walk(n4.children[i], false)
			}
		case type16:
			st.artBytes += unsafe.Sizeof(node16{})
			n16 := (*node16)(unsafe.Pointer(n))
			for i := uint16(0); i < n.numEdges; i++ {
				walk(n16.children[i], false)
			}
		case type48:
			st.artBytes += unsafe.Sizeof(node48{})
			n48 := (*node48)(unsafe.Pointer(n))
			for _, pos := range n48.keys {
				if pos > 0 {
					walk(n48.children[pos-1], false)
				}
			}
		case type256:
			st.artBytes += unsafe.Sizeof(node256{})
			n256 := (*node256)(unsafe.Pointer(n))
			for _, ch := range n256.children {
				if ch != 0 {
					walk(ch, false)
				}
			}
		}
	}
	walk(t.rootOffset.Load(), true)
	return st
}

func TestCompaction_NodeDowngradeAndRecompression(t *testing.T) {
	t.Run("100k_delete_99_9_percent", func(t *testing.T) {
		a, err := arena.New(64*1024*1024, arena.WithNonMoving())
		if err != nil {
			t.Fatalf("arena.New failed: %v", err)
		}
		defer a.Close()

		tree, err := New[uint64](a)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		s := tree.NewSession()
		defer s.Close()

		const totalKeys = 100_000
		const keepEvery = 1000 // keep 100 keys (0.1%)

		// Spread keys across the top byte and lower bytes so root and inner nodes
		// grow into node16, node48, and node256.
		keyFor := func(i int) uint64 {
			hi := uint64(i%256) << 56
			mid := uint64((i/256)%256) << 40
			lo := uint64(i)
			return hi | mid | lo
		}

		for i := 0; i < totalKeys; i++ {
			k := keyFor(i)
			s.ReplaceOrInsert(k, uint64(i+1))
		}
		if got := tree.Size(); got != totalKeys {
			t.Fatalf("after insert: Size() = %d, want %d", got, totalKeys)
		}

		before := collectARTStats(tree)
		if before.counts[type256] == 0 {
			t.Fatalf("expected node256 to be created for 100k spread keys, stats=%+v", before)
		}

		// Delete 99.9% of keys.
		kept := make(map[uint64]uint64, totalKeys/keepEvery)
		for i := 0; i < totalKeys; i++ {
			k := keyFor(i)
			if i%keepEvery == 0 {
				kept[k] = uint64(i + 1)
				continue
			}
			if !s.Delete(k) {
				t.Fatalf("Delete(i=%d, k=%#x) failed", i, k)
			}
		}
		if got := tree.Size(); got != int64(len(kept)) {
			t.Fatalf("after delete: Size() = %d, want %d", got, len(kept))
		}

		s.PruneEmptyLeaves()
		// Advance HEBR epochs so retired leaves and downgraded ART nodes return to arena.
		for i := 0; i < epochCount+1; i++ {
			tree.hebr.tryReclaim(tree)
		}

		after := collectARTStats(tree)
		if after.oversized != 0 {
			t.Fatalf("found %d oversized ART nodes after prune: %+v", after.oversized, after)
		}
		if after.nonRootEmpty != 0 || after.nonRootOneEdge != 0 {
			t.Fatalf("expected no empty or 1-edge non-root ART nodes after prune: %+v", after)
		}
		if after.artBytes >= before.artBytes/4 {
			t.Fatalf("ART memory did not shrink enough: before=%d B, after=%d B (before=%+v, after=%+v)",
				before.artBytes, after.artBytes, before, after)
		}
		if after.counts[type256] != 0 {
			t.Fatalf("expected all node256 to downgrade for 100 surviving keys, after=%+v", after)
		}
		if got := tree.hebr.garbageCount.Load(); got >= 256 {
			t.Fatalf("expected retired nodes to be reclaimed back to arena, remaining garbageCount=%d", got)
		}

		// Verify all surviving keys via Get and Range, and spot-check deleted keys.
		for k, want := range kept {
			if got, ok := s.Get(k); !ok || got != want {
				t.Fatalf("Get(%#x) = (%d, %v), want (%d, true)", k, got, ok, want)
			}
		}
		for i := 1; i < totalKeys; i += 997 {
			if i%keepEvery == 0 {
				continue
			}
			if _, ok := s.Get(keyFor(i)); ok {
				t.Fatalf("deleted key i=%d (%#x) still present", i, keyFor(i))
			}
		}
		scanned := 0
		s.Range(0, ^uint64(0), func(vals []uint64) bool {
			scanned += len(vals)
			return true
		})
		if scanned != len(kept) {
			t.Fatalf("Range scanned %d values, want %d", scanned, len(kept))
		}
	})

	t.Run("hysteresis_thresholds", func(t *testing.T) {
		a, err := arena.New(16*1024*1024, arena.WithNonMoving())
		if err != nil {
			t.Fatalf("arena.New failed: %v", err)
		}
		defer a.Close()

		tree, err := New[uint64](a)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		s := tree.NewSession()
		defer s.Close()

		// Build a root with 49 distinct top-byte leaves so root grows to node256.
		// Each leaf has 1 key (split via insertARTIndex directly for exact edge control).
		prevOff := tree.leafHeadOffset
		for i := 0; i < 49; i++ {
			fence := uint64(i+1) << 56
			off := s.allocBorderNode()
			n := (*borderNode[uint64])(tree.arena.GetPtr(off))
			n.fenceKey = fence
			n.prevOffset = prevOff
			(*borderNode[uint64])(tree.arena.GetPtr(prevOff)).nextOffset = off
			prevOff = off
			s.insertARTIndex(fence, off)
		}

		rootType := func() uint8 {
			return (*artNode)(tree.arena.GetPtr(tree.rootOffset.Load())).nodeType
		}
		if got := rootType(); got != type256 {
			t.Fatalf("initial root type = %d, want type256 (%d)", got, type256)
		}

		removeRootEdge := func(idx int) {
			root := (*artNode)(tree.arena.GetPtr(tree.rootOffset.Load()))
			s.removeChild(root, byte(idx+1))
		}

		// Drop 49 -> 38 edges: must stay type256 (hysteresis).
		for i := 48; i >= 38; i-- {
			removeRootEdge(i)
		}
		s.pruneEmptyARTSubtrees(0, 0, tree.rootOffset.Load())
		if got := rootType(); got != type256 {
			t.Fatalf("at 38 edges: root type = %d, want type256", got)
		}

		// Drop 38 -> 37 edges: must downgrade to type48.
		removeRootEdge(37)
		s.pruneEmptyARTSubtrees(0, 0, tree.rootOffset.Load())
		if got := rootType(); got != type48 {
			t.Fatalf("at 37 edges: root type = %d, want type48", got)
		}

		// Drop 37 -> 13 edges: must stay type48.
		for i := 36; i >= 13; i-- {
			removeRootEdge(i)
		}
		s.pruneEmptyARTSubtrees(0, 0, tree.rootOffset.Load())
		if got := rootType(); got != type48 {
			t.Fatalf("at 13 edges: root type = %d, want type48", got)
		}

		// Drop 13 -> 12 edges: must downgrade to type16.
		removeRootEdge(12)
		s.pruneEmptyARTSubtrees(0, 0, tree.rootOffset.Load())
		if got := rootType(); got != type16 {
			t.Fatalf("at 12 edges: root type = %d, want type16", got)
		}

		// Drop 12 -> 4 edges: must stay type16.
		for i := 11; i >= 4; i-- {
			removeRootEdge(i)
		}
		s.pruneEmptyARTSubtrees(0, 0, tree.rootOffset.Load())
		if got := rootType(); got != type16 {
			t.Fatalf("at 4 edges: root type = %d, want type16", got)
		}

		// Drop 4 -> 3 edges: must downgrade to type4.
		removeRootEdge(3)
		s.pruneEmptyARTSubtrees(0, 0, tree.rootOffset.Load())
		if got := rootType(); got != type4 {
			t.Fatalf("at 3 edges: root type = %d, want type4", got)
		}
	})

	t.Run("path_recompression_leaf_and_inner", func(t *testing.T) {
		a, err := arena.New(16*1024*1024, arena.WithNonMoving())
		if err != nil {
			t.Fatalf("arena.New failed: %v", err)
		}
		defer a.Close()

		tree, err := New[uint64](a)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		s := tree.NewSession()
		defer s.Close()

		// Create 3 leaves sharing byte 0 = 0x10:
		//   k1 = 0x10_AA_11_00_00_00_00_01
		//   k2 = 0x10_BB_22_33_44_00_00_01
		//   k3 = 0x10_BB_22_33_55_00_00_01
		// Root[0x10] -> nodeA (prefixLen=0, edges 0xAA -> leaf1, 0xBB -> nodeB)
		// nodeB (prefix=0x2233, prefixLen=2, edges 0x44 -> leaf2, 0x55 -> leaf3)
		fences := []uint64{
			0x10AA110000000001,
			0x10BB223344000001,
			0x10BB223355000001,
		}
		prevOff := tree.leafHeadOffset
		for i, fence := range fences {
			off := s.allocBorderNode()
			n := (*borderNode[uint64])(tree.arena.GetPtr(off))
			n.fenceKey = fence
			n.prevOffset = prevOff
			(*borderNode[uint64])(tree.arena.GetPtr(prevOff)).nextOffset = off
			prevOff = off
			s.insertARTIndex(fence, off)
			s.ReplaceOrInsert(fence, uint64(100+i))
		}

		// Step 1: Delete k1 and prune -> nodeA has 1 inner child (nodeB).
		// Path re-compression must merge nodeA + edge 0xBB + nodeB(prefix 0x2233)
		// into root[0x10] -> mergedNode (prefix=0xBB2233, prefixLen=3).
		if !s.Delete(fences[0]) {
			t.Fatalf("Delete(%#x) failed", fences[0])
		}
		s.PruneEmptyLeaves()

		root := (*artNode)(tree.arena.GetPtr(tree.rootOffset.Load()))
		child10 := tree.findChildOffset(root, 0x10)
		if child10 == 0 || isLeafOffset(child10) {
			t.Fatalf("expected merged inner node under root[0x10], got %#x", child10)
		}
		merged := (*artNode)(tree.arena.GetPtr(child10))
		if merged.prefixLen != 3 || merged.prefix != 0xBB22330000000000 {
			t.Fatalf("merged prefix = (%#x, len=%d), want (0xbb22330000000000, len=3)", merged.prefix, merged.prefixLen)
		}
		for i := 1; i < len(fences); i++ {
			if v, ok := s.Get(fences[i]); !ok || v != uint64(100+i) {
				t.Fatalf("after inner merge Get(%#x) = (%d, %v), want (%d, true)", fences[i], v, ok, 100+i)
			}
		}

		// Step 2: Delete k2 and prune -> mergedNode has 1 tagged leaf child (leaf3).
		// Path re-compression must collapse mergedNode so root[0x10] points directly to tagged leaf3.
		if !s.Delete(fences[1]) {
			t.Fatalf("Delete(%#x) failed", fences[1])
		}
		s.PruneEmptyLeaves()

		root = (*artNode)(tree.arena.GetPtr(tree.rootOffset.Load()))
		child10 = tree.findChildOffset(root, 0x10)
		if !isLeafOffset(child10) {
			t.Fatalf("expected root[0x10] to collapse to tagged leaf, got %#x", child10)
		}
		if v, ok := s.Get(fences[2]); !ok || v != 102 {
			t.Fatalf("after leaf collapse Get(%#x) = (%d, %v), want (102, true)", fences[2], v, ok)
		}

		// Step 3: Re-inserting a key with a differing prefix under 0x10 must work cleanly.
		s.ReplaceOrInsert(0x10BB990000000001, 999)
		if v, ok := s.Get(0x10BB990000000001); !ok || v != 999 {
			t.Fatalf("Get(reinserted) = (%d, %v), want (999, true)", v, ok)
		}
		if v, ok := s.Get(fences[2]); !ok || v != 102 {
			t.Fatalf("Get(surviving) = (%d, %v), want (102, true)", v, ok)
		}
	})
}

func countLeaves[T any](t *AdaptiveRadixTree[T]) int {
	n := 0
	for off := t.leafHeadOffset; off != 0; {
		node := (*borderNode[T])(t.arena.GetPtr(off))
		n++
		off = atomic.LoadUint64(&node.nextOffset)
	}
	return n
}

func TestCompaction_MergeHalfEmptyLeaves(t *testing.T) {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	defer s.Close()

	const totalKeys = 512
	for k := uint64(0); k < totalKeys; k++ {
		s.ReplaceOrInsert(k, k+1000)
	}
	leavesBefore := countLeaves(tree)
	if leavesBefore < 8 {
		t.Fatalf("expected at least 8 leaves for %d keys, got %d", totalKeys, leavesBefore)
	}

	// Keep 12 keys per 64-key block so no leaf becomes empty, but every leaf
	// crosses BorderCapacity/4 and adjacent pairs satisfy leaf.count + next.count <= 32.
	kept := make(map[uint64]uint64)
	for k := uint64(0); k < totalKeys; k++ {
		if k%64 < 12 {
			kept[k] = k + 1000
			continue
		}
		if !s.Delete(k) {
			t.Fatalf("Delete(%d) failed", k)
		}
	}

	s.CompactLeaves()

	leavesAfter := countLeaves(tree)
	if leavesAfter > leavesBefore/2 {
		t.Fatalf("expected half-empty leaves to merge: before=%d, after=%d", leavesBefore, leavesAfter)
	}

	checkRoutes(t, tree, []uint64{0, 64, 128, 256, 511})

	for k := uint64(0); k < totalKeys; k++ {
		want, expectFound := kept[k]
		got, found := s.Get(k)
		if found != expectFound || (expectFound && got != want) {
			t.Fatalf("Get(%d) = (%d, %v), want (%d, %v)", k, got, found, want, expectFound)
		}
	}
	scanned := 0
	s.Range(0, totalKeys, func(vals []uint64) bool {
		scanned += len(vals)
		return true
	})
	if scanned != len(kept) {
		t.Fatalf("Range scanned %d values, want %d", scanned, len(kept))
	}
}

func TestCompaction_IncrementalPruneSkipsLiveLeaves(t *testing.T) {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	defer s.Close()

	const totalKeys = 4096
	for k := uint64(0); k < totalKeys; k++ {
		s.ReplaceOrInsert(k, k+1)
	}

	// Empty a single middle leaf via Delete (enqueues 1 offset without overflowing).
	targetOff := tree.locateLeaf(2048)
	if targetOff == 0 || targetOff == tree.leafHeadOffset {
		t.Fatalf("expected non-head leaf for key 2048, got %d", targetOff)
	}
	targetLeaf := (*borderNode[uint64])(tree.arena.GetPtr(targetOff))
	var toDelete []uint64
	for i := 0; i < int(targetLeaf.count); i++ {
		toDelete = append(toDelete, targetLeaf.keys[i])
	}
	for _, k := range toDelete {
		if !s.Delete(k) {
			t.Fatalf("Delete(%d) failed", k)
		}
	}

	// Lock leafHeadOffset: a full O(N/64) sweep from leafHeadOffset would block or skip,
	// whereas the O(empty_leaves) incremental queue must unlink targetOff without touching head.
	head := (*borderNode[uint64])(tree.arena.GetPtr(tree.leafHeadOffset))
	if !head.lock() {
		t.Fatal("failed to lock leafHeadOffset")
	}
	headLocked := true
	unlockHead := func() {
		if headLocked {
			head.unlock()
			headLocked = false
		}
	}
	defer unlockHead()

	done := make(chan struct{})
	go func() {
		pruner := tree.NewSession()
		defer pruner.Close()
		pruner.PruneEmptyLeaves()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		unlockHead()
		t.Fatal("PruneEmptyLeaves blocked on locked leafHeadOffset instead of using incremental queue")
	}
	unlockHead()

	if atomic.LoadUint64(&targetLeaf.version)&obsoleteBit == 0 {
		t.Fatal("expected emptied middle leaf to be marked obsolete by incremental prune")
	}
	for _, k := range toDelete {
		if _, ok := s.Get(k); ok {
			t.Fatalf("deleted key %d still found after incremental prune", k)
		}
	}
	if v, ok := s.Get(0); !ok || v != 1 {
		t.Fatalf("Get(0) = (%d, %v), want (1, true)", v, ok)
	}
	if v, ok := s.Get(totalKeys - 1); !ok || v != totalKeys {
		t.Fatalf("Get(%d) = (%d, %v), want (%d, true)", totalKeys-1, v, ok, totalKeys)
	}
}

func TestHEBR_ExplicitReclaimSmallBatch(t *testing.T) {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	defer s.Close()

	// Retire only 5 nodes (well below the automatic 256 threshold).
	for i := 0; i < 5; i++ {
		off := s.allocNode4()
		s.retireNode(type4, off)
	}
	// Automatic tryReclaim should not flush or reclaim < 256 nodes.
	tree.hebr.tryReclaim(tree)
	if got := s.localCount[type4]; got != 5 {
		t.Fatalf("expected 5 buffered local nodes before FlushAndReclaim, got %d", got)
	}

	s.FlushAndReclaim()

	if got := s.localCount[type4]; got != 0 {
		t.Fatalf("expected localCount == 0 after FlushAndReclaim, got %d", got)
	}
	if got := tree.hebr.garbageCount.Load(); got != 0 {
		t.Fatalf("expected garbageCount == 0 after FlushAndReclaim, got %d", got)
	}
}

func TestCompaction_RelocateRootAndBorderNode(t *testing.T) {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	defer s.Close()

	for k := uint64(0); k < 256; k++ {
		s.ReplaceOrInsert(k, k+500)
	}

	// 1. Relocate root via relocateChild(0, 0, rootOff).
	oldRoot := tree.getRootOffset()
	if oldRoot == 0 {
		t.Fatal("expected non-zero root offset")
	}
	newRoot := s.relocateChild(0, 0, oldRoot)
	if newRoot == oldRoot || tree.getRootOffset() != newRoot {
		t.Fatalf("root relocation failed: old=%d new=%d current=%d", oldRoot, newRoot, tree.getRootOffset())
	}
	if (*artNode)(a.GetPtr(oldRoot)).readVersion()&obsoleteBit == 0 {
		t.Fatal("expected old root to be marked obsolete")
	}

	// 2. Relocate a middle borderNode via tagged leaf offset.
	oldLeaf := tree.locateLeaf(128)
	if oldLeaf == 0 || oldLeaf == tree.leafHeadOffset {
		t.Fatalf("expected non-head leaf for key 128, got %d", oldLeaf)
	}
	newTagged := s.relocateChild(0, 0, tagLeafOffset(oldLeaf))
	if !isLeafOffset(newTagged) {
		t.Fatalf("expected tagged leaf return, got %#x", newTagged)
	}
	newLeaf := untagLeafOffset(newTagged)
	if newLeaf == oldLeaf {
		t.Fatalf("expected borderNode offset to change, stayed %d", oldLeaf)
	}
	if atomic.LoadUint64(&(*borderNode[uint64])(a.GetPtr(oldLeaf)).version)&obsoleteBit == 0 {
		t.Fatal("expected old borderNode to be marked obsolete")
	}

	// Verify linked list, routing, Get, Range, and Compact().
	checkRoutes(t, tree, []uint64{0, 64, 128, 192, 255})
	for k := uint64(0); k < 256; k++ {
		if v, ok := s.Get(k); !ok || v != k+500 {
			t.Fatalf("Get(%d) = (%d, %v), want (%d, true)", k, v, ok, k+500)
		}
	}

	s.Compact()
	for k := uint64(0); k < 256; k++ {
		if v, ok := s.Get(k); !ok || v != k+500 {
			t.Fatalf("after Compact Get(%d) = (%d, %v), want (%d, true)", k, v, ok, k+500)
		}
	}
}

func TestMemoryStability_LongChurn(t *testing.T) {
	a, err := arena.New(32*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	// [32]byte values make each borderNode ~4 KiB: 1M sequential keys without
	// pruning & reclamation would need >64 MiB and OOM a 32 MiB arena.
	tree, err := New[[32]byte](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	defer s.Close()

	cycles := 1_000_000
	if testing.Short() {
		cycles = 100_000
	}
	const window = 4096
	const pruneInterval = 4096

	var val [32]byte
	for i := 0; i < cycles; i++ {
		k := uint64(i)
		val[0] = byte(i)
		val[7] = byte(i >> 8)
		s.ReplaceOrInsert(k, val)
		if i >= window {
			if !s.Delete(uint64(i - window)) {
				t.Fatalf("Delete(%d) failed at cycle %d", i-window, i)
			}
		}
		if (i+1)%pruneInterval == 0 {
			s.PruneEmptyLeaves()
			s.FlushAndReclaim()
			a.Trim()
		}
	}

	s.PruneEmptyLeaves()
	s.FlushAndReclaim()
	a.Trim()

	if got := tree.Size(); got != window {
		t.Fatalf("final Size() = %d, want %d", got, window)
	}
	start := cycles - window
	for i := start; i < cycles; i++ {
		got, ok := s.Get(uint64(i))
		if !ok || got[0] != byte(i) || got[7] != byte(i>>8) {
			t.Fatalf("Get(%d) = (%x, %v), mismatch", i, got[:8], ok)
		}
	}
	if _, ok := s.Get(uint64(start - 1)); ok {
		t.Fatalf("evicted key %d still present", start-1)
	}
}

// TestTree_PruneEmptyLeaves validates unlinking empty border nodes
// and reclaiming tree memory after bulk deletes.
func TestTree_PruneEmptyLeavesAndCompaction(t *testing.T) {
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

	// Insert and then delete 300 keys to create completely empty border leaves
	for i := 1; i <= 300; i++ {
		session.ReplaceOrInsert(uint64(i), i)
	}
	for i := 1; i <= 300; i++ {
		session.Delete(uint64(i))
	}

	// Run leaf pruning
	session.PruneEmptyLeaves()

	// Ensure all deleted keys still return not found without panicking
	for i := 1; i <= 300; i++ {
		_, found := session.Get(uint64(i))
		if found {
			t.Fatalf("found key %d that should have been deleted and pruned", i)
		}
	}
}

// TestTree_CompactionAndRelocateChild verifies that calling relocateChild on a node
// allocates a new dense object, transfers header/children, marks the old node obsolete,
// and correctly updates the parent reference.
func TestTree_CompactionAndRelocateChild(t *testing.T) {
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

	// Insert 65 keys to force a border node split and ART root creation.
	// Prefix: 0x01_01
	for i := uint64(0); i < 65; i++ {
		session.ReplaceOrInsert(0x0101000000000000|i, int(i))
	}
	// Insert another 65 keys in a different branch to guarantee an inner node branch.
	// Prefix: 0x01_02
	for i := uint64(0); i < 65; i++ {
		session.ReplaceOrInsert(0x0102000000000000|i, int(i+100))
	}

	rootOffset := tree.getRootOffset()
	if rootOffset == 0 {
		t.Fatal("expected non-zero root offset after 130 insertions")
	}

	rootNode := (*artNode)(a.GetPtr(rootOffset))

	// Root keeps prefixLen == 0; byte 0x01 points to the inner node
	// whose edges diverge on bytes 0x01 and 0x02.
	childOffset := tree.findChildOffset(rootNode, 0x01)
	if childOffset == 0 {
		t.Fatal("expected non-zero child offset for char 0x01")
	}

	// Perform explicit child relocation
	newChildOffset := session.relocateChild(rootOffset, 0x01, childOffset)
	if newChildOffset == childOffset {
		t.Fatal("expected child offset to change after relocation")
	}

	// Verify old node is marked obsolete
	oldChildNode := (*artNode)(a.GetPtr(childOffset))
	if oldChildNode.readVersion()&obsoleteBit == 0 {
		t.Fatal("expected relocated node to be marked obsolete")
	}

	// Verify lookup still succeeds through updated parent pointer
	val, found := session.Get(0x0101000000000000)
	if !found || val != 0 {
		t.Fatalf("failed to retrieve key after child relocation: got %v", val)
	}
}

func TestPruneEmptyIndexedLeaf(t *testing.T) {
	tree, s := reviewTree[uint64](t)
	for k := uint64(0); k <= 64; k++ {
		s.ReplaceOrInsert(k, k)
	}
	s.Delete(63)
	s.Delete(64)
	head := (*borderNode[uint64])(tree.arena.GetPtr(tree.leafHeadOffset))
	emptyOff := head.nextOffset
	if emptyOff == 0 {
		t.Fatal("setup: expected right leaf")
	}
	s.PruneEmptyLeaves()
	if head.nextOffset == emptyOff {
		t.Fatal("empty indexed right leaf was not unlinked")
	}
}
