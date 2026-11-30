package artb

import (
	"math"
	"sync/atomic"
	"unsafe"
)

// Get looks up key in the tree and returns its value and true if found, or
// the zero value of T and false otherwise. For hot lookup loops, prefer
// [Session.GetPinned] inside a [Session.Begin] / [Session.End] batch.
func (s *Session[T]) Get(key uint64) (T, bool) {
	s.Begin()
	defer s.End()
	return s.getPinned(key)
}

// GetPinned looks up key inside a caller-managed Begin/End batch. It avoids
// pinning and unpinning the reclamation epoch for every lookup. The batch is
// not a snapshot: concurrent writes can become visible between calls.
// GetPinned panics if the session is not pinned.
func (s *Session[T]) GetPinned(key uint64) (T, bool) {
	if s.pinDepth == 0 {
		panic("artb: GetPinned requires Begin/End")
	}
	return s.getPinned(key)
}

func (s *Session[T]) getPinned(numKey uint64) (T, bool) {
	var off uint64
	c := &s.readCursor

	if s.pinDepth != 0 && c.offset != 0 {
		if numKey >= c.minKey && numKey <= c.maxKey {
			off = c.offset
			node := (*borderNode[T])(s.tree.arena.GetPtr(off))
			v := atomic.LoadUint64(&node.version)
			if v == c.version && v&(lockedBit|obsoleteBit) == 0 {
				count, idx := int(c.count), int(c.slot)

				if count == 0 {
					idx = 0
				} else if idx+1 < count && node.keys[idx+1] == numKey {
					idx++
				} else if idx >= count || node.keys[idx] != numKey {
					idx = lowerBound64(&node.keys, count, numKey)
				}
				var value T
				found := idx < count && node.keys[idx] == numKey
				if found {
					value = node.vals[idx]
				}
				if node.checkVersion(v) {
					c.slot = uint16(idx)
					return value, found
				}
			}
		} else if numKey > c.maxKey && numKey-c.maxKey == 1 {
			off = c.next
		}
	}
	return s.getLeafPinned(numKey, off)
}

func (s *Session[T]) getLeafPinned(numKey uint64, currOffset uint64) (T, bool) {
	t := s.tree
	var zero T

restart:
	if currOffset == 0 {
		currOffset = t.routeToBorderNode(numKey)
		if currOffset == 0 {
			currOffset = t.leafHeadOffset
		}
	}
	for currOffset != 0 {
		node := (*borderNode[T])(t.arena.GetPtr(currOffset))
		var b backoff

	retryNode:
		v1 := atomic.LoadUint64(&node.version)
		if v1&(lockedBit|obsoleteBit) != 0 {
			if v1&obsoleteBit != 0 {
				currOffset = 0
				goto restart
			}
			b.spin()
			goto retryNode
		}

		minKey := node.fenceKey
		if numKey < minKey {
			prev := atomic.LoadUint64(&node.prevOffset)
			if !node.checkVersion(v1) {
				goto retryNode
			}
			currOffset = prev
			if currOffset == 0 {
				currOffset = t.leafHeadOffset
			}
			continue
		}

		count := int(atomic.LoadUint32((*uint32)(unsafe.Pointer(&node.count))) & 0xFFFF)
		if count > BorderCapacity {
			goto retryNode
		}
		idx := 0
		var value T
		found := false
		if count > 0 {
			idx = lowerBound64(&node.keys, count, numKey)
			found = idx < count && node.keys[idx] == numKey
			if found {
				value = node.vals[idx]
			}
		}
		nextOff := atomic.LoadUint64(&node.nextOffset)
		var maxKey uint64
		if nextOff == 0 {
			maxKey = math.MaxUint64
		} else if idx >= count {
			nextFence := (*borderNode[T])(t.arena.GetPtr(nextOff)).fenceKey
			if numKey >= nextFence {
				if !node.checkVersion(v1) {
					goto retryNode
				}
				currOffset = nextOff
				continue
			}
			// The validated next link bounds this leaf's whole gap, even
			// when its last live key is far below the next fence after pruning.
			maxKey = nextFence - 1
		} else {
			maxKey = node.keys[count-1]
		}
		if !node.checkVersion(v1) {
			goto retryNode
		}
		if s.pinDepth != 0 {
			s.readCursor = leafReadCursor{
				offset: currOffset, next: nextOff, version: v1,
				minKey: minKey, maxKey: maxKey,
				count: uint16(count), slot: uint16(idx),
			}
		}
		return value, found
	}

	return zero, false
}
