package artb

import (
	"math"
	"math/bits"
	"sync/atomic"
)

// ReplaceOrInsert inserts numKey with val, or overwrites the existing value
// if numKey is already present.
func (s *Session[T]) ReplaceOrInsert(numKey uint64, val T) {
	s.Begin()
	defer s.End()
	s.ReplaceOrInsertPinned(numKey, val)
}

// ReplaceOrInsertPinned inserts or updates numKey inside a caller-managed
// [Session.Begin] / [Session.End] batch, amortizing epoch pin overhead.
// ReplaceOrInsertPinned panics if the session is not pinned.
func (s *Session[T]) ReplaceOrInsertPinned(numKey uint64, val T) {
	if s.pinDepth == 0 {
		panic("artb: ReplaceOrInsertPinned requires Begin/End")
	}
	t := s.tree
	off := s.lastLeafOffset
	if off == 0 || numKey < s.lastMinKey || numKey > s.lastMaxKey {
		off = t.locateLeafForWrite(numKey)
	}
	s.insertIntoBorder(off, numKey, val)
	s.opCount++
	if s.opCount&0x3F == 0 {
		t.hebr.tryReclaim(t)
	}
}

// Delete removes key from the tree and reports whether the key was present.
func (s *Session[T]) Delete(key uint64) bool {
	t := s.tree
	s.Begin()
	deleted := s.DeletePinned(key)
	s.End()
	t.hebr.tryReclaim(t)
	return deleted
}

// DeletePinned removes key inside a caller-managed Begin/End batch.
// DeletePinned panics if the session is not pinned.
func (s *Session[T]) DeletePinned(key uint64) bool {
	if s.pinDepth == 0 {
		panic("artb: DeletePinned requires Begin/End")
	}
	t := s.tree
	off := t.locateLeaf(key)
	for off != 0 {
		node := (*borderNode[T])(t.arena.GetPtr(off))
		if !node.lock() {
			off = t.locateLeaf(key)
			continue
		}
		if key < node.fenceKey {
			node.unlock()
			off = t.locateLeaf(key)
			continue
		}
		next := atomic.LoadUint64(&node.nextOffset)
		if next != 0 && key >= (*borderNode[T])(t.arena.GetPtr(next)).fenceKey {
			node.unlock()
			off = next
			continue
		}
		count := int(node.count)
		idx := lowerBound64(&node.keys, count, key)
		if idx >= count || node.keys[idx] != key {
			node.unlock()
			return false
		}
		if idx < count-1 {
			copy(node.keys[idx:], node.keys[idx+1:count])
			copy(node.vals[idx:], node.vals[idx+1:count])
		}
		var zero T
		node.vals[count-1] = zero
		node.keys[count-1] = math.MaxUint64
		node.count--
		remaining := node.count
		if remaining == 0 && off != t.leafHeadOffset {
			t.enqueueCompactLeaf(off)
		}
		s.sizeShard.val.Add(-1)
		node.unlock()
		return true
	}
	return false
}

func (s *Session[T]) insertIntoBorder(off uint64, key uint64, val T) {
	t := s.tree
	var preAlloc uint64
	for {
		node := (*borderNode[T])(t.arena.GetPtr(off))
		if !node.lock() {
			off = t.locateLeafForWrite(key)
			continue
		}
		if key < node.fenceKey {
			node.unlock()
			off = t.locateLeafForWrite(key)
			continue
		}
		next := atomic.LoadUint64(&node.nextOffset)
		maxKey := uint64(math.MaxUint64)
		if next != 0 {
			maxKey = (*borderNode[T])(t.arena.GetPtr(next)).fenceKey - 1
			if key > maxKey {
				node.unlock()
				off = next
				continue
			}
		}
		if node.count < BorderCapacity {
			s.insertSorted(node, key, val)
			s.cacheLeafBounds(off, node.fenceKey, maxKey)
			node.unlock()
			if preAlloc != 0 {
				t.arena.Free(preAlloc)
			}
			return
		}

		idx := lowerBound64(&node.keys, BorderCapacity, key)
		if idx < BorderCapacity && node.keys[idx] == key {
			node.vals[idx] = val
			s.cacheLeafBounds(off, node.fenceKey, maxKey)
			node.unlock()
			if preAlloc != 0 {
				t.arena.Free(preAlloc)
			}
			return
		}
		if preAlloc == 0 {
			node.unlock()
			preAlloc = s.allocBorderNode()
			continue
		}
		var nextNode *borderNode[T]
		if next != 0 {
			nextNode = (*borderNode[T])(t.arena.GetPtr(next))
			if !nextNode.lock() {
				node.unlock()
				off = t.locateLeafForWrite(key)
				continue
			}
		}
		right := (*borderNode[T])(t.arena.GetPtr(preAlloc))
		atomic.StoreUint64(&right.version, lockedBit)
		mid := BorderCapacity / 2
		if next == 0 && key > node.keys[BorderCapacity-1] {
			mid = BorderCapacity - 1
		} else if node.prevOffset == 0 && key < node.keys[0] {
			mid = 1
		}
		splitKey := node.keys[mid]
		right.fenceKey = splitKey
		copy(right.keys[:], node.keys[mid:])
		copy(right.vals[:], node.vals[mid:])
		right.count = uint16(BorderCapacity - mid)
		node.count = uint16(mid)
		for i := mid; i < BorderCapacity; i++ {
			node.keys[i] = math.MaxUint64
		}
		clear(node.vals[mid:])
		insertedRight := key >= splitKey
		if insertedRight {
			s.insertSorted(right, key, val)
		} else {
			s.insertSorted(node, key, val)
		}
		atomic.StoreUint64(&right.prevOffset, off)
		atomic.StoreUint64(&right.nextOffset, next)
		atomic.StoreUint64(&node.nextOffset, preAlloc)
		if nextNode != nil {
			atomic.StoreUint64(&nextNode.prevOffset, preAlloc)
			nextNode.unlock()
		}
		if insertedRight {
			s.cacheLeafBounds(preAlloc, splitKey, maxKey)
		} else {
			s.cacheLeafBounds(off, node.fenceKey, splitKey-1)
		}
		right.unlock()
		node.unlock()
		s.insertARTIndex(splitKey, preAlloc)
		return
	}
}

func (s *Session[T]) insertSorted(node *borderNode[T], key uint64, val T) {
	count := int(node.count)
	if count > 0 {
		tailKey := node.keys[count-1]
		if key > tailKey {
			node.keys[count] = key
			node.vals[count] = val
			node.count++
			s.sizeShard.val.Add(1)
			return
		}
		if key == tailKey {
			node.vals[count-1] = val
			return
		}
	}
	idx := lowerBound64(&node.keys, count, key)
	if idx < count && node.keys[idx] == key {
		node.vals[idx] = val
		return
	}
	if idx < count {
		copy(node.keys[idx+1:count+1], node.keys[idx:count])
		copy(node.vals[idx+1:count+1], node.vals[idx:count])
	}
	node.keys[idx], node.vals[idx] = key, val
	node.count++
	s.sizeShard.val.Add(1)
}

func (s *Session[T]) insertARTIndex(key uint64, borderOffset uint64) {
	t := s.tree
	taggedLeaf := tagLeafOffset(borderOffset)
	var b backoff
restart:
	for {
		nodeOffset := t.rootOffset.Load()
		if nodeOffset == 0 {
			newNodeOffset := s.allocNode4()
			if t.rootOffset.CompareAndSwap(0, newNodeOffset) {
				continue restart
			}
			s.tree.arena.Free(newNodeOffset)
			continue restart
		}

		var parentOffset uint64 = 0
		var parentChar byte = 0
		var parentVersion uint64 = 0

		node := (*artNode)(t.arena.GetPtr(nodeOffset))
		depth := 0
		for {
			v := node.readVersion()
			if v&(lockedBit|obsoleteBit) != 0 {
				b.spin()
				continue restart
			}

			if depth >= 8 {
				return
			}

			char := byte(key >> ((7 - depth) * 8))
			childOffset, needsRestart := t.findChildOptimisticOffset(node, char, v)
			if needsRestart {
				continue restart
			}

			if childOffset == 0 {
				if !node.upgradeToWriteLockOrRestart(v) {
					b.spin()
					continue restart
				}
				if t.findChildOffset(node, char) != 0 {
					node.unlock()
					continue restart
				}

				var addChildRestart bool
				nodeOffset, addChildRestart = s.addChild(parentOffset, parentChar, parentVersion, nodeOffset, char, taggedLeaf)
				if addChildRestart {
					node.unlock()
					continue restart
				}

				node = (*artNode)(t.arena.GetPtr(nodeOffset))
				node.unlock()
				return
			}

			if isLeafOffset(childOffset) {
				existingKey := (*borderNode[T])(t.arena.GetPtr(untagLeafOffset(childOffset))).fenceKey
				if !node.upgradeToWriteLockOrRestart(v) {
					b.spin()
					continue restart
				}
				if t.findChildOffset(node, char) != childOffset {
					node.unlock()
					continue restart
				}

				if existingKey == key {
					s.replaceChild(node, char, taggedLeaf)
					node.unlock()
					return
				}

				xor := (existingKey ^ key) << ((depth + 1) * 8)
				cp := bits.LeadingZeros64(xor) / 8

				splitNodeOffset := s.allocNode4()
				splitNode := (*artNode)(t.arena.GetPtr(splitNodeOffset))
				splitNode.prefixLen = uint8(cp)
				if cp > 0 {
					splitNode.prefix = (existingKey << ((depth + 1) * 8)) & (^uint64(0) << (64 - cp*8))
				}

				shift := (7 - (depth + 1 + cp)) * 8
				splitChar1 := byte(existingKey >> shift)
				splitChar2 := byte(key >> shift)
				splitNodeOffset, _ = s.addChild(0, 0, 0, splitNodeOffset, splitChar1, childOffset)
				splitNodeOffset, _ = s.addChild(0, 0, 0, splitNodeOffset, splitChar2, taggedLeaf)

				s.replaceChild(node, char, splitNodeOffset)
				node.unlock()
				return
			}

			child := (*artNode)(t.arena.GetPtr(childOffset))
			cv := child.readVersion()
			if cv&(lockedBit|obsoleteBit) != 0 {
				b.spin()
				continue restart
			}

			maxCp := int(child.prefixLen)
			keysLeft := 7 - depth
			if keysLeft < maxCp {
				maxCp = keysLeft
			}

			keyShifted := key << ((depth + 1) * 8)
			xor := child.prefix ^ keyShifted
			cp := bits.LeadingZeros64(xor) / 8
			if cp > maxCp {
				cp = maxCp
			}

			if !child.checkOrRestart(cv) || !node.checkOrRestart(v) {
				continue restart
			}

			if cp == int(child.prefixLen) {
				parentOffset = nodeOffset
				parentChar = char
				parentVersion = v
				node = child
				nodeOffset = childOffset
				depth += 1 + cp
				continue
			}

			if !node.upgradeToWriteLockOrRestart(v) {
				b.spin()
				continue restart
			}
			if !child.upgradeToWriteLockOrRestart(cv) {
				node.unlock()
				b.spin()
				continue restart
			}
			if t.findChildOffset(node, char) != childOffset {
				child.unlock()
				node.unlock()
				continue restart
			}

			splitNodeOffset := s.allocNode4()
			splitNode := (*artNode)(t.arena.GetPtr(splitNodeOffset))
			splitNode.prefixLen = uint8(cp)
			if cp > 0 {
				splitNode.prefix = child.prefix & (^uint64(0) << (64 - cp*8))
			}

			splitChar1 := byte(child.prefix >> (56 - cp*8))
			splitNodeOffset, _ = s.addChild(0, 0, 0, splitNodeOffset, splitChar1, childOffset)

			splitChar2 := byte(key >> ((7 - (depth + 1 + cp)) * 8))
			splitNodeOffset, _ = s.addChild(0, 0, 0, splitNodeOffset, splitChar2, taggedLeaf)

			remPrefixLen := child.prefixLen - uint8(cp+1)
			if remPrefixLen > 0 {
				child.prefix = (child.prefix << ((cp + 1) * 8)) & (^uint64(0) << (64 - remPrefixLen*8))
			} else {
				child.prefix = 0
			}
			child.prefixLen = remPrefixLen

			s.replaceChild(node, char, splitNodeOffset)
			child.unlock()
			node.unlock()
			return
		}
	}
}
