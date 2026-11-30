package artb

import (
	"math"
	"sync/atomic"
	"unsafe"

	"github.com/banditmoscow1337/arena"
)

// alloc allocates size bytes from the tree's backing arena and returns its
// byte offset. It panics if size exceeds one arena region or if the arena
// returns an allocation error. Intended for low-level extensions and tests.
func (s *Session[T]) alloc(size uint64) uint64 {
	if size == 0 {
		return 0
	}
	if size > arena.RegionSize-arena.HeaderSize {
		panic("artb: allocation exceeds one arena region")
	}
	off, err := s.tree.arena.Alloc(size)
	if err != nil {
		panic(err)
	}
	return off
}

func (s *Session[T]) allocBorderNode() uint64 {
	off := s.alloc(uint64(unsafe.Sizeof(borderNode[T]{})))
	node := (*borderNode[T])(s.tree.arena.GetPtr(off))
	atomic.StoreUint64(&node.version, 0)
	node.nextOffset = 0
	node.prevOffset = 0
	node.count = 0
	node.fenceKey = 0

	for i := range node.keys {
		node.keys[i] = math.MaxUint64
	}
	return off
}

func (s *Session[T]) allocNode4() uint64 {
	off := s.alloc(uint64(unsafe.Sizeof(node4{})))
	n := (*node4)(s.tree.arena.GetPtr(off))
	n.header = artNode{nodeType: type4}
	clear(n.keys[:])
	clear(n.children[:])
	return off
}

func (s *Session[T]) allocNode16() uint64 {
	off := s.alloc(uint64(unsafe.Sizeof(node16{})))
	n := (*node16)(s.tree.arena.GetPtr(off))
	n.header = artNode{nodeType: type16}
	clear(n.keys[:])
	clear(n.children[:])
	return off
}

func (s *Session[T]) allocNode48() uint64 {
	off := s.alloc(uint64(unsafe.Sizeof(node48{})))
	n := (*node48)(s.tree.arena.GetPtr(off))
	n.header = artNode{nodeType: type48}
	n.bitmap = [4]uint64{}
	n.freeMask = node48FullFreeMask
	clear(n.keys[:])
	clear(n.children[:])
	return off
}

func (s *Session[T]) allocNode256() uint64 {
	off := s.alloc(uint64(unsafe.Sizeof(node256{})))
	n := (*node256)(s.tree.arena.GetPtr(off))
	n.header = artNode{nodeType: type256}
	n.bitmap = [4]uint64{}
	clear(n.children[:])
	return off
}

// retireNode buffers an arena node offset of the given internal nodeType for
// deferred HEBR reclamation. Intended for low-level tree maintenance.
func (s *Session[T]) retireNode(nodeType uint8, offset uint64) {
	s.localNodes[nodeType][s.localCount[nodeType]] = offset
	s.localCount[nodeType]++
	if s.localCount[nodeType] == sessionGarbageLimit {
		s.flushNodes()
	}
}

func (s *Session[T]) flushNodes() {
	for i := uint8(0); i < 5; i++ {
		if s.localCount[i] > 0 {
			s.tree.hebr.retireNodeBatch(i, s.localNodes[i][:s.localCount[i]])
			s.localCount[i] = 0
		}
	}
}

// FlushAndReclaim publishes this session's buffered retired nodes to HEBR and,
// when the session is not inside a Begin/End pinned batch, immediately drives
// epoch reclamation back to the arena.
func (s *Session[T]) FlushAndReclaim() {
	s.flushNodes()
	if s.pinDepth == 0 {
		s.tree.Reclaim()
	}
}

// Begin pins the session's HEBR epoch for a batch of pinned operations
// ([Session.GetPinned], [Session.ReplaceOrInsertPinned], [Session.DeletePinned]).
// Calls may be nested and must be balanced with [Session.End].
func (s *Session[T]) Begin() {
	if s.pinDepth == 0 {
		ep := s.tree.hebr.pin(s.handle)

		if ep != s.pinnedEpoch {
			s.resetLeafCache()
		}
		s.pinnedEpoch = ep
	}
	s.pinDepth++
}

// End decrements the pin depth started by [Session.Begin] and unpins the
// session's HEBR epoch when the depth reaches zero. End panics if called
// without a matching Begin.
func (s *Session[T]) End() {
	if s.pinDepth == 0 {
		panic("artb: End without Begin")
	}
	s.pinDepth--
	if s.pinDepth == 0 {
		s.tree.hebr.unpin(s.handle)
	}
}

func (s *Session[T]) resetLeafCache() {
	s.lastLeafOffset, s.lastMinKey, s.lastMaxKey = 0, 0, 0
	s.readCursor.offset = 0
}

func (s *Session[T]) cacheLeafBounds(offset uint64, minKey, maxKey uint64) {
	s.lastLeafOffset = offset
	s.lastMinKey = minKey
	s.lastMaxKey = maxKey
}

// Close flushes any buffered retired nodes, releases the HEBR handle, and
// returns the session to the tree's pool. Close panics if called inside an
// active [Session.Begin] / [Session.End] batch and is safe to call more than
// once.
func (s *Session[T]) Close() {
	if s.pinDepth != 0 {
		panic("artb: Close during a pinned batch")
	}
	if s.handle == nil {
		return
	}
	s.flushNodes()
	s.resetLeafCache()
	s.pinnedEpoch = 0
	s.tree.hebr.releaseHandle(s.handle)
	s.handle = nil
	s.sizeShard = nil
	s.tree.sessionPool.Put(s)
}
