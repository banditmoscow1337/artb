package artb

import (
	"math"
	"math/rand"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/banditmoscow1337/arena"
)

// TestTree_Range_Correctness tests exact bounds, empty sets,
// and early termination during range scans.
func TestTree_Range_Correctness(t *testing.T) {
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

	// Insert keys [100, 200, 300, 400, 500]
	keys := []uint64{100, 200, 300, 400, 500}
	for _, k := range keys {
		session.ReplaceOrInsert(k, int(k))
	}

	// Test 1: Range within exact bounds [200, 400)
	var collected []int
	session.Range(200, 400, func(vals []int) bool {
		collected = append(collected, vals...)
		return true
	})
	// Range acts as [start, end) so 400 is excluded.
	if len(collected) != 2 || collected[0] != 200 || collected[1] != 300 {
		t.Fatalf("Range expected [200, 300], got %v", collected)
	}

	// Test 2: Early exit (yield returns false)
	collected = nil
	session.Range(100, 500, func(vals []int) bool {
		collected = append(collected, vals[0])
		return false // Stop immediately after first batch/value
	})
	if len(collected) != 1 || collected[0] != 100 {
		t.Fatalf("Expected early exit with [100], got %v", collected)
	}

	// Test 3: GreaterThan (startKey = 300)
	collected = nil
	session.GreaterThan(300, func(vals []int) bool {
		collected = append(collected, vals...)
		return true
	})
	if len(collected) != 2 || collected[0] != 400 || collected[1] != 500 {
		t.Fatalf("GreaterThan expected [400, 500], got %v", collected)
	}

	// Test 4: LessThan (endKey = 300)
	collected = nil
	session.LessThan(300, func(vals []int) bool {
		collected = append(collected, vals...)
		return true
	})
	if len(collected) != 2 || collected[0] != 100 || collected[1] != 200 {
		t.Fatalf("LessThan expected [100, 200], got %v", collected)
	}
}

func TestScanForwardBoundsAndEmptyLeaves(t *testing.T) {
	tree, s := newScanTree(t)
	const size = 4096
	for _, i := range rand.New(rand.NewSource(1337)).Perm(size) {
		key := uint64(i * 3)
		s.ReplaceOrInsert(key, key)
	}
	s.ReplaceOrInsert(math.MaxUint64-1, math.MaxUint64-1)
	s.ReplaceOrInsert(math.MaxUint64, math.MaxUint64)
	var live []uint64
	for i := 0; i < size; i++ {
		key := uint64(i * 3)
		if i >= 1024 && i < 2048 {
			if !s.Delete(key) {
				t.Fatalf("delete %d failed", key)
			}
		} else {
			live = append(live, key)
		}
	}
	live = append(live, math.MaxUint64-1, math.MaxUint64)

	for _, stage := range []string{"before_prune", "after_prune"} {
		if stage == "after_prune" {
			s.PruneEmptyLeaves()
		}
		t.Run(stage, func(t *testing.T) {
			head := (*borderNode[uint64])(tree.arena.GetPtr(tree.leafHeadOffset))
			next := atomic.LoadUint64(&head.nextOffset)
			if next == 0 {
				t.Fatal("expected multiple leaves")
			}
			fence := (*borderNode[uint64])(tree.arena.GetPtr(next)).fenceKey
			cases := []struct {
				name       string
				start, end uint64
				unbounded  bool
			}{
				{"all_bounded", 0, math.MaxUint64, false},
				{"all_greater", 1, 0, true},
				{"partial_leaves", 997, 10103, false},
				{"empty_span", 3072, 6144, false},
				{"equal_bounds", 7, 7, false},
				{"reversed_bounds", 8, 7, false},
				{"end_at_fence", 0, fence, false},
				{"start_at_fence", fence, 7000, false},
				{"around_fence", fence - 1, fence + 1, false},
				{"max_only", math.MaxUint64, 0, true},
				{"exclude_max", math.MaxUint64 - 1, math.MaxUint64, false},
				{"empty_tail", 15000, math.MaxUint64 - 1, false},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					var want, got []uint64
					for _, key := range live {
						if key >= tc.start && (tc.unbounded || key < tc.end) {
							want = append(want, key)
						}
					}
					yield := func(vals []uint64) bool {
						if len(vals) == 0 || len(vals) > len(s.scanBatch) {
							t.Fatalf("invalid batch length %d", len(vals))
						}
						got = append(got, vals...)
						return true
					}
					if tc.unbounded {
						s.GreaterThan(tc.start-1, yield)
					} else if tc.start == 0 {
						s.LessThan(tc.end, yield)
					} else {
						s.Range(tc.start, tc.end, yield)
					}
					if !slices.Equal(got, want) {
						t.Fatalf("scan mismatch: got %d values, want %d; got=%v", len(got), len(want), got)
					}
				})
			}
		})
	}
}

func TestScanForwardCallbackPrunesSuccessor(t *testing.T) {
	tree, s := newScanTree(t)
	const size = 4096
	for key := uint64(0); key < size; key++ {
		s.ReplaceOrInsert(key, key)
	}
	writer := tree.NewSession()
	defer writer.Close()
	removed := make(map[uint64]bool)
	var got []uint64
	calls := 0
	s.Range(0, size, func(vals []uint64) bool {
		got = append(got, vals...)
		calls++
		if calls != 1 {
			return true
		}
		// The scanner has saved this successor, but has not read its values.
		off := tree.locateLeaf(vals[len(vals)-1] + 1)
		leaf := (*borderNode[uint64])(tree.arena.GetPtr(off))
		keys := append([]uint64(nil), leaf.keys[:leaf.count]...)
		if len(keys) == 0 || keys[0] <= vals[len(vals)-1] {
			t.Fatal("expected the next unvisited leaf")
		}
		for _, key := range keys {
			if !writer.Delete(key) {
				t.Fatalf("delete %d failed", key)
			}
			removed[key] = true
		}
		writer.PruneEmptyLeaves()
		if atomic.LoadUint64(&leaf.version)&obsoleteBit == 0 {
			t.Fatal("successor was not unlinked")
		}
		// Reinsert inside the removed interval, now owned by its predecessor.
		// Restarting must find it without repeating already delivered values.
		key := keys[len(keys)/2]
		writer.ReplaceOrInsert(key, key)
		delete(removed, key)
		return true
	})
	var want []uint64
	for key := uint64(0); key < size; key++ {
		if !removed[key] {
			want = append(want, key)
		}
	}
	if calls < 2 || !slices.Equal(got, want) {
		t.Fatalf("restart mismatch: calls=%d, got %d values, want %d; got=%v", calls, len(got), len(want), got)
	}
}

func TestScanForwardEarlyStopAndCopy(t *testing.T) {
	_, s := newScanTree(t)
	for key := uint64(0); key < 4096; key++ {
		s.ReplaceOrInsert(key, key)
	}
	calls := 0
	s.Range(0, 4096, func(vals []uint64) bool {
		calls++
		if len(vals) == 0 || vals[0] != 0 {
			t.Fatal("unexpected first batch")
		}
		vals[0] = math.MaxUint64
		return false
	})
	if calls != 1 || s.pinDepth != 0 {
		t.Fatalf("early stop: calls=%d pinDepth=%d", calls, s.pinDepth)
	}
	if value, found := s.Get(0); !found || value != 0 {
		t.Fatalf("callback changed tree data: value=%d found=%v", value, found)
	}
}

func TestGreaterThanIncludesMaxUint64(t *testing.T) {
	_, s := reviewTree[uint64](t)
	s.ReplaceOrInsert(math.MaxUint64, 7)
	var got []uint64
	s.GreaterThan(math.MaxUint64-1, func(v []uint64) bool { got = append(got, v...); return true })
	if len(got) != 1 || got[0] != 7 {
		t.Fatalf("GreaterThan(max-1)=%v; want [7]", got)
	}
}

func TestRangeUpperBoundSemantics(t *testing.T) {
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	defer s.Close()
	for _, key := range []uint64{0, 1, math.MaxUint64 - 1, math.MaxUint64} {
		s.ReplaceOrInsert(key, key)
	}
	type scan func(func([]uint64) bool)
	cases := []struct {
		name string
		run  scan
		want []uint64
	}{
		{"greater_than_max_minus_one", func(y func([]uint64) bool) { s.GreaterThan(math.MaxUint64-1, y) }, []uint64{math.MaxUint64}},
		{"greater_than_max", func(y func([]uint64) bool) { s.GreaterThan(math.MaxUint64, y) }, nil},
		{"greater_than_zero", func(y func([]uint64) bool) { s.GreaterThan(0, y) }, []uint64{1, math.MaxUint64 - 1, math.MaxUint64}},
		{"bounded_range", func(y func([]uint64) bool) { s.Range(0, math.MaxUint64, y) }, []uint64{0, 1, math.MaxUint64 - 1}},
		{"less_than_max", func(y func([]uint64) bool) { s.LessThan(math.MaxUint64, y) }, []uint64{0, 1, math.MaxUint64 - 1}},
		{"equal_bounds", func(y func([]uint64) bool) { s.Range(1, 1, y) }, nil},
		{"reversed_bounds", func(y func([]uint64) bool) { s.Range(2, 1, y) }, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []uint64
			tc.run(func(values []uint64) bool {
				got = append(got, values...)
				return true
			})
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v; want %v", got, tc.want)
			}
		})
	}
}
