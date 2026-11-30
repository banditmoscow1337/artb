package artb

import (
	"sync/atomic"
	"unsafe"
)

func (t *AdaptiveRadixTree[T]) locateLeafForWrite(key uint64) uint64 {
restart:
	off := t.routeToBorderNode(key)
	if off == 0 {
		off = t.leafHeadOffset
	}
	node := (*borderNode[T])(t.arena.GetPtr(off))
	for node.fenceKey > key {
		if atomic.LoadUint64(&node.version)&obsoleteBit != 0 {
			goto restart
		}
		off = atomic.LoadUint64(&node.prevOffset)
		if off == 0 {
			off = t.leafHeadOffset
		}
		node = (*borderNode[T])(t.arena.GetPtr(off))
	}
	for {
		if atomic.LoadUint64(&node.version)&obsoleteBit != 0 {
			goto restart
		}
		next := atomic.LoadUint64(&node.nextOffset)
		if next == 0 {
			return off
		}
		right := (*borderNode[T])(t.arena.GetPtr(next))
		if atomic.LoadUint64(&right.version)&obsoleteBit != 0 {
			goto restart
		}
		if key < right.fenceKey {
			return off
		}
		off, node = next, right
	}
}

// routeToBorderNode finds the greatest indexed fence not greater than key.
// A zero result denotes the unindexed head leaf. Concurrent splits can publish
// a leaf before its ART entry, so callers must still validate the leaf bounds.
func (t *AdaptiveRadixTree[T]) routeToBorderNode(key uint64) uint64 {
	base := t.arena.BasePtr()
	var b backoff

restart:
	for {
		// A uint64 key has at most eight radix edges. Remember ancestors only
		// for the case where an exact edge has a larger compressed prefix,
		// or pruning has left an empty subtree behind it.
		var path [8]struct {
			offset  uint64
			version uint64
			char    byte
		}
		level := 0
		nodeOffset := t.rootOffset.Load()
		depth := 0
		maximum := false
	traverse:
		for nodeOffset != 0 {
			var node *artNode
			var v uint64
			var childOffset uint64
			var char byte
			var needsRestart bool

			if isLeafOffset(nodeOffset) {
				bOff := untagLeafOffset(nodeOffset)
				if maximum || (*borderNode[T])(unsafe.Add(base, uintptr(bOff))).fenceKey <= key {
					return bOff
				}
				goto predecessor
			}
			node = (*artNode)(unsafe.Add(base, uintptr(nodeOffset)))
			v = node.readVersion()
			if v&(lockedBit|obsoleteBit) != 0 {
				b.spin()
				continue restart
			}

			char = 255
			if !maximum {
				pLen := int(node.prefixLen)
				if pLen != 0 {
					mask := ^uint64(0) << (64 - pLen*8)
					prefix := node.prefix & mask
					query := (key << (depth * 8)) & mask
					if query < prefix {
						if !node.checkOrRestart(v) {
							continue restart
						}
						goto predecessor
					}
					maximum = query > prefix
					depth += pLen
				}
				if !maximum {
					if depth >= 8 {
						if !node.checkOrRestart(v) {
							continue restart
						}
						goto predecessor
					}
					char = byte(key >> ((7 - depth) * 8))
				}
			}

			{
				limit := char
				childOffset, char, needsRestart = t.findFloorChild(node, limit, v)
				if needsRestart {
					continue restart
				}
				maximum = maximum || char < limit
			}
			if childOffset != 0 {
				path[level].offset, path[level].version, path[level].char = nodeOffset, v, char
				level++
				depth++
				nodeOffset = childOffset
				continue
			}

		predecessor:
			for level > 0 {
				level--
				frame := &path[level]
				parent := (*artNode)(unsafe.Add(base, uintptr(frame.offset)))
				if !parent.checkOrRestart(frame.version) {
					continue restart
				}
				if frame.char == 0 {
					continue
				}
				childOffset, char, needsRestart = t.findFloorChild(parent, frame.char-1, frame.version)
				if needsRestart {
					continue restart
				}
				if childOffset == 0 {
					continue
				}
				frame.char = char
				level++
				maximum = true
				nodeOffset = childOffset
				continue traverse
			}
			return 0
		}
		return 0
	}
}

// findFloorChild returns the rightmost edge <= char, validating the node even
// when no edge matches. Keys in node4/node16 are kept sorted by addChild.
func (t *AdaptiveRadixTree[T]) findFloorChild(node *artNode, char byte, version uint64) (uint64, byte, bool) {
	// A published node never changes allocation type: growth replaces it.
	// Edge counts and child slots stay within that type's fixed arrays even
	// during a write. One validation after reading covers the entire snapshot,
	// including the prefix read by routeToBorderNode.
	kind, edges := node.nodeType, int(node.numEdges)
	maxChar := node.maxChar
	if char > maxChar {
		char = maxChar
	}
	var off uint64
	if edges != 0 {
		switch kind {
		case type4:
			if edges > 4 {
				return 0, 0, true
			}
			n := (*node4)(unsafe.Pointer(node))
			for i := edges - 1; i >= 0; i-- {
				if n.keys[i] <= char {
					off, char = n.children[i], n.keys[i]
					break
				}
			}
		case type16:
			if edges > 16 {
				return 0, 0, true
			}
			n := (*node16)(unsafe.Pointer(node))
			if idx, found := findKeyNode16(&n.keys, uint16(edges), char); found {
				off, char = n.children[idx], n.keys[idx]
			} else {
				lo, hi := 0, edges
				for lo < hi {
					mid := int(uint(lo+hi) >> 1)
					if n.keys[mid] <= char {
						lo = mid + 1
					} else {
						hi = mid
					}
				}
				if lo > 0 {
					off, char = n.children[lo-1], n.keys[lo-1]
				}
			}
		case type48:
			n := (*node48)(unsafe.Pointer(node))
			if c, ok := findFloorBit(&n.bitmap, char); ok {
				pos := n.keys[c]
				if pos == 0 || pos > 48 {
					return 0, 0, true
				}
				off, char = n.children[pos-1], c
			}
		case type256:
			n := (*node256)(unsafe.Pointer(node))
			if c, ok := findFloorBit(&n.bitmap, char); ok {
				off, char = n.children[c], c
			}
		}
	}
	return off, char, !node.checkOrRestart(version)
}

func (t *AdaptiveRadixTree[T]) resolvePredecessor(off uint64, key uint64) uint64 {
	if off == 0 {
		off = t.leafHeadOffset
	}
	var b backoff
	for off != 0 {
		node := (*borderNode[T])(t.arena.GetPtr(off))
		v := atomic.LoadUint64(&node.version)
		if v&obsoleteBit != 0 {
			off = t.routeToBorderNode(key)
			if off == 0 {
				off = t.leafHeadOffset
			}
			continue
		}
		if v&lockedBit != 0 {
			b.spin()
			continue
		}
		fence := node.fenceKey
		prev := atomic.LoadUint64(&node.prevOffset)
		if !node.checkVersion(v) {
			continue
		}
		if key >= fence || prev == 0 {
			return off
		}
		off = prev
	}
	return t.leafHeadOffset
}

func (t *AdaptiveRadixTree[T]) traverseRight(off uint64, key uint64) uint64 {
	var b backoff
	for off != 0 {
		node := (*borderNode[T])(t.arena.GetPtr(off))
		v := atomic.LoadUint64(&node.version)
		if v&obsoleteBit != 0 {
			off = t.routeToBorderNode(key)
			if off == 0 {
				off = t.leafHeadOffset
			}
			continue
		}
		if v&lockedBit != 0 {
			b.spin()
			continue
		}
		next := atomic.LoadUint64(&node.nextOffset)
		if next == 0 {
			if node.checkVersion(v) {
				return off
			}
			continue
		}
		child := (*borderNode[T])(t.arena.GetPtr(next))
		cv := atomic.LoadUint64(&child.version)
		if cv&obsoleteBit != 0 {
			off = t.routeToBorderNode(key)
			if off == 0 {
				off = t.leafHeadOffset
			}
			continue
		}
		if cv&lockedBit != 0 {
			b.spin()
			continue
		}
		fence := child.fenceKey
		if !child.checkVersion(cv) || !node.checkVersion(v) {
			continue
		}
		if key < fence {
			return off
		}
		off = next
	}
	return 0
}

func (t *AdaptiveRadixTree[T]) findParentOfLeaf(key uint64, targetLeafOffset uint64) (uint64, byte, bool) {
	base := t.arena.BasePtr()
	targetTagged := tagLeafOffset(targetLeafOffset)
	var b backoff

restart:
	for {
		nodeOffset := t.rootOffset.Load()
		depth := 0

		for nodeOffset != 0 {
			if isLeafOffset(nodeOffset) {
				return 0, 0, false
			}
			node := (*artNode)(unsafe.Add(base, uintptr(nodeOffset)))
			v := node.readVersion()
			if v&(lockedBit|obsoleteBit) != 0 {
				b.spin()
				continue restart
			}

			pLen := int(node.prefixLen)
			if pLen > 0 {
				if depth+pLen > 8 {
					if !node.checkOrRestart(v) {
						continue restart
					}
					return 0, 0, false
				}
				mask := ^uint64(0) << (64 - pLen*8)
				prefix := node.prefix & mask
				query := (key << (depth * 8)) & mask
				if !node.checkOrRestart(v) {
					continue restart
				}
				if query != prefix {
					return 0, 0, false
				}
				depth += pLen
			}

			if depth >= 8 {
				return 0, 0, false
			}

			char := byte(key >> ((7 - depth) * 8))
			childOffset, needsRestart := t.findChildOptimisticOffset(node, char, v)
			if needsRestart {
				continue restart
			}
			if childOffset == 0 {
				return 0, 0, false
			}
			if isLeafOffset(childOffset) {
				if childOffset == targetTagged {
					return nodeOffset, char, true
				}
				return 0, 0, false
			}

			depth++
			nodeOffset = childOffset
		}

		return 0, 0, false
	}
}
