package artb

import "time"

const (
	epochCount = 3
	hebrShards = 16

	handleUnpinned int64 = -1
	handleFree     int64 = -2
)

func (e *hebrManager[T]) start() {
	e.stallThreshold = 5 * time.Second
}

//go:fix inline
func getShardIdx(val uint64) uint64 {
	return (val * 11400714819323198485) >> 60
}

func (e *hebrManager[T]) retireNodeBatch(nodeType uint8, offsets []uint64) {
	if len(offsets) == 0 {
		return
	}
	shard := &e.shards[getShardIdx(uint64(offsets[0]))]
	shard.mu.Lock()
	ep := e.globalEpoch.Load() % epochCount
	shard.retiredNodes[ep][nodeType] = append(shard.retiredNodes[ep][nodeType], offsets...)
	e.garbageCount.Add(int64(len(offsets)))
	shard.mu.Unlock()
}

func (e *hebrManager[T]) acquireHandle() *hebrHandle {
	if v := e.handlePool.Get(); v != nil {
		h := v.(*hebrHandle)
		h.activeEpoch.Store(handleUnpinned)
		h.stallEpoch.Store(handleUnpinned)
		return h
	}

	// If sync.Pool was purged by GC, reclaim an idle handle already in headHandle.
	for h := e.headHandle.Load(); h != nil; h = h.next {
		if h.activeEpoch.Load() == handleFree &&
			h.activeEpoch.CompareAndSwap(handleFree, handleUnpinned) {
			h.stallEpoch.Store(handleUnpinned)
			return h
		}
	}

	// No free handle exists; allocate and link a new one into headHandle once.
	h := &hebrHandle{}
	h.activeEpoch.Store(handleUnpinned)
	h.stallEpoch.Store(handleUnpinned)
	for {
		head := e.headHandle.Load()
		h.next = head
		if e.headHandle.CompareAndSwap(head, h) {
			return h
		}
	}
}

func (e *hebrManager[T]) releaseHandle(h *hebrHandle) {
	if h == nil {
		return
	}
	h.stallEpoch.Store(handleUnpinned)
	h.activeEpoch.Store(handleFree)
	e.handlePool.Put(h)
}

//go:nosplit
func (e *hebrManager[T]) pin(h *hebrHandle) uint64 {
	for {
		ep := e.globalEpoch.Load()
		h.activeEpoch.Store(int64(ep))
		if e.globalEpoch.Load() == ep {
			return ep
		}
		h.activeEpoch.Store(handleUnpinned)
	}
}

//go:nosplit
func (e *hebrManager[T]) unpin(h *hebrHandle) {
	h.activeEpoch.Store(handleUnpinned)
}

func (e *hebrManager[T]) tryReclaim(tree *AdaptiveRadixTree[T]) {
	e.reclaim(tree, false)
}

func (e *hebrManager[T]) reclaim(tree *AdaptiveRadixTree[T], force bool) bool {
	if force {
		if e.garbageCount.Load() == 0 {
			return false
		}
		e.reclaimMu.Lock()
		if e.garbageCount.Load() == 0 {
			e.reclaimMu.Unlock()
			return false
		}
	} else {
		if e.garbageCount.Load() < 256 || !e.reclaimMu.TryLock() {
			return false
		}
		if e.garbageCount.Load() < 256 {
			e.reclaimMu.Unlock()
			return false
		}
	}

	ep := e.globalEpoch.Load()

	for h := e.headHandle.Load(); h != nil; h = h.next {
		active := h.activeEpoch.Load()
		if active >= 0 && active != int64(ep) {
			now := time.Now().UnixNano()
			if h.stallEpoch.Load() != active {
				h.stallEpoch.Store(active)
				h.stallSince = now
			} else if e.stallThreshold > 0 {
				if elapsed := now - h.stallSince; elapsed > int64(e.stallThreshold) {
					e.stallCount.Add(1)
					cb := e.onStall
					e.reclaimMu.Unlock()
					if cb != nil {
						cb(uint64(active), time.Duration(elapsed))
					}
					return false
				}
			}
			e.reclaimMu.Unlock()
			return false
		}
		if h.stallEpoch.Load() != handleUnpinned {
			h.stallEpoch.Store(handleUnpinned)
		}
	}

	prev := (ep + epochCount - 1) % epochCount
	e.globalEpoch.Store(ep + 1)
	var freed int64
	for i := range e.shards {
		shard := &e.shards[i]
		shard.mu.Lock()
		for kind := uint8(0); kind < 5; kind++ {
			buf := shard.retiredNodes[prev][kind]
			if len(buf) > 0 {
				freed += int64(len(buf))
				shard.retiredNodes[prev][kind] = e.reclaimBufs[i][kind][:0]
				e.reclaimBufs[i][kind] = buf
			}
		}
		shard.mu.Unlock()
	}
	e.garbageCount.Add(-freed)

	for i := range e.reclaimBufs {
		for kind := uint8(0); kind < 5; kind++ {
			buf := e.reclaimBufs[i][kind]
			for _, offset := range buf {
				tree.arena.Free(offset)
			}
			e.reclaimBufs[i][kind] = buf[:0]
		}
	}
	e.reclaimMu.Unlock()
	return true
}
