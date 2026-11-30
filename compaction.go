package artb

import (
	"math/bits"
	"sync/atomic"
	"unsafe"
)

const (
	downgradeNode256Threshold = 37
	downgradeNode48Threshold  = 12
	downgradeNode16Threshold  = 3
)

// checkAndEvacuate relocates childOffset if its backing arena region is marked
// for evacuation, returning the new (or unchanged) offset. Intended for
// low-level compaction; most callers should use [Session.Compact].
func (s *Session[T]) checkAndEvacuate(parentOffset uint64, parentChar byte, childOffset uint64) uint64 {
	if childOffset == 0 {
		return 0
	}
	rawOff := childOffset
	if isLeafOffset(childOffset) {
		rawOff = untagLeafOffset(childOffset)
	}
	if !s.tree.arena.NeedsEvacuation(rawOff) {
		return childOffset
	}
	return s.relocateChild(parentOffset, parentChar, childOffset)
}

// relocateChild copies an ART root, inner node, or tagged border leaf to a
// fresh arena allocation and atomically updates its parent pointer, retiring
// the old allocation via HEBR. Intended for low-level arena evacuation.
func (s *Session[T]) relocateChild(parentOffset uint64, parentChar byte, childOffset uint64) uint64 {
	if childOffset == 0 {
		return 0
	}
	if isLeafOffset(childOffset) {
		oldBorderOff := untagLeafOffset(childOffset)
		newBorderOff := s.relocateBorderNode(oldBorderOff)
		return tagLeafOffset(newBorderOff)
	}
	s.Begin()
	defer s.End()
	t := s.tree
	if parentOffset == 0 {
		return s.relocateRootLocked(childOffset)
	}
	parent := (*artNode)(t.arena.GetPtr(parentOffset))
	if !parent.upgradeToWriteLockOrRestart(parent.readVersion()) {
		return childOffset
	}
	defer parent.unlock()
	if current := t.findChildOffset(parent, parentChar); current != childOffset {
		return current
	}
	child := (*artNode)(t.arena.GetPtr(childOffset))
	if !child.upgradeToWriteLockOrRestart(child.readVersion()) {
		return childOffset
	}
	retired := false
	defer func() {
		if !retired {
			child.unlock()
		}
	}()
	replacement, ok := s.cloneARTNodeForRelocation(child)
	if !ok {
		return childOffset
	}
	s.replaceChild(parent, parentChar, replacement)
	child.markObsolete()
	retired = true
	s.retireNode(child.nodeType, childOffset)
	return replacement
}

func (s *Session[T]) cloneARTNodeForRelocation(child *artNode) (uint64, bool) {
	t := s.tree
	var (
		replacement uint64
		err         error
	)
	switch child.nodeType {
	case type4:
		replacement, err = t.arena.Alloc(uint64(unsafe.Sizeof(node4{})))
		if err != nil {
			return 0, false
		}
		*(*node4)(t.arena.GetPtr(replacement)) = *(*node4)(unsafe.Pointer(child))
	case type16:
		replacement, err = t.arena.Alloc(uint64(unsafe.Sizeof(node16{})))
		if err != nil {
			return 0, false
		}
		*(*node16)(t.arena.GetPtr(replacement)) = *(*node16)(unsafe.Pointer(child))
	case type48:
		replacement, err = t.arena.Alloc(uint64(unsafe.Sizeof(node48{})))
		if err != nil {
			return 0, false
		}
		*(*node48)(t.arena.GetPtr(replacement)) = *(*node48)(unsafe.Pointer(child))
	case type256:
		replacement, err = t.arena.Alloc(uint64(unsafe.Sizeof(node256{})))
		if err != nil {
			return 0, false
		}
		*(*node256)(t.arena.GetPtr(replacement)) = *(*node256)(unsafe.Pointer(child))
	default:
		return 0, false
	}
	node := (*artNode)(t.arena.GetPtr(replacement))
	atomic.StoreUint64(&node.version, (atomic.LoadUint64(&node.version)&^3)+4)
	return replacement, true
}

func (s *Session[T]) relocateRootLocked(rootOffset uint64) uint64 {
	t := s.tree
	root := (*artNode)(t.arena.GetPtr(rootOffset))
	if !root.upgradeToWriteLockOrRestart(root.readVersion()) {
		return rootOffset
	}
	if t.rootOffset.Load() != rootOffset {
		root.unlock()
		return t.rootOffset.Load()
	}
	replacement, ok := s.cloneARTNodeForRelocation(root)
	if !ok {
		root.unlock()
		return rootOffset
	}
	if !t.rootOffset.CompareAndSwap(rootOffset, replacement) {
		t.arena.Free(replacement)
		root.unlock()
		return t.rootOffset.Load()
	}
	root.markObsolete()
	s.retireNode(root.nodeType, rootOffset)
	return replacement
}

// relocateBorderNode moves a non-head borderNode to a fresh arena allocation,
// updating prev.nextOffset, next.prevOffset, and the ART parent's tagged pointer.
func (s *Session[T]) relocateBorderNode(off uint64) uint64 {
	t := s.tree
	if off == 0 || off == t.leafHeadOffset {
		return off
	}
	s.Begin()
	defer s.End()

	leaf := (*borderNode[T])(t.arena.GetPtr(off))
	if atomic.LoadUint64(&leaf.version)&(lockedBit|obsoleteBit) != 0 {
		return off
	}
	parentOff, char, found := t.findParentOfLeaf(leaf.fenceKey, off)
	if !found || parentOff == 0 {
		return off
	}
	parent := (*artNode)(t.arena.GetPtr(parentOff))
	if !parent.upgradeToWriteLockOrRestart(parent.readVersion()) {
		return off
	}
	defer parent.unlock()
	if t.findChildOffset(parent, char) != tagLeafOffset(off) {
		return off
	}
	prevOff := atomic.LoadUint64(&leaf.prevOffset)
	nextOff := atomic.LoadUint64(&leaf.nextOffset)
	if prevOff == 0 {
		return off
	}
	prev := (*borderNode[T])(t.arena.GetPtr(prevOff))
	if !prev.tryLock() {
		return off
	}
	defer prev.unlock()
	if !leaf.tryLock() {
		return off
	}
	retired := false
	defer func() {
		if !retired {
			leaf.unlock()
		}
	}()
	var next *borderNode[T]
	if nextOff != 0 {
		next = (*borderNode[T])(t.arena.GetPtr(nextOff))
		if !next.tryLock() {
			return off
		}
		defer next.unlock()
	}
	if atomic.LoadUint64(&leaf.prevOffset) != prevOff ||
		atomic.LoadUint64(&leaf.nextOffset) != nextOff ||
		atomic.LoadUint64(&prev.nextOffset) != off ||
		(next != nil && atomic.LoadUint64(&next.prevOffset) != off) {
		return off
	}

	replacement, err := t.arena.Alloc(uint64(unsafe.Sizeof(borderNode[T]{})))
	if err != nil {
		return off
	}
	dst := (*borderNode[T])(t.arena.GetPtr(replacement))
	*dst = *leaf
	lv := atomic.LoadUint64(&leaf.version)
	atomic.StoreUint64(&dst.version, (lv&^3)+4)

	atomic.StoreUint64(&prev.nextOffset, replacement)
	if next != nil {
		atomic.StoreUint64(&next.prevOffset, replacement)
	}
	s.replaceChild(parent, char, tagLeafOffset(replacement))
	atomic.StoreUint64(&leaf.version, (lv&^lockedBit)|obsoleteBit)
	retired = true
	s.retireNode(typeBorder, off)
	return replacement
}

// Compact runs full tree compaction: unlinking empty leaves, merging half-empty
// adjacent leaves, downgrading/recompressing ART nodes, evacuating nodes in
// sparse arena regions, and explicitly reclaiming retired memory.
func (s *Session[T]) Compact() {
	s.CompactLeaves()

	t := s.tree
	s.Begin()
	for off := t.leafHeadOffset; off != 0; {
		node := (*borderNode[T])(t.arena.GetPtr(off))
		next := atomic.LoadUint64(&node.nextOffset)
		if off != t.leafHeadOffset &&
			atomic.LoadUint64(&node.version)&obsoleteBit == 0 &&
			t.arena.NeedsEvacuation(off) {
			s.relocateBorderNode(off)
		}
		off = next
	}
	s.evacuateARTSubtree(0, 0, t.rootOffset.Load())
	s.End()

	s.FlushAndReclaim()
}

func (s *Session[T]) evacuateARTSubtree(parentOffset uint64, parentChar byte, off uint64) {
	if off == 0 || isLeafOffset(off) {
		return
	}
	t := s.tree
	if t.arena.NeedsEvacuation(off) {
		off = s.relocateChild(parentOffset, parentChar, off)
		if off == 0 || isLeafOffset(off) {
			return
		}
	}
	node := (*artNode)(t.arena.GetPtr(off))
	v := node.readVersion()
	if v&(lockedBit|obsoleteBit) != 0 {
		return
	}
	var children [256]uint64
	var chars [256]byte
	count := 0
	switch node.nodeType {
	case type4:
		n := (*node4)(unsafe.Pointer(node))
		count = int(node.numEdges)
		if count > 4 {
			return
		}
		copy(children[:count], n.children[:count])
		copy(chars[:count], n.keys[:count])
	case type16:
		n := (*node16)(unsafe.Pointer(node))
		count = int(node.numEdges)
		if count > 16 {
			return
		}
		copy(children[:count], n.children[:count])
		copy(chars[:count], n.keys[:count])
	case type48:
		n := (*node48)(unsafe.Pointer(node))
		for c, pos := range n.keys {
			if pos != 0 {
				if pos > 48 {
					return
				}
				children[count], chars[count] = n.children[pos-1], byte(c)
				count++
			}
		}
	case type256:
		n := (*node256)(unsafe.Pointer(node))
		for c, child := range n.children {
			if child != 0 {
				children[count], chars[count] = child, byte(c)
				count++
			}
		}
	}
	if !node.checkOrRestart(v) {
		return
	}
	for i := 0; i < count; i++ {
		if !isLeafOffset(children[i]) {
			s.evacuateARTSubtree(off, chars[i], children[i])
		}
	}
}

func (t *AdaptiveRadixTree[T]) enqueueCompactLeaf(off uint64) {
	q := &t.compactLeaves
	q.mu.Lock()
	if q.count == compactLeafQueueCap {
		q.overflow = true
		q.mu.Unlock()
		return
	}
	q.buf[q.tail] = off
	q.tail = (q.tail + 1) % compactLeafQueueCap
	q.count++
	q.mu.Unlock()
}

func (t *AdaptiveRadixTree[T]) drainCompactLeaves(dst []uint64) (int, bool) {
	q := &t.compactLeaves
	q.mu.Lock()
	overflow := q.overflow
	q.overflow = false
	n := 0
	for q.count > 0 && n < len(dst) {
		dst[n] = q.buf[q.head]
		q.head = (q.head + 1) % compactLeafQueueCap
		q.count--
		n++
	}
	if overflow {
		q.head, q.tail, q.count = 0, 0, 0
	}
	q.mu.Unlock()
	return n, overflow
}

// PruneEmptyLeaves incrementally unlinks border leaves that became empty
// during deletions, prunes or downgrades emptied ART subtrees, and triggers
// HEBR reclamation.
func (s *Session[T]) PruneEmptyLeaves() {
	t := s.tree
	t.pruneMu.Lock()
	defer t.pruneMu.Unlock()

	s.Begin()
	defer func() {
		s.flushNodes()
		s.End()
		if s.pinDepth == 0 {
			t.hebr.tryReclaim(t)
		}
	}()
	s.resetLeafCache()

	var candidates [compactLeafQueueCap]uint64
	n, overflow := t.drainCompactLeaves(candidates[:])
	changed := false

	if overflow {
		for off := t.leafHeadOffset; off != 0; {
			node := (*borderNode[T])(t.arena.GetPtr(off))
			next := atomic.LoadUint64(&node.nextOffset)
			if atomic.LoadUint64(&node.version)&obsoleteBit == 0 &&
				off != t.leafHeadOffset &&
				s.tryUnlinkLeaf(off, node) {
				changed = true
			}
			off = next
		}
	} else {
		for i := 0; i < n; i++ {
			off := candidates[i]
			if off == 0 || off == t.leafHeadOffset {
				continue
			}
			node := (*borderNode[T])(t.arena.GetPtr(off))
			if atomic.LoadUint64(&node.version)&obsoleteBit != 0 {
				continue
			}
			if s.tryUnlinkLeaf(off, node) {
				changed = true
			}
		}
	}

	if changed || overflow || t.artNeedsPrune.Swap(false) {
		s.pruneEmptyARTSubtrees(0, 0, t.rootOffset.Load())
	}
}

// CompactLeaves unlinks empty border nodes, merges adjacent half-empty border
// nodes (leaf.count + next.count <= BorderCapacity/2), and compacts ART inner nodes.
func (s *Session[T]) CompactLeaves() {
	t := s.tree
	t.pruneMu.Lock()
	defer t.pruneMu.Unlock()

	s.Begin()
	defer func() {
		s.flushNodes()
		s.End()
		if s.pinDepth == 0 {
			t.hebr.tryReclaim(t)
		}
	}()
	s.resetLeafCache()

	var discard [compactLeafQueueCap]uint64
	_, _ = t.drainCompactLeaves(discard[:])

	changed := false
	for off := t.leafHeadOffset; off != 0; {
		node := (*borderNode[T])(t.arena.GetPtr(off))
		next := atomic.LoadUint64(&node.nextOffset)
		if atomic.LoadUint64(&node.version)&obsoleteBit != 0 {
			off = next
			continue
		}
		count := int(atomic.LoadUint32((*uint32)(unsafe.Pointer(&node.count))) & 0xFFFF)
		if count == 0 && off != t.leafHeadOffset {
			if s.tryUnlinkLeaf(off, node) {
				changed = true
				off = next
				continue
			}
		}
		if count <= BorderCapacity/2 {
			for s.tryMergeWithNext(off, node) {
				changed = true
			}
			next = atomic.LoadUint64(&node.nextOffset)
		}
		off = next
	}

	if changed || t.artNeedsPrune.Swap(false) {
		s.pruneEmptyARTSubtrees(0, 0, t.rootOffset.Load())
	}
}

// tryMergeWithNext merges leaf's right neighbor into leaf when their combined
// key count fits in BorderCapacity/2, acquiring locks in parent(next) -> leaf -> next -> nextNext order.
func (s *Session[T]) tryMergeWithNext(leafOff uint64, leaf *borderNode[T]) bool {
	t := s.tree
	if atomic.LoadUint64(&leaf.version)&(lockedBit|obsoleteBit) != 0 {
		return false
	}
	leafCount := int(atomic.LoadUint32((*uint32)(unsafe.Pointer(&leaf.count))) & 0xFFFF)
	if leafCount > BorderCapacity/2 {
		return false
	}
	nextOff := atomic.LoadUint64(&leaf.nextOffset)
	if nextOff == 0 || nextOff == t.leafHeadOffset {
		return false
	}
	next := (*borderNode[T])(t.arena.GetPtr(nextOff))
	if atomic.LoadUint64(&next.version)&(lockedBit|obsoleteBit) != 0 {
		return false
	}
	nextCount := int(atomic.LoadUint32((*uint32)(unsafe.Pointer(&next.count))) & 0xFFFF)
	if leafCount+nextCount > BorderCapacity/2 {
		return false
	}

	parentOff, char, found := t.findParentOfLeaf(next.fenceKey, nextOff)
	if !found || parentOff == 0 {
		return false
	}
	parent := (*artNode)(t.arena.GetPtr(parentOff))
	if !parent.upgradeToWriteLockOrRestart(parent.readVersion()) {
		return false
	}
	defer parent.unlock()
	if t.findChildOffset(parent, char) != tagLeafOffset(nextOff) {
		return false
	}
	if !leaf.tryLock() {
		return false
	}
	defer leaf.unlock()
	if !next.tryLock() {
		return false
	}
	retired := false
	defer func() {
		if !retired {
			next.unlock()
		}
	}()

	if atomic.LoadUint64(&leaf.nextOffset) != nextOff ||
		atomic.LoadUint64(&next.prevOffset) != leafOff {
		return false
	}
	lc, nc := int(leaf.count), int(next.count)
	if lc+nc > BorderCapacity/2 {
		return false
	}

	nextNextOff := atomic.LoadUint64(&next.nextOffset)
	var nextNext *borderNode[T]
	if nextNextOff != 0 {
		nextNext = (*borderNode[T])(t.arena.GetPtr(nextNextOff))
		if !nextNext.tryLock() {
			return false
		}
		defer nextNext.unlock()
		if atomic.LoadUint64(&next.nextOffset) != nextNextOff ||
			atomic.LoadUint64(&nextNext.prevOffset) != nextOff {
			return false
		}
	}

	if nc > 0 {
		copy(leaf.keys[lc:lc+nc], next.keys[:nc])
		copy(leaf.vals[lc:lc+nc], next.vals[:nc])
		leaf.count = uint16(lc + nc)
	}
	atomic.StoreUint64(&leaf.nextOffset, nextNextOff)
	if nextNext != nil {
		atomic.StoreUint64(&nextNext.prevOffset, leafOff)
	}
	s.removeChild(parent, char)
	t.artNeedsPrune.Store(true)
	nv := atomic.LoadUint64(&next.version)
	atomic.StoreUint64(&next.version, (nv&^lockedBit)|obsoleteBit)
	retired = true
	s.retireNode(typeBorder, nextOff)
	return true
}

// Snapshot children before descending: unlinking one of them changes the
// parent's version and can shift node4/node16 slots. This pass is best effort
// under concurrent writes; the routing fallback also handles remaining empty
// subtrees. At most eight radix edges can be on the recursion stack.
func (s *Session[T]) pruneEmptyARTSubtrees(parentOffset uint64, parentChar byte, off uint64) {
	if off == 0 || isLeafOffset(off) {
		return
	}
	t := s.tree
	node := (*artNode)(t.arena.GetPtr(off))
	v := node.readVersion()
	if v&(lockedBit|obsoleteBit) != 0 {
		return
	}
	var children [256]uint64
	var chars [256]byte
	count := 0
	switch node.nodeType {
	case type4:
		n := (*node4)(unsafe.Pointer(node))
		count = int(node.numEdges)
		if count > 4 {
			return
		}
		copy(children[:count], n.children[:count])
		copy(chars[:count], n.keys[:count])
	case type16:
		n := (*node16)(unsafe.Pointer(node))
		count = int(node.numEdges)
		if count > 16 {
			return
		}
		copy(children[:count], n.children[:count])
		copy(chars[:count], n.keys[:count])
	case type48:
		n := (*node48)(unsafe.Pointer(node))
		for c, pos := range n.keys {
			if pos != 0 {
				if pos > 48 {
					return
				}
				children[count], chars[count] = n.children[pos-1], byte(c)
				count++
			}
		}
	case type256:
		n := (*node256)(unsafe.Pointer(node))
		for c, child := range n.children {
			if child != 0 {
				children[count], chars[count] = child, byte(c)
				count++
			}
		}
	}
	if !node.checkOrRestart(v) {
		return
	}
	for i := 0; i < count; i++ {
		if !isLeafOffset(children[i]) {
			s.pruneEmptyARTSubtrees(off, chars[i], children[i])
		}
	}
	// Keep the root allocation (and its prefixLen == 0 invariant),
	// but downgrade an oversized root (e.g. node256 -> node4) under hysteresis.
	if parentOffset == 0 {
		if !node.upgradeToWriteLockOrRestart(node.readVersion()) {
			return
		}
		if t.rootOffset.Load() != off {
			node.unlock()
			return
		}
		if targetType, ok := downgradeTargetType(node.nodeType, node.numEdges); ok {
			if newOff := s.allocDowngradedNode(node, targetType); newOff != 0 {
				if t.rootOffset.CompareAndSwap(off, newOff) {
					node.markObsolete()
					s.retireNode(node.nodeType, off)
					return
				}
				t.arena.Free(newOff)
			}
		}
		node.unlock()
		return
	}
	parent := (*artNode)(t.arena.GetPtr(parentOffset))
	if !parent.upgradeToWriteLockOrRestart(parent.readVersion()) {
		return
	}
	defer parent.unlock()
	if t.findChildOffset(parent, parentChar) != off ||
		!node.upgradeToWriteLockOrRestart(node.readVersion()) {
		return
	}
	if node.numEdges == 0 {
		s.removeChild(parent, parentChar)
		node.markObsolete()
		s.retireNode(node.nodeType, off)
		return
	}
	// Path re-compression when only a single edge remains.
	if node.numEdges == 1 {
		if edgeChar, childOff, ok := singleChildOf(node); ok {
			if isLeafOffset(childOff) {
				s.replaceChild(parent, parentChar, childOff)
				node.markObsolete()
				s.retireNode(node.nodeType, off)
				return
			}
			child := (*artNode)(t.arena.GetPtr(childOff))
			if child.upgradeToWriteLockOrRestart(child.readVersion()) {
				newPrefixLen := int(node.prefixLen) + 1 + int(child.prefixLen)
				if newPrefixLen <= 7 {
					pLen := uint(node.prefixLen)
					var combined uint64
					if pLen > 0 {
						combined = node.prefix & (^uint64(0) << (64 - pLen*8))
					}
					combined |= uint64(edgeChar) << (56 - pLen*8)
					if cLen := uint(child.prefixLen); cLen > 0 {
						combined |= (child.prefix & (^uint64(0) << (64 - cLen*8))) >> ((pLen + 1) * 8)
					}
					// Clone child so concurrent readers that already traversed node
					// observe obsoleteBit on the old child instead of a shifted prefix.
					if newChildOff := s.cloneNodeWithPrefix(child, combined, uint8(newPrefixLen)); newChildOff != 0 {
						s.replaceChild(parent, parentChar, newChildOff)
						child.markObsolete()
						node.markObsolete()
						s.retireNode(child.nodeType, childOff)
						s.retireNode(node.nodeType, off)
						return
					}
				}
				child.unlock()
			}
		}
	}
	// Hysteresis node downgrade (256 -> 48 -> 16 -> 4).
	if targetType, ok := downgradeTargetType(node.nodeType, node.numEdges); ok {
		if newOff := s.allocDowngradedNode(node, targetType); newOff != 0 {
			s.replaceChild(parent, parentChar, newOff)
			node.markObsolete()
			s.retireNode(node.nodeType, off)
			return
		}
	}
	node.unlock()
}

func downgradeTargetType(nodeType uint8, numEdges uint16) (uint8, bool) {
	switch nodeType {
	case type256:
		if numEdges <= downgradeNode16Threshold {
			return type4, true
		}
		if numEdges <= downgradeNode48Threshold {
			return type16, true
		}
		if numEdges <= downgradeNode256Threshold {
			return type48, true
		}
	case type48:
		if numEdges <= downgradeNode16Threshold {
			return type4, true
		}
		if numEdges <= downgradeNode48Threshold {
			return type16, true
		}
	case type16:
		if numEdges <= downgradeNode16Threshold {
			return type4, true
		}
	}
	return nodeType, false
}

func singleChildOf(n *artNode) (byte, uint64, bool) {
	switch n.nodeType {
	case type4:
		n4 := (*node4)(unsafe.Pointer(n))
		return n4.keys[0], n4.children[0], n4.children[0] != 0
	case type16:
		n16 := (*node16)(unsafe.Pointer(n))
		return n16.keys[0], n16.children[0], n16.children[0] != 0
	case type48:
		n48 := (*node48)(unsafe.Pointer(n))
		if c, ok := findFloorBit(&n48.bitmap, 255); ok {
			if pos := n48.keys[c]; pos > 0 && pos <= 48 {
				return c, n48.children[pos-1], n48.children[pos-1] != 0
			}
		}
	case type256:
		n256 := (*node256)(unsafe.Pointer(n))
		if c, ok := findFloorBit(&n256.bitmap, 255); ok {
			return c, n256.children[c], n256.children[c] != 0
		}
	}
	return 0, 0, false
}

func (s *Session[T]) cloneNodeWithPrefix(child *artNode, prefix uint64, prefixLen uint8) uint64 {
	t := s.tree
	var newOff uint64
	switch child.nodeType {
	case type4:
		newOff = s.allocNode4()
		*(*node4)(t.arena.GetPtr(newOff)) = *(*node4)(unsafe.Pointer(child))
	case type16:
		newOff = s.allocNode16()
		*(*node16)(t.arena.GetPtr(newOff)) = *(*node16)(unsafe.Pointer(child))
	case type48:
		newOff = s.allocNode48()
		*(*node48)(t.arena.GetPtr(newOff)) = *(*node48)(unsafe.Pointer(child))
	case type256:
		newOff = s.allocNode256()
		*(*node256)(t.arena.GetPtr(newOff)) = *(*node256)(unsafe.Pointer(child))
	default:
		return 0
	}
	dst := (*artNode)(t.arena.GetPtr(newOff))
	dst.prefix = prefix
	dst.prefixLen = prefixLen
	atomic.StoreUint64(&dst.version, 0)
	return newOff
}

func (s *Session[T]) allocDowngradedNode(node *artNode, targetType uint8) uint64 {
	var chars [downgradeNode256Threshold]byte
	var children [downgradeNode256Threshold]uint64
	count := 0

	switch node.nodeType {
	case type16:
		n16 := (*node16)(unsafe.Pointer(node))
		count = int(node.numEdges)
		if count > downgradeNode256Threshold {
			return 0
		}
		copy(chars[:count], n16.keys[:count])
		copy(children[:count], n16.children[:count])
	case type48:
		n48 := (*node48)(unsafe.Pointer(node))
		for w := 0; w < 4; w++ {
			for m := n48.bitmap[w]; m != 0; m &= m - 1 {
				if count >= downgradeNode256Threshold {
					return 0
				}
				c := byte(w<<6 + bits.TrailingZeros64(m))
				pos := n48.keys[c]
				chars[count] = c
				children[count] = n48.children[pos-1]
				count++
			}
		}
	case type256:
		n256 := (*node256)(unsafe.Pointer(node))
		for w := 0; w < 4; w++ {
			for m := n256.bitmap[w]; m != 0; m &= m - 1 {
				if count >= downgradeNode256Threshold {
					return 0
				}
				c := byte(w<<6 + bits.TrailingZeros64(m))
				chars[count] = c
				children[count] = n256.children[c]
				count++
			}
		}
	default:
		return 0
	}

	var maxChar byte
	if count > 0 {
		maxChar = chars[count-1]
	}
	hdr := artNode{
		prefix:    node.prefix,
		numEdges:  uint16(count),
		nodeType:  targetType,
		prefixLen: node.prefixLen,
		maxChar:   maxChar,
	}

	t := s.tree
	switch targetType {
	case type4:
		newOff := s.allocNode4()
		n4 := (*node4)(t.arena.GetPtr(newOff))
		n4.header = hdr
		copy(n4.keys[:count], chars[:count])
		copy(n4.children[:count], children[:count])
		return newOff
	case type16:
		newOff := s.allocNode16()
		n16 := (*node16)(t.arena.GetPtr(newOff))
		n16.header = hdr
		copy(n16.keys[:count], chars[:count])
		copy(n16.children[:count], children[:count])
		return newOff
	case type48:
		newOff := s.allocNode48()
		n48 := (*node48)(t.arena.GetPtr(newOff))
		n48.header = hdr
		for i := 0; i < count; i++ {
			c := chars[i]
			n48.keys[c] = byte(i + 1)
			n48.children[i] = children[i]
			n48.bitmap[c>>6] |= uint64(1) << (c & 63)
		}
		n48.freeMask = node48FullFreeMask &^ ((uint64(1) << count) - 1)
		return newOff
	}
	return 0
}

func (s *Session[T]) tryUnlinkLeaf(off uint64, leaf *borderNode[T]) bool {
	t := s.tree
	if off == t.leafHeadOffset {
		return false
	}

	parentOff, char, found := t.findParentOfLeaf(leaf.fenceKey, off)
	if !found || parentOff == 0 {
		return false
	}
	parent := (*artNode)(t.arena.GetPtr(parentOff))
	if !parent.upgradeToWriteLockOrRestart(parent.readVersion()) {
		return false
	}
	defer parent.unlock()
	if t.findChildOffset(parent, char) != tagLeafOffset(off) {
		return false
	}
	prevOff := atomic.LoadUint64(&leaf.prevOffset)
	nextOff := atomic.LoadUint64(&leaf.nextOffset)
	if prevOff == 0 {
		return false
	}
	prev := (*borderNode[T])(t.arena.GetPtr(prevOff))
	if !prev.tryLock() {
		return false
	}
	defer prev.unlock()
	if !leaf.tryLock() {
		return false
	}
	retired := false
	defer func() {
		if !retired {
			leaf.unlock()
		}
	}()
	if leaf.count != 0 {
		return false
	}
	var next *borderNode[T]
	if nextOff != 0 {
		next = (*borderNode[T])(t.arena.GetPtr(nextOff))
		if !next.tryLock() {
			return false
		}
		defer next.unlock()
	}

	if atomic.LoadUint64(&leaf.prevOffset) != prevOff ||
		atomic.LoadUint64(&leaf.nextOffset) != nextOff ||
		atomic.LoadUint64(&prev.nextOffset) != off ||
		(next != nil && atomic.LoadUint64(&next.prevOffset) != off) {
		return false
	}
	atomic.StoreUint64(&prev.nextOffset, nextOff)
	if next != nil {
		atomic.StoreUint64(&next.prevOffset, prevOff)
	}
	s.removeChild(parent, char)
	t.artNeedsPrune.Store(true)
	v := atomic.LoadUint64(&leaf.version)
	atomic.StoreUint64(&leaf.version, (v&^lockedBit)|obsoleteBit)
	retired = true
	s.retireNode(typeBorder, off)
	return true
}

func (s *Session[T]) removeChild(n *artNode, char byte) {
	defer s.refreshNodeBounds(n)
	switch n.nodeType {
	case type4:
		n4 := (*node4)(unsafe.Pointer(n))
		for i := uint16(0); i < n.numEdges; i++ {
			if n4.keys[i] == char {
				copy(n4.keys[i:], n4.keys[i+1:n.numEdges])
				copy(n4.children[i:], n4.children[i+1:n.numEdges])

				n4.keys[n.numEdges-1] = 0
				n4.children[n.numEdges-1] = 0
				n.numEdges--
				return
			}
		}

	case type16:
		n16 := (*node16)(unsafe.Pointer(n))
		if idx, found := findKeyNode16(&n16.keys, n.numEdges, char); found {
			copy(n16.keys[idx:], n16.keys[idx+1:n.numEdges])
			copy(n16.children[idx:], n16.children[idx+1:n.numEdges])
			n16.keys[n.numEdges-1] = 0
			n16.children[n.numEdges-1] = 0
			n.numEdges--
		}

	case type48:
		n48 := (*node48)(unsafe.Pointer(n))
		pos := n48.keys[char]
		if pos > 0 {
			n48.bitmap[char>>6] &^= uint64(1) << (char & 63)
			n48.keys[char] = 0
			n48.children[pos-1] = 0
			n48.freeMask |= uint64(1) << (pos - 1)
			n.numEdges--
		}

	case type256:
		n256 := (*node256)(unsafe.Pointer(n))
		if n256.children[char] != 0 {
			n256.bitmap[char>>6] &^= uint64(1) << (char & 63)
			n256.children[char] = 0
			n.numEdges--
		}
	}
}
func (s *Session[T]) refreshNodeBounds(n *artNode) {
	if n.numEdges == 0 {
		n.maxChar = 0
		return
	}
	switch n.nodeType {
	case type4:
		node := (*node4)(unsafe.Pointer(n))
		n.maxChar = node.keys[n.numEdges-1]
	case type16:
		node := (*node16)(unsafe.Pointer(n))
		n.maxChar = node.keys[n.numEdges-1]
	case type48:
		node := (*node48)(unsafe.Pointer(n))
		if c, ok := findFloorBit(&node.bitmap, 255); ok {
			n.maxChar = c
		}
	case type256:
		node := (*node256)(unsafe.Pointer(n))
		if c, ok := findFloorBit(&node.bitmap, 255); ok {
			n.maxChar = c
		}
	}
}
