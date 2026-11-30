package artb

import (
	"math"
	"sync/atomic"
	"unsafe"
)

func lowerBound64(keys *[64]uint64, count int, target uint64) int {
	idx := 0

	if keys[31] < target {
		idx += 32
	}
	if keys[idx+15] < target {
		idx += 16
	}
	if keys[idx+7] < target {
		idx += 8
	}
	if keys[idx+3] < target {
		idx += 4
	}
	if keys[idx+1] < target {
		idx += 2
	}
	if keys[idx] < target {
		idx += 1
	}

	if idx < count && keys[idx] < target {
		idx++
	}

	return idx
}

const maxScanRun = 32

func (s *Session[T]) scanForward(startKey, endKey uint64, hasUpperBound bool, yield func(vals []T) bool) {
	if hasUpperBound && startKey >= endKey {
		return
	}
	t := s.tree
	if t == nil || t.arena == nil {
		return
	}

	s.Begin()
	defer s.End()

	base := t.arena.BasePtr()
	searchKey := startKey
	var currOffset uint64
	needCursor := false
	wroteCursor := false

	if startKey == 0 {
		currOffset = t.leafHeadOffset
	} else {
		c := &s.readCursor
		if c.offset != 0 && startKey >= c.minKey && startKey <= c.maxKey {
			node := (*borderNode[T])(unsafe.Add(base, uintptr(c.offset)))
			v := atomic.LoadUint64(&node.version)
			if v == c.version && v&(lockedBit|obsoleteBit) == 0 {
				currOffset = c.offset
			}
		}
		if currOffset == 0 {
			currOffset = t.locateLeaf(searchKey)
			needCursor = true
		}
	}

	if s.scanBatch == nil {
		s.scanBatch = make([]T, scanBatchSize)
	}
	batchLen := 0
	batch := s.scanBatch
	var checks [maxScanRun]leafVersionCheck
	runLen := 0
	runStartSearchKey := searchKey

	for currOffset != 0 {
		nodePtr := (*borderNode[T])(unsafe.Add(base, uintptr(currOffset)))
		var b backoff

	retryNode:
		v1 := atomic.LoadUint64(&nodePtr.version)
		if v1&(lockedBit|obsoleteBit) != 0 {
			if v1&obsoleteBit != 0 {
				currOffset = t.locateLeaf(searchKey)
				continue
			}
			b.spin()
			goto retryNode
		}

		count := int(atomic.LoadUint32((*uint32)(unsafe.Pointer(&nodePtr.count))) & 0xFFFF)
		if count > BorderCapacity {
			b.spin()
			goto retryNode
		}

		nextOff := atomic.LoadUint64(&nodePtr.nextOffset)
		var nextKey uint64
		if nextOff != 0 {
			nextKey = (*borderNode[T])(unsafe.Add(base, uintptr(nextOff))).fenceKey
		}

		i := 0
		if searchKey > nodePtr.fenceKey && count > 0 && searchKey > nodePtr.keys[0] {
			i = lowerBound64(&nodePtr.keys, count, searchKey)
			if i > count {
				goto retryNode
			}
		}

		endIdx := count
		if hasUpperBound && (nextOff == 0 || endKey < nextKey) && count > 0 && endKey <= nodePtr.keys[count-1] {
			endIdx = lowerBound64(&nodePtr.keys, count, endKey)
			if endIdx < i || endIdx > count {
				goto retryNode
			}
		}

		// Only populate s.readCursor when the initial cursor check missed.
		if needCursor && startKey >= nodePtr.fenceKey && (nextOff == 0 || startKey < nextKey) {
			maxKey := uint64(math.MaxUint64)
			if nextOff != 0 {
				maxKey = nextKey - 1
			}
			s.readCursor = leafReadCursor{
				offset:  currOffset,
				next:    nextOff,
				version: v1,
				minKey:  nodePtr.fenceKey,
				maxKey:  maxKey,
				count:   uint16(count),
				slot:    uint16(i),
			}
			needCursor = false
			wroteCursor = true
		}

		// Record (nodePtr, v1) BEFORE copy() so both registers are dead across runtime.memmove.
		// Masking runLen eliminates the compiler bounds check on checks[].
		checks[runLen&(maxScanRun-1)] = leafVersionCheck{
			addr: uintptr(unsafe.Pointer(nodePtr)),
			v1:   v1,
		}
		runLen++

		toCopy := endIdx - i
		if toCopy > 0 {
			copy(batch[batchLen:], nodePtr.vals[i:endIdx])
			batchLen += toCopy
		}

		hitEnd := nextOff == 0 || (hasUpperBound && endKey <= nextKey)
		if nextKey > searchKey {
			searchKey = nextKey
		}
		currOffset = nextOff

		if hitEnd || batchLen > len(batch)-BorderCapacity || runLen == maxScanRun {
			if !validateLeafRun(&checks[0], runLen) {
				if wroteCursor {
					s.readCursor.offset = 0
					needCursor = true
					wroteCursor = false
				}
				searchKey = runStartSearchKey
				currOffset = t.locateLeaf(searchKey)
				batchLen = 0
				runLen = 0
				continue
			}
			wroteCursor = false
			runLen = 0
			if hitEnd {
				break
			}
			if batchLen > 0 {
				if !yield(batch[:batchLen]) {
					return
				}
				batchLen = 0
			}
			runStartSearchKey = searchKey
		}
	}

	if batchLen > 0 {
		yield(batch[:batchLen])
	}
	return
}

func (s *Session[T]) scanForwardKV(startKey, endKey uint64, hasUpperBound bool, yield func(keys []uint64, vals []T) bool) {
	if hasUpperBound && startKey >= endKey {
		return
	}
	t := s.tree
	if t == nil || t.arena == nil {
		return
	}

	s.Begin()
	defer s.End()

	base := t.arena.BasePtr()
	searchKey := startKey
	var currOffset uint64
	needCursor := false
	wroteCursor := false

	if startKey == 0 {
		currOffset = t.leafHeadOffset
	} else {
		c := &s.readCursor
		if c.offset != 0 && startKey >= c.minKey && startKey <= c.maxKey {
			node := (*borderNode[T])(unsafe.Add(base, uintptr(c.offset)))
			v := atomic.LoadUint64(&node.version)
			if v == c.version && v&(lockedBit|obsoleteBit) == 0 {
				currOffset = c.offset
			}
		}
		if currOffset == 0 {
			currOffset = t.locateLeaf(searchKey)
			needCursor = true
		}
	}

	if s.scanBatch == nil {
		s.scanBatch = make([]T, scanBatchSize)
	}
	if s.scanKeys == nil {
		s.scanKeys = make([]uint64, scanBatchSize)
	}
	batchLen := 0
	batchVals := s.scanBatch
	batchKeys := s.scanKeys
	var checks [maxScanRun]leafVersionCheck
	runLen := 0
	runStartSearchKey := searchKey

	for currOffset != 0 {
		nodePtr := (*borderNode[T])(unsafe.Add(base, uintptr(currOffset)))
		var b backoff

	retryNode:
		v1 := atomic.LoadUint64(&nodePtr.version)
		if v1&(lockedBit|obsoleteBit) != 0 {
			if v1&obsoleteBit != 0 {
				currOffset = t.locateLeaf(searchKey)
				continue
			}
			b.spin()
			goto retryNode
		}

		count := int(atomic.LoadUint32((*uint32)(unsafe.Pointer(&nodePtr.count))) & 0xFFFF)
		if count > BorderCapacity {
			b.spin()
			goto retryNode
		}

		nextOff := atomic.LoadUint64(&nodePtr.nextOffset)
		var nextKey uint64
		if nextOff != 0 {
			nextKey = (*borderNode[T])(unsafe.Add(base, uintptr(nextOff))).fenceKey
		}

		i := 0
		if searchKey > nodePtr.fenceKey && count > 0 && searchKey > nodePtr.keys[0] {
			i = lowerBound64(&nodePtr.keys, count, searchKey)
			if i > count {
				goto retryNode
			}
		}

		endIdx := count
		if hasUpperBound && (nextOff == 0 || endKey < nextKey) && count > 0 && endKey <= nodePtr.keys[count-1] {
			endIdx = lowerBound64(&nodePtr.keys, count, endKey)
			if endIdx < i || endIdx > count {
				goto retryNode
			}
		}

		if needCursor && startKey >= nodePtr.fenceKey && (nextOff == 0 || startKey < nextKey) {
			maxKey := uint64(math.MaxUint64)
			if nextOff != 0 {
				maxKey = nextKey - 1
			}
			s.readCursor = leafReadCursor{
				offset:  currOffset,
				next:    nextOff,
				version: v1,
				minKey:  nodePtr.fenceKey,
				maxKey:  maxKey,
				count:   uint16(count),
				slot:    uint16(i),
			}
			needCursor = false
			wroteCursor = true
		}

		checks[runLen&(maxScanRun-1)] = leafVersionCheck{
			addr: uintptr(unsafe.Pointer(nodePtr)),
			v1:   v1,
		}
		runLen++

		toCopy := endIdx - i
		if toCopy > 0 {
			copy(batchKeys[batchLen:], nodePtr.keys[i:endIdx])
			copy(batchVals[batchLen:], nodePtr.vals[i:endIdx])
			batchLen += toCopy
		}

		hitEnd := nextOff == 0 || (hasUpperBound && endKey <= nextKey)
		if nextKey > searchKey {
			searchKey = nextKey
		}
		currOffset = nextOff

		if hitEnd || batchLen > len(batchVals)-BorderCapacity || runLen == maxScanRun {
			if !validateLeafRun(&checks[0], runLen) {
				if wroteCursor {
					s.readCursor.offset = 0
					needCursor = true
					wroteCursor = false
				}
				searchKey = runStartSearchKey
				currOffset = t.locateLeaf(searchKey)
				batchLen = 0
				runLen = 0
				continue
			}
			wroteCursor = false
			runLen = 0
			if hitEnd {
				break
			}
			if batchLen > 0 {
				if !yield(batchKeys[:batchLen], batchVals[:batchLen]) {
					return
				}
				batchLen = 0
			}
			runStartSearchKey = searchKey
		}
	}

	if batchLen > 0 {
		yield(batchKeys[:batchLen], batchVals[:batchLen])
	}
}

// Range scans values for keys in the half-open interval [startKey, endKey) in
// ascending key order, delivering batches to yield until exhausted or yield
// returns false. The vals slice is reused across batches; callers must copy
// elements they wish to retain.
func (s *Session[T]) Range(startKey, endKey uint64, yield func(vals []T) bool) {
	s.scanForward(startKey, endKey, true, yield)
}

// GreaterThan scans values for all keys strictly greater than startKey in
// ascending key order, stopping early if yield returns false. The vals slice
// is reused across batches and must be copied if retained.
func (s *Session[T]) GreaterThan(startKey uint64, yield func(vals []T) bool) {
	if startKey == math.MaxUint64 {
		return
	}
	s.scanForward(startKey+1, 0, false, yield)
}

// LessThan scans values for all keys strictly less than endKey in ascending
// key order, stopping early if yield returns false. The vals slice is reused
// across batches and must be copied if retained.
func (s *Session[T]) LessThan(endKey uint64, yield func(vals []T) bool) {
	if endKey == 0 {
		return
	}
	s.scanForward(0, endKey, true, yield)
}

// RangeKV scans key-value pairs in the half-open interval [startKey, endKey)
// in ascending key order, stopping early if yield returns false. Both keys and
// vals are reused across batches and must be copied if retained.
func (s *Session[T]) RangeKV(startKey, endKey uint64, yield func(keys []uint64, vals []T) bool) {
	s.scanForwardKV(startKey, endKey, true, yield)
}

// GreaterThanKV scans key-value pairs for all keys strictly greater than
// startKey in ascending key order, stopping early if yield returns false. Both
// keys and vals are reused across batches and must be copied if retained.
func (s *Session[T]) GreaterThanKV(startKey uint64, yield func(keys []uint64, vals []T) bool) {
	if startKey == math.MaxUint64 {
		return
	}
	s.scanForwardKV(startKey+1, 0, false, yield)
}

// LessThanKV scans key-value pairs for all keys strictly less than endKey in
// ascending key order, stopping early if yield returns false. Both keys and
// vals are reused across batches and must be copied if retained.
func (s *Session[T]) LessThanKV(endKey uint64, yield func(keys []uint64, vals []T) bool) {
	if endKey == 0 {
		return
	}
	s.scanForwardKV(0, endKey, true, yield)
}
