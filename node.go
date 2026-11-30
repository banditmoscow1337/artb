package artb

import (
	"math/bits"
	"sync/atomic"
	"unsafe"
)

const (
	lockedBit   uint64 = 1
	obsoleteBit uint64 = 2
	leafTagBit  uint64 = 1 << 63
)

func tagLeafOffset(borderOff uint64) uint64 { return borderOff | leafTagBit }
func isLeafOffset(off uint64) bool          { return off&leafTagBit != 0 }
func untagLeafOffset(off uint64) uint64     { return off &^ leafTagBit }

func (n *artNode) readVersion() uint64 {
	return atomic.LoadUint64(&n.version)
}

func (n *artNode) checkOrRestart(version uint64) bool {
	loadLoadFence()
	v := atomic.LoadUint64(&n.version)
	return v == version && (v&(lockedBit|obsoleteBit)) == 0
}

func (n *artNode) unlock() {
	atomic.AddUint64(&n.version, 3)
}

func (n *artNode) markObsolete() {
	atomic.AddUint64(&n.version, 2)
}

func (n *artNode) upgradeToWriteLockOrRestart(version uint64) bool {
	if version&(lockedBit|obsoleteBit) != 0 {
		return false
	}
	return atomic.CompareAndSwapUint64(&n.version, version, version|lockedBit)
}

func (s *Session[T]) replaceChild(n *artNode, char byte, childOffset uint64) {
	switch n.nodeType {
	case type4:
		n4 := (*node4)(unsafe.Pointer(n))
		for i := uint16(0); i < n.numEdges; i++ {
			if n4.keys[i] == char {
				n4.children[i] = childOffset
				return
			}
		}
	case type16:
		n16 := (*node16)(unsafe.Pointer(n))
		if idx, found := findKeyNode16(&n16.keys, n.numEdges, char); found {
			n16.children[idx] = childOffset
			return
		}
	case type48:
		n48 := (*node48)(unsafe.Pointer(n))
		if pos := n48.keys[char]; pos > 0 {
			n48.children[pos-1] = childOffset
		}
	case type256:
		n256 := (*node256)(unsafe.Pointer(n))
		n256.children[char] = childOffset
	}
}

func (t *AdaptiveRadixTree[T]) findChildOptimisticOffset(n *artNode, char byte, version uint64) (uint64, bool) {
	nt := n.nodeType
	edges := n.numEdges

	if !n.checkOrRestart(version) {
		return 0, true
	}
	if edges == 0 {
		return 0, false
	}

	var childOffset uint64

	switch nt {
	case type4:
		n4 := (*node4)(unsafe.Pointer(n))
		for i := uint16(0); i < edges; i++ {
			if n4.keys[i] == char {
				childOffset = n4.children[i]
				break
			}
		}
	case type16:
		n16 := (*node16)(unsafe.Pointer(n))
		if idx, found := findKeyNode16(&n16.keys, edges, char); found {
			childOffset = n16.children[idx]
		}
	case type48:
		n48 := (*node48)(unsafe.Pointer(n))
		if pos := n48.keys[char]; pos > 0 {
			if pos > 48 {
				return 0, true
			}
			childOffset = n48.children[pos-1]
		}
	case type256:
		n256 := (*node256)(unsafe.Pointer(n))
		childOffset = n256.children[char]
	}

	if !n.checkOrRestart(version) {
		return 0, true
	}

	return childOffset, false
}

//go:fix inline
func (t *AdaptiveRadixTree[T]) locateLeaf(key uint64) uint64 {
	off := t.routeToBorderNode(key)
	off = t.resolvePredecessor(off, key)

	if off == 0 {
		return t.leafHeadOffset
	}

	return t.traverseRight(off, key)
}

func (t *AdaptiveRadixTree[T]) findChildOffset(n *artNode, char byte) uint64 {
	nt := n.nodeType
	edges := n.numEdges

	if edges == 0 {
		return 0
	}

	switch nt {
	case type4:
		if edges > 4 {
			edges = 4
		}
		n4 := (*node4)(unsafe.Pointer(n))
		for i := uint16(0); i < edges; i++ {
			if n4.keys[i] == char {
				return n4.children[i]
			}
		}
	case type16:
		if edges > 16 {
			edges = 16
		}
		n16 := (*node16)(unsafe.Pointer(n))
		if idx, found := findKeyNode16(&n16.keys, edges, char); found {
			return n16.children[idx]
		}
	case type48:
		n48 := (*node48)(unsafe.Pointer(n))
		if pos := n48.keys[char]; pos > 0 {
			if pos > 48 {
				return 0
			}
			return n48.children[pos-1]
		}
	case type256:
		n256 := (*node256)(unsafe.Pointer(n))
		return n256.children[char]
	}

	return 0
}

func findFloorBit(bm *[4]uint64, char byte) (byte, bool) {
	w := char >> 6
	mask := ^uint64(0) >> (63 - (char & 63))
	if v := bm[w] & mask; v != 0 {
		return byte(w<<6) + byte(63-bits.LeadingZeros64(v)), true
	}
	for w > 0 {
		w--
		if v := bm[w]; v != 0 {
			return byte(w<<6) + byte(63-bits.LeadingZeros64(v)), true
		}
	}
	return 0, false
}

func updateNodeBounds(n *artNode, char byte) {
	if n.numEdges == 0 || char > n.maxChar {
		n.maxChar = char
	}
}

func (s *Session[T]) addChild(parentOffset uint64, parentChar byte, parentVersion uint64, nodeOffset uint64, char byte, childOffset uint64) (uint64, bool) {
	t := s.tree
	n := (*artNode)(t.arena.GetPtr(nodeOffset))

	switch n.nodeType {
	case type4:
		n4 := (*node4)(unsafe.Pointer(n))
		if n.numEdges < 4 {
			idx := uint16(0)
			for ; idx < n.numEdges; idx++ {
				if char < n4.keys[idx] {
					break
				}
			}

			copy(n4.keys[idx+1:], n4.keys[idx:n.numEdges])
			copy(n4.children[idx+1:], n4.children[idx:n.numEdges])
			n4.keys[idx] = char
			n4.children[idx] = childOffset
			updateNodeBounds(n, char)
			n.numEdges++

			return nodeOffset, false
		} else {
			n16Offset := s.allocNode16()
			n16 := (*node16)(t.arena.GetPtr(n16Offset))
			*(*[4]byte)(unsafe.Pointer(&n16.keys[0])) = n4.keys
			*(*[4]uint64)(unsafe.Pointer(&n16.children[0])) = n4.children
			n16.header = *n
			n16.header.nodeType = type16

			if !s.updateParent(parentOffset, parentChar, parentVersion, nodeOffset, n16Offset) {
				t.arena.Free(n16Offset)
				return 0, true
			}

			n.markObsolete()
			s.retireNode(type4, nodeOffset)

			return s.addChild(parentOffset, parentChar, 0, n16Offset, char, childOffset)
		}

	case type16:
		n16 := (*node16)(unsafe.Pointer(n))
		if n.numEdges < 16 {
			idx := uint16(0)

			for ; idx < n.numEdges; idx++ {
				if char < n16.keys[idx] {
					break
				}
			}

			copy(n16.keys[idx+1:], n16.keys[idx:n.numEdges])
			copy(n16.children[idx+1:], n16.children[idx:n.numEdges])
			n16.keys[idx] = char
			n16.children[idx] = childOffset
			updateNodeBounds(n, char)
			n.numEdges++

			return nodeOffset, false
		} else {
			n48Offset := s.allocNode48()
			n48 := (*node48)(t.arena.GetPtr(n48Offset))
			for i := uint16(0); i < 16; i++ {
				k := n16.keys[i]
				n48.keys[k] = byte(i + 1)
				n48.children[i] = n16.children[i]
				n48.bitmap[k>>6] |= uint64(1) << (k & 63)
			}
			n48.freeMask = node48FullFreeMask &^ ((uint64(1) << 16) - 1)

			n48.header = *n
			n48.header.nodeType = type48

			if !s.updateParent(parentOffset, parentChar, parentVersion, nodeOffset, n48Offset) {
				t.arena.Free(n48Offset)
				return 0, true
			}

			n.markObsolete()
			s.retireNode(type16, nodeOffset)

			return s.addChild(parentOffset, parentChar, 0, n48Offset, char, childOffset)
		}

	case type48:
		n48 := (*node48)(unsafe.Pointer(n))
		if n.numEdges < 48 {
			pos := byte(bits.TrailingZeros64(n48.freeMask))
			n48.freeMask &^= uint64(1) << pos
			n48.children[pos] = childOffset
			n48.keys[char] = pos + 1
			n48.bitmap[char>>6] |= uint64(1) << (char & 63)
			updateNodeBounds(n, char)
			n.numEdges++
			return nodeOffset, false
		} else {
			n256Offset := s.allocNode256()
			n256 := (*node256)(t.arena.GetPtr(n256Offset))
			n256.bitmap = n48.bitmap
			for i := 0; i < 256; i++ {
				if pos := n48.keys[i]; pos > 0 {
					n256.children[i] = n48.children[pos-1]
				}
			}
			n256.header = *n
			n256.header.nodeType = type256

			if !s.updateParent(parentOffset, parentChar, parentVersion, nodeOffset, n256Offset) {
				t.arena.Free(n256Offset)
				return 0, true
			}
			n.markObsolete()
			s.retireNode(type48, nodeOffset)
			return s.addChild(parentOffset, parentChar, 0, n256Offset, char, childOffset)
		}

	case type256:
		n256 := (*node256)(unsafe.Pointer(n))
		n256.children[char] = childOffset
		n256.bitmap[char>>6] |= uint64(1) << (char & 63)
		updateNodeBounds(n, char)
		n.numEdges++
		return nodeOffset, false
	}

	return nodeOffset, false
}

func (s *Session[T]) updateParent(parentOffset uint64, parentChar byte, parentVersion uint64, oldNodeOffset, newNodeOffset uint64) bool {
	if parentOffset == 0 {
		return s.tree.rootOffset.CompareAndSwap(oldNodeOffset, newNodeOffset)
	} else {
		parentNode := (*artNode)(s.tree.arena.GetPtr(parentOffset))
		if !parentNode.upgradeToWriteLockOrRestart(parentVersion) {
			return false
		}
		s.replaceChild(parentNode, parentChar, newNodeOffset)
		parentNode.unlock()
		return true
	}
}

func findKeyNode16(keys *[16]byte, count uint16, char byte) (int, bool) {
	matchMask := uint64(char) * 0x0101010101010101

	k0 := *(*uint64)(unsafe.Pointer(&keys[0]))
	x0 := k0 ^ matchMask
	m0 := (x0 - 0x0101010101010101) &^ x0 & 0x8080808080808080
	if m0 != 0 {
		idx := bits.TrailingZeros64(m0) >> 3
		if idx < int(count) {
			return idx, true
		}
	}

	if count > 8 {
		k1 := *(*uint64)(unsafe.Pointer(&keys[8]))
		x1 := k1 ^ matchMask
		m1 := (x1 - 0x0101010101010101) &^ x1 & 0x8080808080808080
		if m1 != 0 {
			idx := 8 + (bits.TrailingZeros64(m1) >> 3)
			if idx < int(count) {
				return idx, true
			}
		}
	}
	return -1, false
}

// BorderCapacity is the maximum number of key-value pairs stored in each
// contiguous B+ Tree border leaf.
const BorderCapacity = 64

func (n *borderNode[T]) lock() bool {
	var b backoff
	for {
		v := atomic.LoadUint64(&n.version)
		if v&obsoleteBit != 0 {
			return false
		}
		if v&lockedBit == 0 && atomic.CompareAndSwapUint64(&n.version, v, v|lockedBit) {
			return true
		}
		b.spin()
	}
}

func (n *borderNode[T]) unlock() {
	atomic.AddUint64(&n.version, 3)
}

func (n *borderNode[T]) tryLock() bool {
	v := atomic.LoadUint64(&n.version)
	if v&(lockedBit|obsoleteBit) != 0 {
		return false
	}
	return atomic.CompareAndSwapUint64(&n.version, v, v|lockedBit)
}

func (n *borderNode[T]) checkVersion(v uint64) bool {
	loadLoadFence()
	return atomic.LoadUint64(&n.version) == v
}
