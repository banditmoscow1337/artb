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

func reverseCopySlice[T any](dst, src []T) {
	n := len(src)
	if n == 0 {
		return
	}
	var zero T
	if unsafe.Sizeof(zero) == 8 {
		reverseCopy8(unsafe.Pointer(&dst[0]), unsafe.Pointer(&src[0]), n)
		return
	}
	_ = dst[n-1]
	i, j := 0, n-1
	for i+3 < n {
		dst[i] = src[j]
		dst[i+1] = src[j-1]
		dst[i+2] = src[j-2]
		dst[i+3] = src[j-3]
		i += 4
		j -= 4
	}
	for i < n {
		dst[i] = src[j]
		i++
		j--
	}
}

func (s *Session[T]) scanBackward(loKey, hiInclusive uint64, yield func(vals []T) bool) {
	if loKey > hiInclusive {
		return
	}
	t := s.tree
	if t == nil || t.arena == nil || t.leafHeadOffset == 0 {
		return
	}

	s.Begin()
	defer s.End()

	base := t.arena.BasePtr()
	searchKey := hiInclusive
	var currOffset uint64
	needCursor := false
	wroteCursor := false

	c := &s.readCursor
	if c.offset != 0 && searchKey >= c.minKey && searchKey <= c.maxKey {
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

	if s.scanBatch == nil {
		s.scanBatch = make([]T, scanBatchSize)
	}
	batchLen := 0
	batch := s.scanBatch
	var checks [maxScanRun]leafVersionCheck
	runLen := 0
	runStartSearchKey := searchKey
	var expectedNextOff uint64

	for currOffset != 0 {
		nodePtr := (*borderNode[T])(unsafe.Add(base, uintptr(currOffset)))
		var b backoff

	retryNode:
		v1 := atomic.LoadUint64(&nodePtr.version)
		if v1&(lockedBit|obsoleteBit) != 0 {
			if v1&obsoleteBit != 0 {
				if wroteCursor {
					s.readCursor.offset = 0
					needCursor = true
					wroteCursor = false
				}
				searchKey = runStartSearchKey
				currOffset = t.locateLeaf(searchKey)
				expectedNextOff = 0
				batchLen = 0
				runLen = 0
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

		fence := nodePtr.fenceKey
		if fence > searchKey {
			if wroteCursor {
				s.readCursor.offset = 0
				needCursor = true
				wroteCursor = false
			}
			searchKey = runStartSearchKey
			currOffset = t.locateLeaf(searchKey)
			expectedNextOff = 0
			batchLen = 0
			runLen = 0
			continue
		}

		nextOff := atomic.LoadUint64(&nodePtr.nextOffset)
		var nextKey uint64
		interiorLink := expectedNextOff != 0 && nextOff == expectedNextOff
		if !interiorLink && nextOff != 0 {
			nextKey = (*borderNode[T])(unsafe.Add(base, uintptr(nextOff))).fenceKey
			if searchKey >= nextKey {
				if wroteCursor {
					s.readCursor.offset = 0
					needCursor = true
					wroteCursor = false
				}
				searchKey = runStartSearchKey
				currOffset = t.locateLeaf(searchKey)
				expectedNextOff = 0
				batchLen = 0
				runLen = 0
				continue
			}
		}

		prevOff := atomic.LoadUint64(&nodePtr.prevOffset)

		endIdx := count
		if !interiorLink && count > 0 && searchKey < nodePtr.keys[count-1] {
			endIdx = lowerBound64(&nodePtr.keys, count, searchKey+1)
			if endIdx > count {
				goto retryNode
			}
		}

		startIdx := 0
		if loKey > fence && endIdx > 0 && loKey > nodePtr.keys[0] {
			startIdx = lowerBound64(&nodePtr.keys, count, loKey)
			if startIdx > endIdx || startIdx > count {
				goto retryNode
			}
		}

		if needCursor && hiInclusive >= fence && (nextOff == 0 || hiInclusive < nextKey) {
			maxKey := uint64(math.MaxUint64)
			if nextOff != 0 {
				maxKey = nextKey - 1
			}
			s.readCursor = leafReadCursor{
				offset:  currOffset,
				next:    nextOff,
				version: v1,
				minKey:  fence,
				maxKey:  maxKey,
				count:   uint16(count),
				slot:    uint16(endIdx),
			}
			needCursor = false
			wroteCursor = true
		}

		checks[runLen&(maxScanRun-1)] = leafVersionCheck{
			addr: uintptr(unsafe.Pointer(nodePtr)),
			v1:   v1,
		}
		runLen++

		toCopy := endIdx - startIdx
		if toCopy > 0 {
			reverseCopySlice(batch[batchLen:batchLen+toCopy], nodePtr.vals[startIdx:endIdx])
			batchLen += toCopy
		}

		hitEnd := prevOff == 0 || loKey >= fence
		if !hitEnd {
			searchKey = fence - 1
		}
		expectedNextOff = currOffset
		currOffset = prevOff

		if hitEnd || batchLen > len(batch)-BorderCapacity || runLen == maxScanRun {
			if !validateLeafRun(&checks[0], runLen) {
				if wroteCursor {
					s.readCursor.offset = 0
					needCursor = true
					wroteCursor = false
				}
				searchKey = runStartSearchKey
				currOffset = t.locateLeaf(searchKey)
				expectedNextOff = 0
				batchLen = 0
				runLen = 0
				continue
			}
			wroteCursor = false
			runLen = 0
			expectedNextOff = 0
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
}

func (s *Session[T]) scanBackwardKV(loKey, hiInclusive uint64, yield func(keys []uint64, vals []T) bool) {
	if loKey > hiInclusive {
		return
	}
	t := s.tree
	if t == nil || t.arena == nil || t.leafHeadOffset == 0 {
		return
	}

	s.Begin()
	defer s.End()

	base := t.arena.BasePtr()
	searchKey := hiInclusive
	var currOffset uint64
	needCursor := false
	wroteCursor := false

	c := &s.readCursor
	if c.offset != 0 && searchKey >= c.minKey && searchKey <= c.maxKey {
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
	var expectedNextOff uint64

	for currOffset != 0 {
		nodePtr := (*borderNode[T])(unsafe.Add(base, uintptr(currOffset)))
		var b backoff

	retryNode:
		v1 := atomic.LoadUint64(&nodePtr.version)
		if v1&(lockedBit|obsoleteBit) != 0 {
			if v1&obsoleteBit != 0 {
				if wroteCursor {
					s.readCursor.offset = 0
					needCursor = true
					wroteCursor = false
				}
				searchKey = runStartSearchKey
				currOffset = t.locateLeaf(searchKey)
				expectedNextOff = 0
				batchLen = 0
				runLen = 0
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

		fence := nodePtr.fenceKey
		if fence > searchKey {
			if wroteCursor {
				s.readCursor.offset = 0
				needCursor = true
				wroteCursor = false
			}
			searchKey = runStartSearchKey
			currOffset = t.locateLeaf(searchKey)
			expectedNextOff = 0
			batchLen = 0
			runLen = 0
			continue
		}

		nextOff := atomic.LoadUint64(&nodePtr.nextOffset)
		var nextKey uint64
		interiorLink := expectedNextOff != 0 && nextOff == expectedNextOff
		if !interiorLink && nextOff != 0 {
			nextKey = (*borderNode[T])(unsafe.Add(base, uintptr(nextOff))).fenceKey
			if searchKey >= nextKey {
				if wroteCursor {
					s.readCursor.offset = 0
					needCursor = true
					wroteCursor = false
				}
				searchKey = runStartSearchKey
				currOffset = t.locateLeaf(searchKey)
				expectedNextOff = 0
				batchLen = 0
				runLen = 0
				continue
			}
		}

		prevOff := atomic.LoadUint64(&nodePtr.prevOffset)

		endIdx := count
		if !interiorLink && count > 0 && searchKey < nodePtr.keys[count-1] {
			endIdx = lowerBound64(&nodePtr.keys, count, searchKey+1)
			if endIdx > count {
				goto retryNode
			}
		}

		startIdx := 0
		if loKey > fence && endIdx > 0 && loKey > nodePtr.keys[0] {
			startIdx = lowerBound64(&nodePtr.keys, count, loKey)
			if startIdx > endIdx || startIdx > count {
				goto retryNode
			}
		}

		if needCursor && hiInclusive >= fence && (nextOff == 0 || hiInclusive < nextKey) {
			maxKey := uint64(math.MaxUint64)
			if nextOff != 0 {
				maxKey = nextKey - 1
			}
			s.readCursor = leafReadCursor{
				offset:  currOffset,
				next:    nextOff,
				version: v1,
				minKey:  fence,
				maxKey:  maxKey,
				count:   uint16(count),
				slot:    uint16(endIdx),
			}
			needCursor = false
			wroteCursor = true
		}

		checks[runLen&(maxScanRun-1)] = leafVersionCheck{
			addr: uintptr(unsafe.Pointer(nodePtr)),
			v1:   v1,
		}
		runLen++

		toCopy := endIdx - startIdx
		if toCopy > 0 {
			reverseCopy8(unsafe.Pointer(&batchKeys[batchLen]), unsafe.Pointer(&nodePtr.keys[startIdx]), toCopy)
			reverseCopySlice(batchVals[batchLen:batchLen+toCopy], nodePtr.vals[startIdx:endIdx])
			batchLen += toCopy
		}

		hitEnd := prevOff == 0 || loKey >= fence
		if !hitEnd {
			searchKey = fence - 1
		}
		expectedNextOff = currOffset
		currOffset = prevOff

		if hitEnd || batchLen > len(batchVals)-BorderCapacity || runLen == maxScanRun {
			if !validateLeafRun(&checks[0], runLen) {
				if wroteCursor {
					s.readCursor.offset = 0
					needCursor = true
					wroteCursor = false
				}
				searchKey = runStartSearchKey
				currOffset = t.locateLeaf(searchKey)
				expectedNextOff = 0
				batchLen = 0
				runLen = 0
				continue
			}
			wroteCursor = false
			runLen = 0
			expectedNextOff = 0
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

// RangeDesc scans values for keys in the half-open interval [startKey, endKey)
// in descending key order, delivering non-empty batches to yield until
// exhausted or yield returns false. It is a no-op if startKey >= endKey.
//
// RangeDesc traverses border leaves backward via their doubly linked pointers
// under batched OLC validation, and is safe to call both standalone and inside
// a [Session.Begin] / [Session.End] batch. The vals slice is reused across
// batches; callers must copy elements they wish to retain. See also
// [Session.Range] and [Session.RangeDescKV].
func (s *Session[T]) RangeDesc(startKey, endKey uint64, yield func(vals []T) bool) {
	if startKey >= endKey {
		return
	}
	s.scanBackward(startKey, endKey-1, yield)
}

// GreaterThanDesc scans values for all keys strictly greater than startKey
// (including math.MaxUint64) in descending key order, stopping early if yield
// returns false. It is a no-op if startKey == math.MaxUint64.
//
// The vals slice is reused across batches and must be copied if retained. See
// also [Session.GreaterThan] and [Session.GreaterThanDescKV].
func (s *Session[T]) GreaterThanDesc(startKey uint64, yield func(vals []T) bool) {
	if startKey == math.MaxUint64 {
		return
	}
	s.scanBackward(startKey+1, math.MaxUint64, yield)
}

// LessThanDesc scans values for all keys strictly less than endKey in
// descending key order, stopping early if yield returns false. It is a no-op
// if endKey == 0.
//
// The vals slice is reused across batches and must be copied if retained. See
// also [Session.LessThan] and [Session.LessThanDescKV].
func (s *Session[T]) LessThanDesc(endKey uint64, yield func(vals []T) bool) {
	if endKey == 0 {
		return
	}
	s.scanBackward(0, endKey-1, yield)
}

// RangeDescKV scans key-value pairs in the half-open interval [startKey, endKey)
// in descending key order, stopping early if yield returns false. It is a no-op
// if startKey >= endKey.
//
// Both keys and vals are reused across batches and must be copied if retained.
// See also [Session.RangeKV] and [Session.RangeDesc].
func (s *Session[T]) RangeDescKV(startKey, endKey uint64, yield func(keys []uint64, vals []T) bool) {
	if startKey >= endKey {
		return
	}
	s.scanBackwardKV(startKey, endKey-1, yield)
}

// GreaterThanDescKV scans key-value pairs for all keys strictly greater than
// startKey (including math.MaxUint64) in descending key order, stopping early
// if yield returns false. It is a no-op if startKey == math.MaxUint64.
//
// Both keys and vals are reused across batches and must be copied if retained.
// See also [Session.GreaterThanKV] and [Session.GreaterThanDesc].
func (s *Session[T]) GreaterThanDescKV(startKey uint64, yield func(keys []uint64, vals []T) bool) {
	if startKey == math.MaxUint64 {
		return
	}
	s.scanBackwardKV(startKey+1, math.MaxUint64, yield)
}

// LessThanDescKV scans key-value pairs for all keys strictly less than endKey
// in descending key order, stopping early if yield returns false. It is a no-op
// if endKey == 0.
//
// Both keys and vals are reused across batches and must be copied if retained.
// See also [Session.LessThanKV] and [Session.LessThanDesc].
func (s *Session[T]) LessThanDescKV(endKey uint64, yield func(keys []uint64, vals []T) bool) {
	if endKey == 0 {
		return
	}
	s.scanBackwardKV(0, endKey-1, yield)
}

// Min returns the smallest key currently stored in the tree together with its
// value and true, or (0, zero, false) if the tree is empty or closed.
//
// Min walks forward from the head border leaf under OLC validation, skipping
// any unpruned empty leading leaves, and is safe to call standalone or inside
// a [Session.Begin] / [Session.End] batch. See also [Session.Max].
func (s *Session[T]) Min() (uint64, T, bool) {
	var zero T
	t := s.tree
	if t == nil || t.arena == nil || t.leafHeadOffset == 0 {
		return 0, zero, false
	}

	s.Begin()
	defer s.End()

	base := t.arena.BasePtr()
	currOffset := t.leafHeadOffset

	for currOffset != 0 {
		node := (*borderNode[T])(unsafe.Add(base, uintptr(currOffset)))
		var b backoff

	retryNode:
		v1 := atomic.LoadUint64(&node.version)
		if v1&(lockedBit|obsoleteBit) != 0 {
			if v1&obsoleteBit != 0 {
				currOffset = t.leafHeadOffset
				continue
			}
			b.spin()
			goto retryNode
		}

		count := int(atomic.LoadUint32((*uint32)(unsafe.Pointer(&node.count))) & 0xFFFF)
		if count > BorderCapacity {
			b.spin()
			goto retryNode
		}

		if count > 0 {
			key := node.keys[0]
			val := node.vals[0]
			if !node.checkVersion(v1) {
				goto retryNode
			}
			return key, val, true
		}

		nextOff := atomic.LoadUint64(&node.nextOffset)
		if !node.checkVersion(v1) {
			goto retryNode
		}
		currOffset = nextOff
	}

	return 0, zero, false
}

// Max returns the largest key currently stored in the tree together with its
// value and true, or (0, zero, false) if the tree is empty or closed.
//
// Max reuses the session's cached rightmost leaf cursor when valid, otherwise
// routes to the rightmost leaf via the ART index and walks backward over any
// unpruned empty trailing leaves under OLC validation. It is safe to call
// standalone or inside a [Session.Begin] / [Session.End] batch. See also
// [Session.Min].
func (s *Session[T]) Max() (uint64, T, bool) {
	var zero T
	t := s.tree
	if t == nil || t.arena == nil || t.leafHeadOffset == 0 {
		return 0, zero, false
	}

	s.Begin()
	defer s.End()

	base := t.arena.BasePtr()

	c := &s.readCursor
	if c.offset != 0 && c.maxKey == math.MaxUint64 && c.count > 0 {
		node := (*borderNode[T])(unsafe.Add(base, uintptr(c.offset)))
		v := atomic.LoadUint64(&node.version)
		if v == c.version && v&(lockedBit|obsoleteBit) == 0 {
			idx := int(c.count) - 1
			key := node.keys[idx]
			val := node.vals[idx]
			if node.checkVersion(v) {
				return key, val, true
			}
		}
	}

	currOffset := t.locateLeaf(math.MaxUint64)
	steppedLeft := false

	for currOffset != 0 {
		node := (*borderNode[T])(unsafe.Add(base, uintptr(currOffset)))
		var b backoff

	retryNode:
		v1 := atomic.LoadUint64(&node.version)
		if v1&(lockedBit|obsoleteBit) != 0 {
			if v1&obsoleteBit != 0 {
				currOffset = t.locateLeaf(math.MaxUint64)
				steppedLeft = false
				continue
			}
			b.spin()
			goto retryNode
		}

		nextOff := atomic.LoadUint64(&node.nextOffset)
		if !steppedLeft && nextOff != 0 {
			if !node.checkVersion(v1) {
				goto retryNode
			}
			currOffset = nextOff
			continue
		}

		count := int(atomic.LoadUint32((*uint32)(unsafe.Pointer(&node.count))) & 0xFFFF)
		if count > BorderCapacity {
			b.spin()
			goto retryNode
		}

		if count > 0 {
			key := node.keys[count-1]
			val := node.vals[count-1]
			fence := node.fenceKey
			if !node.checkVersion(v1) {
				goto retryNode
			}
			if nextOff == 0 {
				s.readCursor = leafReadCursor{
					offset:  currOffset,
					next:    0,
					version: v1,
					minKey:  fence,
					maxKey:  math.MaxUint64,
					count:   uint16(count),
					slot:    uint16(count - 1),
				}
			}
			return key, val, true
		}

		prevOff := atomic.LoadUint64(&node.prevOffset)
		if !node.checkVersion(v1) {
			goto retryNode
		}
		steppedLeft = true
		currOffset = prevOff
	}

	return 0, zero, false
}
