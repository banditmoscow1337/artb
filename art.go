package artb

import (
	"errors"
	"math"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/banditmoscow1337/arena"
)

// New creates an AdaptiveRadixTree backed by the given off-heap arena.
//
// For workloads with delete/insert churn, either initialize the arena with
// arena.WithNonMoving() and call a.Trim() periodically after PruneEmptyLeaves
// or CompactLeaves, or—when using default compacting regions—call
// Session.Compact() periodically to evacuate sparse regions and reclaim memory.
func New[T any](a *arena.Arena) (*AdaptiveRadixTree[T], error) {
	if a == nil {
		return nil, errors.New("artb: nil arena")
	}
	t := &AdaptiveRadixTree[T]{arena: a}
	t.hebr.start()

	t.sessionPool.New = func() any {
		return &Session[T]{
			tree: t,
		}
	}

	off, err := t.arena.AllocDense(uint64(unsafe.Sizeof(borderNode[T]{})))
	if err != nil {
		return nil, err
	}
	node := (*borderNode[T])(t.arena.GetPtr(off))
	atomic.StoreUint64(&node.version, 0)
	node.nextOffset = 0
	node.prevOffset = 0
	node.count = 0
	node.fenceKey = 0

	for i := range node.keys {
		node.keys[i] = math.MaxUint64
	}

	t.leafHeadOffset = off
	return t, nil
}

// Close releases all ART and borderNode allocations owned by the tree back to
// its backing arena and reclaims any queued HEBR nodes. Callers must ensure all
// sessions are closed before calling Close. Close does not close the arena
// itself and is safe to call more than once.
func (t *AdaptiveRadixTree[T]) Close() {
	if t == nil || t.arena == nil {
		return
	}
	t.pruneMu.Lock()
	defer t.pruneMu.Unlock()

	root := t.rootOffset.Swap(0)
	if root != 0 {
		t.freeARTSubtree(root)
	}
	for off := t.leafHeadOffset; off != 0; {
		node := (*borderNode[T])(t.arena.GetPtr(off))
		next := atomic.LoadUint64(&node.nextOffset)
		t.arena.Free(off)
		off = next
	}
	t.leafHeadOffset = 0
	for i := range t.sizeShards {
		t.sizeShards[i].val.Store(0)
	}
	t.Reclaim()
}

func (t *AdaptiveRadixTree[T]) freeARTSubtree(off uint64) {
	if off == 0 || isLeafOffset(off) {
		return
	}
	n := (*artNode)(t.arena.GetPtr(off))
	switch n.nodeType {
	case type4:
		n4 := (*node4)(unsafe.Pointer(n))
		for i := uint16(0); i < n.numEdges; i++ {
			t.freeARTSubtree(n4.children[i])
		}
	case type16:
		n16 := (*node16)(unsafe.Pointer(n))
		for i := uint16(0); i < n.numEdges; i++ {
			t.freeARTSubtree(n16.children[i])
		}
	case type48:
		n48 := (*node48)(unsafe.Pointer(n))
		for _, pos := range n48.keys {
			if pos > 0 && pos <= 48 {
				t.freeARTSubtree(n48.children[pos-1])
			}
		}
	case type256:
		n256 := (*node256)(unsafe.Pointer(n))
		for _, ch := range n256.children {
			if ch != 0 {
				t.freeARTSubtree(ch)
			}
		}
	}
	t.arena.Free(off)
}

// NewSession acquires a pooled [Session] bound to t and registers an HEBR
// reader handle for the calling goroutine. Callers must call [Session.Close]
// when the session is no longer needed.
func (t *AdaptiveRadixTree[T]) NewSession() *Session[T] {
	s := t.sessionPool.Get().(*Session[T])
	if s.handle == nil {
		s.handle = t.hebr.acquireHandle()
		s.sizeShard = &t.sizeShards[getShardIdx(uint64(uintptr(unsafe.Pointer(s.handle))))]
	}
	return s
}

// getRootOffset returns the current arena byte offset of the ART root node,
// or 0 if no inner index node has been created yet. Intended for diagnostics
// and low-level relocation helpers.
func (t *AdaptiveRadixTree[T]) getRootOffset() uint64 {
	return t.rootOffset.Load()
}

// Size returns the number of entries currently stored in the tree by summing
// internal sharded counters. Under concurrent writes the result is an
// instantaneous approximation clamped to at least 0.
func (t *AdaptiveRadixTree[T]) Size() int64 {
	var total int64
	for i := range t.sizeShards {
		total += t.sizeShards[i].val.Load()
	}
	if total < 0 {
		return 0
	}
	return total
}

// Get looks up a numeric key by encoding it with [ToComparableUint64] and
// delegating to [Session.Get].
func Get[T any, K Numeric](s *Session[T], key K) (T, bool) {
	return s.Get(ToComparableUint64(key))
}

// ReplaceOrInsert inserts or updates a numeric key by encoding it with
// [ToComparableUint64] and delegating to [Session.ReplaceOrInsert].
func ReplaceOrInsert[T any, K Numeric](s *Session[T], key K, val T) {
	s.ReplaceOrInsert(ToComparableUint64(key), val)
}

// Delete removes a numeric key by encoding it with [ToComparableUint64] and
// delegating to [Session.Delete].
func Delete[T any, K Numeric](s *Session[T], key K) bool {
	return s.Delete(ToComparableUint64(key))
}

// SetStallThreshold sets the duration an HEBR reader may stay pinned at an
// older epoch before reclamation reports a stall. Defaults to 5s; a
// non-positive duration disables stall reporting.
func (t *AdaptiveRadixTree[T]) SetStallThreshold(threshold time.Duration) {
	t.hebr.reclaimMu.Lock()
	t.hebr.stallThreshold = threshold
	t.hebr.reclaimMu.Unlock()
}

// SetStallCallback registers an optional callback invoked when HEBR
// reclamation detects a session pinned longer than the stall threshold.
func (t *AdaptiveRadixTree[T]) SetStallCallback(fn func(epoch uint64, duration time.Duration)) {
	t.hebr.reclaimMu.Lock()
	t.hebr.onStall = fn
	t.hebr.reclaimMu.Unlock()
}

// StallCount returns the cumulative number of HEBR stall events detected
// since the tree was created.
func (t *AdaptiveRadixTree[T]) StallCount() uint64 {
	return t.hebr.stallCount.Load()
}

// Reclaim forces epoch advancement and frees retired nodes back to the arena
// even when fewer than 256 nodes are queued. It stops early if a concurrent
// session is still pinned at an older epoch.
func (t *AdaptiveRadixTree[T]) Reclaim() {
	for i := 0; i < epochCount; i++ {
		if !t.hebr.reclaim(t, true) {
			break
		}
	}
}
