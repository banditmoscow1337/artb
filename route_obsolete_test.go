package artb

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/banditmoscow1337/arena"
)

func TestPrune_NoLinearFallbackOnObsolete(t *testing.T) {
	a, err := arena.New(16 * 1024 * 1024)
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

	const totalKeys = 2048
	for k := uint64(0); k < totalKeys; k++ {
		s.ReplaceOrInsert(k, k+1)
	}

	// Pick a middle leaf, empty it, and prune it so it gets marked obsoleteBit.
	prunedOff := tree.locateLeaf(1000)
	if prunedOff == 0 || prunedOff == tree.leafHeadOffset {
		t.Fatalf("expected non-head leaf for key 1000, got %d", prunedOff)
	}
	prunedLeaf := (*borderNode[uint64])(tree.arena.GetPtr(prunedOff))
	var keysToDelete []uint64
	for i := 0; i < int(prunedLeaf.count); i++ {
		keysToDelete = append(keysToDelete, prunedLeaf.keys[i])
	}
	for _, k := range keysToDelete {
		if !s.Delete(k) {
			t.Fatalf("Delete(%d) failed", k)
		}
	}

	s.Begin()
	s.PruneEmptyLeaves()
	s.End()

	if atomic.LoadUint64(&prunedLeaf.version)&obsoleteBit == 0 {
		t.Fatal("expected pruned leaf to have obsoleteBit set")
	}

	const targetKey uint64 = 1800
	wantOff := tree.locateLeaf(targetKey)
	if wantOff == 0 || wantOff == tree.leafHeadOffset || wantOff == prunedOff {
		t.Fatalf("unexpected target leaf offset %d", wantOff)
	}

	// Pin an epoch so prunedOff remains safe to inspect while we lock the head leaf.
	s.Begin()
	defer s.End()

	// Lock leafHeadOffset: any fallback to leafHeadOffset would block here.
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

	runWithTimeout := func(name string, fn func() uint64) uint64 {
		t.Helper()
		ch := make(chan uint64, 1)
		go func() {
			ch <- fn()
		}()
		select {
		case got := <-ch:
			return got
		case <-time.After(time.Second):
			unlockHead()
			t.Fatalf("%s fell back to locked leafHeadOffset instead of restarting via ART", name)
			return 0
		}
	}

	if got := runWithTimeout("resolvePredecessor", func() uint64 {
		return tree.resolvePredecessor(prunedOff, targetKey)
	}); got != wantOff {
		t.Fatalf("resolvePredecessor(prunedOff, %d) = %d, want %d", targetKey, got, wantOff)
	}

	if got := runWithTimeout("traverseRight", func() uint64 {
		return tree.traverseRight(prunedOff, targetKey)
	}); got != wantOff {
		t.Fatalf("traverseRight(prunedOff, %d) = %d, want %d", targetKey, got, wantOff)
	}

	if got := runWithTimeout("locateLeafForWrite", func() uint64 {
		return tree.locateLeafForWrite(targetKey)
	}); got != wantOff {
		t.Fatalf("locateLeafForWrite(%d) = %d, want %d", targetKey, got, wantOff)
	}
}
