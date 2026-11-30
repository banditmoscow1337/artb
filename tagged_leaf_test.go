package artb

import (
	"math"
	"testing"

	"github.com/banditmoscow1337/arena"
)

func TestTaggedLeaf_SplitAndPrune(t *testing.T) {
	// 1. Verify tagged pointer helpers, including offsets > 4 GiB.
	for _, off := range []uint64{
		64,
		1024,
		(uint64(1) << 32) + 128,
		(uint64(1) << 36) + 4096,
		(uint64(1) << 48) - 64,
	} {
		if isLeafOffset(off) {
			t.Fatalf("raw offset %#x unexpectedly tagged", off)
		}
		tagged := tagLeafOffset(off)
		if !isLeafOffset(tagged) {
			t.Fatalf("tagLeafOffset(%#x) = %#x not recognized as leaf", off, tagged)
		}
		if got := untagLeafOffset(tagged); got != off {
			t.Fatalf("untagLeafOffset(%#x) = %#x, want %#x", tagged, got, off)
		}
	}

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

	// 2. Exercise all insertARTIndex branches directly on controlled border nodes:
	// - empty slot (childOffset == 0)
	// - tagged leaf conflict with cp == 0 (byte 1 differs)
	// - tagged leaf conflict with cp == 6 (only last byte differs)
	// - inner node prefix split (cp < child.prefixLen)
	// - boundary fence keys: 1, math.MaxUint64-1, math.MaxUint64
	// - duplicate fenceKey replacement (existingKey == key)
	fences := []uint64{
		1,
		0x1001000000000000,
		0x1002000000000000,
		0x2020202020202001,
		0x2020202020202002,
		0x2020209900000000,
		math.MaxUint64 - 1,
		math.MaxUint64,
	}

	// Link border nodes in ascending fenceKey order starting from leafHeadOffset (fenceKey == 0).
	offsets := make(map[uint64]uint64, len(fences))
	prevOff := tree.leafHeadOffset
	for _, fence := range fences {
		off := s.allocBorderNode()
		n := (*borderNode[uint64])(tree.arena.GetPtr(off))
		n.fenceKey = fence
		n.prevOffset = prevOff
		prev := (*borderNode[uint64])(tree.arena.GetPtr(prevOff))
		prev.nextOffset = off
		prevOff = off

		offsets[fence] = off
		s.insertARTIndex(fence, off)
	}

	// Verify root child for byte 0x00 (fence == 1) is a direct tagged leaf pointer.
	root := (*artNode)(tree.arena.GetPtr(tree.getRootOffset()))
	if got := tree.findChildOffset(root, 0x00); got != tagLeafOffset(offsets[1]) {
		t.Fatalf("root[0x00] = %#x, want tagged leaf %#x", got, tagLeafOffset(offsets[1]))
	}

	// Verify routing across all fences, 0, MaxUint64, and neighboring probes.
	checkRoutes(t, tree, fences)

	// Exercise duplicate fenceKey replacement (existingKey == key) on a tagged leaf slot.
	s.insertARTIndex(1, offsets[1])
	checkRoutes(t, tree, fences)

	// 3. Exercise tryUnlinkLeaf + PruneEmptyLeaves on tagged leaves.
	// Populate one key per leaf so we can selectively empty and prune specific leaves.
	s.ReplaceOrInsert(0, 100)
	for i, fence := range fences {
		s.ReplaceOrInsert(fence, uint64(200+i))
	}

	// Delete keys from a middle leaf (cp==6 split branch) and the MaxUint64 leaf.
	toPrune := []uint64{0x2020202020202001, math.MaxUint64}
	for _, k := range toPrune {
		if !s.Delete(k) {
			t.Fatalf("Delete(%#x) failed", k)
		}
	}

	s.PruneEmptyLeaves()

	for _, k := range toPrune {
		if _, _, found := tree.findParentOfLeaf(k, offsets[k]); found {
			t.Fatalf("pruned tagged leaf for fence %#x still indexed in ART", k)
		}
		if _, ok := s.Get(k); ok {
			t.Fatalf("deleted key %#x still found after prune", k)
		}
	}

	// Surviving leaves (including fence 0 and MaxUint64-1) must route and read cleanly.
	checkRoutes(t, tree, fences)
	if v, ok := s.Get(0); !ok || v != 100 {
		t.Fatalf("Get(0) = (%d, %v), want (100, true)", v, ok)
	}
	if v, ok := s.Get(math.MaxUint64 - 1); !ok || v != 206 {
		t.Fatalf("Get(MaxUint64-1) = (%d, %v), want (206, true)", v, ok)
	}
}
