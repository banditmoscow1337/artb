package artb

import (
	"math"
	"math/rand"
	"testing"
	"unsafe"

	"github.com/banditmoscow1337/arena"
)

func TestAddChild_RollbackPreservesMaxChar(t *testing.T) {
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	defer s.Close()

	const parentChar byte = 7
	parentOff := s.allocNode4()
	nodeOff := s.allocNode4()
	parent := (*artNode)(tree.arena.GetPtr(parentOff))
	if !parent.upgradeToWriteLockOrRestart(parent.readVersion()) {
		t.Fatal("failed to lock parent")
	}
	if _, restart := s.addChild(0, 0, 0, parentOff, parentChar, nodeOff); restart {
		t.Fatal("unexpected restart linking initial child to parent")
	}
	parent.unlock()

	makeStaleParentVersion := func() uint64 {
		stale := parent.readVersion()
		if !parent.upgradeToWriteLockOrRestart(stale) {
			t.Fatal("failed to bump parent version")
		}
		parent.unlock()
		return stale
	}

	assertRollbackAndGrow := func(name string, fillFrom, fillCount int, wantOldType, wantNewType uint8) {
		t.Helper()
		node := (*artNode)(tree.arena.GetPtr(nodeOff))
		if node.nodeType != wantOldType {
			t.Fatalf("%s: got nodeType %d, want %d", name, node.nodeType, wantOldType)
		}

		// Fill node to capacity using chars in [10, 10+fillCount-1].
		if !node.upgradeToWriteLockOrRestart(node.readVersion()) {
			t.Fatalf("%s: failed to lock node for fill", name)
		}
		for i := fillFrom; i < fillCount; i++ {
			ch := byte(10 + i)
			newOff, restart := s.addChild(parentOff, parentChar, parent.readVersion(), nodeOff, ch, uint64(1000+i))
			if restart || newOff != nodeOff {
				t.Fatalf("%s: unexpected growth/restart at edge %d (restart=%v)", name, i, restart)
			}
		}
		wantMax := byte(10 + fillCount - 1)
		if node.maxChar != wantMax || int(node.numEdges) != fillCount {
			t.Fatalf("%s: pre-rollback maxChar=%d edges=%d, want maxChar=%d edges=%d",
				name, node.maxChar, node.numEdges, wantMax, fillCount)
		}

		// Trigger growth rollback with char > maxChar using a stale parent version.
		staleVer := makeStaleParentVersion()
		if newOff, restart := s.addChild(parentOff, parentChar, staleVer, nodeOff, 250, 9999); !restart || newOff != 0 {
			t.Fatalf("%s: expected rollback on high char, got off=%d restart=%v", name, newOff, restart)
		}
		if node.maxChar != wantMax || int(node.numEdges) != fillCount {
			t.Fatalf("%s: high-char rollback corrupted maxChar=%d edges=%d, want maxChar=%d edges=%d",
				name, node.maxChar, node.numEdges, wantMax, fillCount)
		}

		// Now succeed with fresh parent version and verify maxChar on the grown node.
		growChar := byte(10 + fillCount)
		grownOff, restart := s.addChild(parentOff, parentChar, parent.readVersion(), nodeOff, growChar, uint64(2000+fillCount))
		if restart || grownOff == 0 || grownOff == nodeOff {
			t.Fatalf("%s: expected successful growth, got off=%d restart=%v", name, grownOff, restart)
		}
		grown := (*artNode)(tree.arena.GetPtr(grownOff))
		if grown.nodeType != wantNewType {
			t.Fatalf("%s: grown nodeType=%d, want %d", name, grown.nodeType, wantNewType)
		}
		if grown.maxChar != growChar || int(grown.numEdges) != fillCount+1 {
			t.Fatalf("%s: grown maxChar=%d edges=%d, want maxChar=%d edges=%d",
				name, grown.maxChar, grown.numEdges, growChar, fillCount+1)
		}
		grown.unlock()
		nodeOff = grownOff
	}

	assertRollbackAndGrow("node4->node16", 0, 4, type4, type16)
	assertRollbackAndGrow("node16->node48", 5, 16, type16, type48)
	assertRollbackAndGrow("node48->node256", 17, 48, type48, type256)
}

func TestArenaSizeClassFit(t *testing.T) {
	if got := unsafe.Sizeof(artNode{}); got != 24 {
		t.Fatalf("sizeof(artNode) = %d, want 24", got)
	}
	if got := unsafe.Sizeof(node4{}); got > 64 {
		t.Fatalf("sizeof(node4) = %d, want <= 64 (1 cache line)", got)
	}
	if got := uint64(unsafe.Sizeof(node4{})) + arena.HeaderSize; got > 128 {
		t.Fatalf("node4 + arena.HeaderSize = %d, exceeds 128 B arena class", got)
	}
	if got := uint64(unsafe.Sizeof(node16{})) + arena.HeaderSize; got > 272 {
		t.Fatalf("node16 + arena.HeaderSize = %d, exceeds 272 B arena class", got)
	}
	if got := uint64(unsafe.Sizeof(node48{})) + arena.HeaderSize; got > 1088 {
		t.Fatalf("node48 + arena.HeaderSize = %d, exceeds 1088 B arena class", got)
	}
	if got := uint64(unsafe.Sizeof(node256{})) + arena.HeaderSize; got > 2176 {
		t.Fatalf("node256 + arena.HeaderSize = %d, exceeds 2176 B arena class", got)
	}
	if got := uint64(unsafe.Sizeof(borderNode[uint64]{})) + arena.HeaderSize; got > 1088 {
		t.Fatalf("borderNode[uint64] + arena.HeaderSize = %d, exceeds 1088 B arena class", got)
	}
	if got := uint64(unsafe.Sizeof(borderNode[[16]byte]{})) + arena.HeaderSize; got > 1600 {
		t.Fatalf("borderNode[[16]byte] + arena.HeaderSize = %d, exceeds 1600 B arena class", got)
	}
}

func TestNodeBitmap_FloorAndBounds(t *testing.T) {
	// 1. Property-based check of findFloorBit vs linear scan over all 256 bytes.
	rng := rand.New(rand.NewSource(42))
	for trial := 0; trial < 200; trial++ {
		var bm [4]uint64
		var present [256]bool
		for b := 0; b < 256; b++ {
			if (trial == 0 && (b == 0 || b == 63 || b == 64 || b == 127 || b == 128 || b == 191 || b == 192 || b == 255)) ||
				(trial > 0 && rng.Intn(100) < (trial%100)) {
				present[b] = true
				bm[b>>6] |= uint64(1) << (uint(b) & 63)
			}
		}
		for q := 0; q < 256; q++ {
			wantChar := byte(0)
			wantOK := false
			for c := q; c >= 0; c-- {
				if present[c] {
					wantChar = byte(c)
					wantOK = true
					break
				}
			}
			gotChar, gotOK := findFloorBit(&bm, byte(q))
			if gotOK != wantOK || (wantOK && gotChar != wantChar) {
				t.Fatalf("trial %d query %d: findFloorBit = (%d, %v), want (%d, %v)", trial, q, gotChar, gotOK, wantChar, wantOK)
			}
		}
	}

	// 2. End-to-end node48 and node256 add/remove/freeMask/findFloorChild/maxChar verification.
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()
	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	defer s.Close()

	verifyNode := func(node *artNode, model map[byte]uint64) {
		t.Helper()
		v := node.readVersion()
		wantMax := byte(0)
		for c := range model {
			if c > wantMax {
				wantMax = c
			}
		}
		if node.maxChar != wantMax {
			t.Fatalf("nodeType=%d maxChar=%d, want %d", node.nodeType, node.maxChar, wantMax)
		}
		for q := 0; q < 256; q++ {
			var wantOff uint64
			var wantChar byte
			for c := q; c >= 0; c-- {
				if off, ok := model[byte(c)]; ok {
					wantOff, wantChar = off, byte(c)
					break
				}
			}
			gotOff, gotChar, restart := tree.findFloorChild(node, byte(q), v)
			if restart {
				t.Fatalf("unexpected restart for query %d", q)
			}
			if gotOff != wantOff || (wantOff != 0 && gotChar != wantChar) {
				t.Fatalf("nodeType=%d query %d: findFloorChild=(%d, %d), want (%d, %d)", node.nodeType, q, gotOff, gotChar, wantOff, wantChar)
			}
		}
	}

	// Test node48 with add + remove + freeMask reuse.
	n48Off := s.allocNode48()
	n48 := (*artNode)(tree.arena.GetPtr(n48Off))
	model48 := make(map[byte]uint64)
	for _, c := range []byte{0, 5, 63, 64, 127, 128, 191, 192, 200, 255} {
		off := uint64(1000) + uint64(c)
		s.addChild(0, 0, 0, n48Off, c, off)
		model48[c] = off
	}
	verifyNode(n48, model48)
	for _, c := range []byte{255, 64, 0, 128} {
		s.removeChild(n48, c)
		delete(model48, c)
		verifyNode(n48, model48)
	}
	for _, c := range []byte{1, 65, 254} {
		off := uint64(2000) + uint64(c)
		s.addChild(0, 0, 0, n48Off, c, off)
		model48[c] = off
	}
	verifyNode(n48, model48)

	// Test node256 with add + remove.
	n256Off := s.allocNode256()
	n256 := (*artNode)(tree.arena.GetPtr(n256Off))
	model256 := make(map[byte]uint64)
	for i := 0; i < 256; i += 3 {
		c := byte(i)
		off := uint64(3000) + uint64(c)
		s.addChild(0, 0, 0, n256Off, c, off)
		model256[c] = off
	}
	verifyNode(n256, model256)
	for i := 0; i < 256; i += 6 {
		c := byte(i)
		s.removeChild(n256, c)
		delete(model256, c)
	}
	verifyNode(n256, model256)
}

func TestNode16_FindFloorChild(t *testing.T) {
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, _ := New[uint64](a)
	s := tree.NewSession()
	defer s.Close()

	n16Off := s.allocNode16()
	n16 := (*artNode)(tree.arena.GetPtr(n16Off))
	model := make(map[byte]uint64)

	verify := func() {
		t.Helper()
		v := n16.readVersion()
		for q := 0; q < 256; q++ {
			var wantOff uint64
			var wantChar byte
			for c := q; c >= 0; c-- {
				if off, ok := model[byte(c)]; ok {
					wantOff, wantChar = off, byte(c)
					break
				}
			}
			gotOff, gotChar, restart := tree.findFloorChild(n16, byte(q), v)
			if restart {
				t.Fatalf("unexpected restart for query %d", q)
			}
			if gotOff != wantOff || (wantOff != 0 && gotChar != wantChar) {
				t.Fatalf("edges=%d query=%d: findFloorChild=(%d, %d), want (%d, %d)",
					n16.numEdges, q, gotOff, gotChar, wantOff, wantChar)
			}
		}
	}

	// Empty node16.
	verify()

	// Insert 16 keys in non-sorted order (including boundary bytes 0 and 255).
	keys := []byte{128, 5, 250, 64, 0, 255, 17, 200, 99, 12, 180, 42, 77, 145, 222, 33}
	for i, c := range keys {
		off := uint64(4000) + uint64(i)
		s.addChild(0, 0, 0, n16Off, c, off)
		model[c] = off
		verify()
	}

	// Remove a mix of boundary and interior keys and re-verify after each removal.
	for _, c := range []byte{0, 255, 99, 5, 180, 128} {
		s.removeChild(n16, c)
		delete(model, c)
		verify()
	}
}

func TestLeaf_SentinelInvariant(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	session := tree.NewSession()
	defer session.Close()

	// Insert 64 items to fill leaf, then delete half to test sentinel restoration
	for i := 0; i < 64; i++ {
		ReplaceOrInsert(session, i, i)
	}

	for i := 32; i < 64; i++ {
		Delete(session, i)
	}

	// Inspect the root leaf directly
	leaf := (*borderNode[int])(a.GetPtr(tree.leafHeadOffset))
	if leaf.count != 32 {
		t.Fatalf("expected count 32, got %d", leaf.count)
	}

	for i := 32; i < 64; i++ {
		if leaf.keys[i] != math.MaxUint64 {
			t.Fatalf("sentinel invariant violated at slot %d: got %x", i, leaf.keys[i])
		}
	}
}

func TestCacheLinePaddingWith64BitOffsets(t *testing.T) {
	var tree AdaptiveRadixTree[uint64]
	if gap := unsafe.Offsetof(tree.sizeShards) - unsafe.Offsetof(tree.rootOffset); gap != cacheLineSize {
		t.Fatalf("root and sizeShards are %d bytes apart, want %d", gap, cacheLineSize)
	}
	if unsafe.Sizeof(sizeShard{}) != cacheLineSize {
		t.Fatalf("sizeShard size = %d, want %d", unsafe.Sizeof(sizeShard{}), cacheLineSize)
	}
	var manager hebrManager[uint64]
	if gap := unsafe.Offsetof(manager.garbageCount) - unsafe.Offsetof(manager.globalEpoch); gap != cacheLineSize {
		t.Fatalf("epoch and garbage count are %d bytes apart, want %d", gap, cacheLineSize)
	}
	if gap := unsafe.Offsetof(manager.reclaimMu) - unsafe.Offsetof(manager.headHandle); gap != cacheLineSize {
		t.Fatalf("handle list and reclaimer are %d bytes apart, want %d", gap, cacheLineSize)
	}
	if gap := unsafe.Offsetof(manager.handlePool) - unsafe.Offsetof(manager.reclaimMu); gap != cacheLineSize {
		t.Fatalf("reclaimer and handle pool are %d bytes apart, want %d", gap, cacheLineSize)
	}
	if gap := unsafe.Offsetof(manager.shards) - unsafe.Offsetof(manager.handlePool) - unsafe.Sizeof(manager.handlePool); gap < cacheLineSize {
		t.Fatalf("handle pool and first shard have only %d bytes of separation", gap)
	}
	var shard ebrShard[uint64]
	activeEnd := unsafe.Offsetof(shard.retiredNodes) + unsafe.Sizeof(shard.retiredNodes)
	if gap := unsafe.Sizeof(shard) - activeEnd; gap < cacheLineSize {
		t.Fatalf("adjacent shard fields have only %d bytes of separation", gap)
	}
	if unsafe.Sizeof(shard)%cacheLineSize != 0 || unsafe.Sizeof(hebrHandle{})%cacheLineSize != 0 {
		t.Fatal("HEBR structures no longer occupy whole cache lines")
	}
	if arena.HeaderSize != 16 || unsafe.Offsetof(artNode{}.prefix)%8 != 0 || unsafe.Sizeof(artNode{}) != 24 {
		t.Fatal("arena header or ART offsets lost 8-byte alignment")
	}
}

func TestWriteLockRejectsLockedAndObsolete(t *testing.T) {
	for _, version := range []uint64{lockedBit, obsoleteBit, lockedBit | obsoleteBit} {
		n := artNode{version: version}
		if n.upgradeToWriteLockOrRestart(version) {
			t.Errorf("write lock accepted version=%d", version)
		}
	}
}
