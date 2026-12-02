package artb

import (
	"math"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/banditmoscow1337/arena"
)

// TestTree_RangeDesc_Correctness tests exact bounds, empty sets,
// and early termination during descending range scans.
func TestTree_RangeDesc_Correctness(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer tree.Close()

	session := tree.NewSession()
	defer session.Close()

	keys := []uint64{100, 200, 300, 400, 500}
	for _, k := range keys {
		session.ReplaceOrInsert(k, int(k))
	}

	// Test 1: RangeDesc within exact bounds [200, 400)
	var collected []int
	session.RangeDesc(200, 400, func(vals []int) bool {
		collected = append(collected, vals...)
		return true
	})
	if len(collected) != 2 || collected[0] != 300 || collected[1] != 200 {
		t.Fatalf("RangeDesc expected [300, 200], got %v", collected)
	}

	// Test 2: Early exit (yield returns false)
	collected = nil
	session.RangeDesc(100, 500, func(vals []int) bool {
		collected = append(collected, vals[0])
		return false
	})
	if len(collected) != 1 || collected[0] != 400 {
		t.Fatalf("Expected early exit with [400], got %v", collected)
	}

	// Test 3: GreaterThanDesc (startKey = 300)
	collected = nil
	session.GreaterThanDesc(300, func(vals []int) bool {
		collected = append(collected, vals...)
		return true
	})
	if len(collected) != 2 || collected[0] != 500 || collected[1] != 400 {
		t.Fatalf("GreaterThanDesc expected [500, 400], got %v", collected)
	}

	// Test 4: LessThanDesc (endKey = 300)
	collected = nil
	session.LessThanDesc(300, func(vals []int) bool {
		collected = append(collected, vals...)
		return true
	})
	if len(collected) != 2 || collected[0] != 200 || collected[1] != 100 {
		t.Fatalf("LessThanDesc expected [200, 100], got %v", collected)
	}
}

func TestScanBackwardBoundsAndEmptyLeaves(t *testing.T) {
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
				{"zero_only", 0, 1, false},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					var want, got []uint64
					for _, key := range live {
						if key >= tc.start && (tc.unbounded || key < tc.end) {
							want = append(want, key)
						}
					}
					slices.Reverse(want)

					yield := func(vals []uint64) bool {
						if len(vals) == 0 || len(vals) > len(s.scanBatch) {
							t.Fatalf("invalid batch length %d", len(vals))
						}
						got = append(got, vals...)
						return true
					}
					if tc.unbounded {
						s.GreaterThanDesc(tc.start-1, yield)
					} else if tc.start == 0 {
						s.LessThanDesc(tc.end, yield)
					} else {
						s.RangeDesc(tc.start, tc.end, yield)
					}
					if !slices.Equal(got, want) {
						t.Fatalf("scan mismatch: got %d values, want %d; got=%v", len(got), len(want), got)
					}

					var gotK, gotV []uint64
					yieldKV := func(keys, vals []uint64) bool {
						if len(keys) == 0 || len(keys) != len(vals) || len(keys) > len(s.scanBatch) {
							t.Fatalf("invalid KV batch lengths %d/%d", len(keys), len(vals))
						}
						gotK = append(gotK, keys...)
						gotV = append(gotV, vals...)
						return true
					}
					if tc.unbounded {
						s.GreaterThanDescKV(tc.start-1, yieldKV)
					} else if tc.start == 0 {
						s.LessThanDescKV(tc.end, yieldKV)
					} else {
						s.RangeDescKV(tc.start, tc.end, yieldKV)
					}
					if !slices.Equal(gotK, want) || !slices.Equal(gotV, want) {
						t.Fatalf("KV scan mismatch: got %d/%d, want %d", len(gotK), len(gotV), len(want))
					}
				})
			}
		})
	}
}

func TestScanBackwardCallbackPrunesPredecessor(t *testing.T) {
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
	s.RangeDesc(0, size, func(vals []uint64) bool {
		got = append(got, vals...)
		calls++
		if calls != 1 {
			return true
		}
		// Locate the next unvisited predecessor leaf strictly below the last yielded key.
		lastKey := vals[len(vals)-1]
		if lastKey == 0 {
			t.Fatal("expected more than one batch")
		}
		off := tree.locateLeaf(lastKey - 1)
		leaf := (*borderNode[uint64])(tree.arena.GetPtr(off))
		keys := append([]uint64(nil), leaf.keys[:leaf.count]...)
		if len(keys) == 0 || keys[len(keys)-1] >= lastKey {
			t.Fatal("expected the next unvisited predecessor leaf")
		}
		for _, key := range keys {
			if !writer.Delete(key) {
				t.Fatalf("delete %d failed", key)
			}
			removed[key] = true
		}
		writer.PruneEmptyLeaves()
		if atomic.LoadUint64(&leaf.version)&obsoleteBit == 0 {
			t.Fatal("predecessor was not unlinked")
		}
		// Reinsert a key inside the removed interval (now owned by its predecessor).
		// Restarting must find it without repeating already delivered values.
		key := keys[len(keys)/2]
		writer.ReplaceOrInsert(key, key)
		delete(removed, key)
		return true
	})
	var want []uint64
	for key := uint64(size); key > 0; key-- {
		k := key - 1
		if !removed[k] {
			want = append(want, k)
		}
	}
	if calls < 2 || !slices.Equal(got, want) {
		t.Fatalf("restart mismatch: calls=%d, got %d values, want %d", calls, len(got), len(want))
	}
}

func TestScanBackwardCallbackSplitsPredecessor(t *testing.T) {
	tree, s := newScanTree(t)
	const count = 2500
	const stride = 100
	for i := uint64(0); i < count; i++ {
		k := i * stride
		s.ReplaceOrInsert(k, k)
	}
	writer := tree.NewSession()
	defer writer.Close()

	var inserted []uint64
	var got []uint64
	calls := 0
	s.RangeDesc(0, count*stride, func(vals []uint64) bool {
		got = append(got, vals...)
		calls++
		if calls != 1 {
			return true
		}
		// Insert dense keys into the unvisited predecessor leaf to force splits
		// between already-yielded keys and the saved prevOffset pointer.
		lastKey := vals[len(vals)-1]
		if lastKey < 200 {
			t.Fatal("expected more keys below first batch")
		}
		baseKey := lastKey - 99
		for d := uint64(0); d < 90; d++ {
			k := baseKey + d
			if k%stride == 0 {
				continue
			}
			writer.ReplaceOrInsert(k, k)
			inserted = append(inserted, k)
		}
		return true
	})

	if calls < 2 {
		t.Fatalf("expected multiple batches, got calls=%d", calls)
	}
	// Verify strictly descending order and that every original and newly inserted key was seen.
	for i := 1; i < len(got); i++ {
		if got[i] >= got[i-1] {
			t.Fatalf("non-descending output at index %d: %d >= %d", i, got[i], got[i-1])
		}
	}
	seen := make(map[uint64]bool, len(got))
	for _, k := range got {
		seen[k] = true
	}
	for i := uint64(0); i < count; i++ {
		if !seen[i*stride] {
			t.Fatalf("missed original key %d after predecessor split", i*stride)
		}
	}
	for _, k := range inserted {
		if !seen[k] {
			t.Fatalf("missed newly split key %d after predecessor split", k)
		}
	}
}

func TestScanBackwardEarlyStopAndCopy(t *testing.T) {
	_, s := newScanTree(t)
	for key := uint64(0); key < 4096; key++ {
		s.ReplaceOrInsert(key, key)
	}
	calls := 0
	s.RangeDesc(0, 4096, func(vals []uint64) bool {
		calls++
		if len(vals) == 0 || vals[0] != 4095 {
			t.Fatalf("unexpected first batch: len=%d first=%v", len(vals), vals)
		}
		vals[0] = math.MaxUint64
		return false
	})
	if calls != 1 || s.pinDepth != 0 {
		t.Fatalf("early stop: calls=%d pinDepth=%d", calls, s.pinDepth)
	}
	if value, found := s.Get(4095); !found || value != 4095 {
		t.Fatalf("callback changed tree data: value=%d found=%v", value, found)
	}
}

func TestRangeDescUpperBoundSemantics(t *testing.T) {
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer tree.Close()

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
		{"greater_than_desc_max_minus_one", func(y func([]uint64) bool) { s.GreaterThanDesc(math.MaxUint64-1, y) }, []uint64{math.MaxUint64}},
		{"greater_than_desc_max", func(y func([]uint64) bool) { s.GreaterThanDesc(math.MaxUint64, y) }, nil},
		{"greater_than_desc_zero", func(y func([]uint64) bool) { s.GreaterThanDesc(0, y) }, []uint64{math.MaxUint64, math.MaxUint64 - 1, 1}},
		{"bounded_range_desc", func(y func([]uint64) bool) { s.RangeDesc(0, math.MaxUint64, y) }, []uint64{math.MaxUint64 - 1, 1, 0}},
		{"less_than_desc_max", func(y func([]uint64) bool) { s.LessThanDesc(math.MaxUint64, y) }, []uint64{math.MaxUint64 - 1, 1, 0}},
		{"less_than_desc_one", func(y func([]uint64) bool) { s.LessThanDesc(1, y) }, []uint64{0}},
		{"less_than_desc_zero", func(y func([]uint64) bool) { s.LessThanDesc(0, y) }, nil},
		{"equal_bounds", func(y func([]uint64) bool) { s.RangeDesc(1, 1, y) }, nil},
		{"reversed_bounds", func(y func([]uint64) bool) { s.RangeDesc(2, 1, y) }, nil},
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

func TestSession_MinMax(t *testing.T) {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()

	checkEmpty := func(label string) {
		t.Helper()
		if k, v, ok := s.Min(); ok || k != 0 || v != 0 {
			t.Fatalf("%s: Min() = (%d, %d, %v), want (0, 0, false)", label, k, v, ok)
		}
		if k, v, ok := s.Max(); ok || k != 0 || v != 0 {
			t.Fatalf("%s: Max() = (%d, %d, %v), want (0, 0, false)", label, k, v, ok)
		}
	}

	checkBounds := func(label string, wantMin, wantMax uint64) {
		t.Helper()
		if k, v, ok := s.Min(); !ok || k != wantMin || v != wantMin^0xAA {
			t.Fatalf("%s: Min() = (%d, %d, %v), want (%d, %d, true)", label, k, v, ok, wantMin, wantMin^0xAA)
		}
		if k, v, ok := s.Max(); !ok || k != wantMax || v != wantMax^0xAA {
			t.Fatalf("%s: Max() = (%d, %d, %v), want (%d, %d, true)", label, k, v, ok, wantMax, wantMax^0xAA)
		}
	}

	// Empty tree.
	checkEmpty("initial")

	// Single key: 0.
	s.ReplaceOrInsert(0, 0^0xAA)
	checkBounds("single_zero", 0, 0)
	s.Delete(0)
	checkEmpty("after_delete_zero")

	// Single key: MaxUint64.
	s.ReplaceOrInsert(math.MaxUint64, math.MaxUint64^0xAA)
	checkBounds("single_max", math.MaxUint64, math.MaxUint64)
	s.Delete(math.MaxUint64)
	checkEmpty("after_delete_max")

	// Multi-leaf tree.
	const n = 4096
	for _, i := range rand.New(rand.NewSource(42)).Perm(n) {
		k := uint64(i * 5)
		s.ReplaceOrInsert(k, k^0xAA)
	}
	checkBounds("full_4096", 0, uint64((n-1)*5))

	// Works inside a pinned batch.
	s.Begin()
	checkBounds("inside_pinned_batch", 0, uint64((n-1)*5))
	s.End()
	if s.pinDepth != 0 {
		t.Fatalf("pinDepth = %d, want 0", s.pinDepth)
	}

	// Delete leading and trailing leaves without pruning (tests skipping empty leaves both ways).
	for i := 0; i < 512; i++ {
		s.Delete(uint64(i * 5))
	}
	for i := n - 512; i < n; i++ {
		s.Delete(uint64(i * 5))
	}
	checkBounds("trimmed_before_prune", uint64(512*5), uint64((n-513)*5))

	// After pruning and compacting.
	s.PruneEmptyLeaves()
	checkBounds("trimmed_after_prune", uint64(512*5), uint64((n-513)*5))
	s.CompactLeaves()
	checkBounds("trimmed_after_compact", uint64(512*5), uint64((n-513)*5))

	// Insert new global min and max to verify cursor invalidation.
	s.ReplaceOrInsert(1, 1^0xAA)
	s.ReplaceOrInsert(math.MaxUint64, math.MaxUint64^0xAA)
	checkBounds("new_extremes", 1, math.MaxUint64)

	// Delete all remaining keys without pruning.
	s.Delete(1)
	s.Delete(math.MaxUint64)
	for i := 512; i < n-512; i++ {
		s.Delete(uint64(i * 5))
	}
	checkEmpty("all_deleted_before_prune")
	s.PruneEmptyLeaves()
	checkEmpty("all_deleted_after_prune")

	// Closed tree.
	s.Close()
	tree.Close()
	s2 := tree.NewSession()
	defer s2.Close()
	if k, v, ok := s2.Min(); ok || k != 0 || v != 0 {
		t.Fatalf("closed Min() = (%d, %d, %v), want (0, 0, false)", k, v, ok)
	}
	if k, v, ok := s2.Max(); ok || k != 0 || v != 0 {
		t.Fatalf("closed Max() = (%d, %d, %v), want (0, 0, false)", k, v, ok)
	}
}

func TestScanBackwardAndMinMaxConcurrent(t *testing.T) {
	a, err := arena.New(64*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer tree.Close()

	setup := tree.NewSession()
	for k := uint64(100); k < 2000; k += 2 {
		setup.ReplaceOrInsert(k, k)
	}
	setup.Close()

	var stop atomic.Bool
	var writerWG sync.WaitGroup
	var readerWG sync.WaitGroup

	// Writer goroutines inserting, deleting, and pruning concurrently.
	for w := 0; w < 2; w++ {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			s := tree.NewSession()
			defer s.Close()
			rng := rand.New(rand.NewSource(int64(100 + id)))
			for i := 0; i < 4000; i++ {
				k := uint64(rng.Intn(4000))
				if rng.Intn(2) == 0 {
					s.ReplaceOrInsert(k, k)
				} else {
					s.Delete(k)
				}
				if i%500 == 0 {
					s.PruneEmptyLeaves()
				}
			}
		}(w)
	}

	// Reader goroutines running RangeDesc, GreaterThanDesc, LessThanDesc, RangeDescKV, Min, Max.
	errCh := make(chan string, 16)
	for r := 0; r < 4; r++ {
		readerWG.Add(1)
		go func(id int) {
			defer readerWG.Done()
			s := tree.NewSession()
			defer s.Close()
			rng := rand.New(rand.NewSource(int64(200 + id)))
			for !stop.Load() {
				lo := uint64(rng.Intn(3000))
				hi := lo + uint64(rng.Intn(1000)+1)
				var prev uint64
				hasPrev := false
				s.RangeDescKV(lo, hi, func(ks, vs []uint64) bool {
					for i := range ks {
						k := ks[i]
						if k != vs[i] || k < lo || k >= hi {
							select {
							case errCh <- "RangeDescKV key/val or bounds violation":
							default:
							}
							return false
						}
						if hasPrev && k >= prev {
							select {
							case errCh <- "RangeDescKV non-descending order":
							default:
							}
							return false
						}
						prev = k
						hasPrev = true
					}
					return true
				})

				hasPrev = false
				s.GreaterThanDesc(lo, func(vs []uint64) bool {
					for _, k := range vs {
						if k <= lo {
							select {
							case errCh <- "GreaterThanDesc lower bound violation":
							default:
							}
							return false
						}
						if hasPrev && k >= prev {
							select {
							case errCh <- "GreaterThanDesc non-descending order":
							default:
							}
							return false
						}
						prev = k
						hasPrev = true
					}
					return true
				})

				hasPrev = false
				s.LessThanDesc(hi, func(vs []uint64) bool {
					for _, k := range vs {
						if k >= hi {
							select {
							case errCh <- "LessThanDesc upper bound violation":
							default:
							}
							return false
						}
						if hasPrev && k >= prev {
							select {
							case errCh <- "LessThanDesc non-descending order":
							default:
							}
							return false
						}
						prev = k
						hasPrev = true
					}
					return true
				})

				if k, v, ok := s.Min(); ok && k != v {
					select {
					case errCh <- "Min key/val mismatch":
					default:
					}
					return
				}
				if k, v, ok := s.Max(); ok && k != v {
					select {
					case errCh <- "Max key/val mismatch":
					default:
					}
					return
				}
			}
		}(r)
	}

	writerWG.Wait()
	stop.Store(true)
	readerWG.Wait()

	select {
	case msg := <-errCh:
		t.Fatal(msg)
	default:
	}
}

func TestReverseCopy8(t *testing.T) {
	var src [64]uint64
	for i := range src {
		src[i] = uint64(i+1) * 0x10001
	}
	for n := 0; n <= len(src); n++ {
		var dst [64]uint64
		for i := range dst {
			dst[i] = 0xDEADBEEF
		}
		reverseCopy8(unsafe.Pointer(&dst[0]), unsafe.Pointer(&src[0]), n)
		for i := 0; i < n; i++ {
			want := src[n-1-i]
			if dst[i] != want {
				t.Fatalf("n=%d dst[%d] = %#x, want %#x", n, i, dst[i], want)
			}
		}
		for i := n; i < len(dst); i++ {
			if dst[i] != 0xDEADBEEF {
				t.Fatalf("n=%d overwrote sentinel at dst[%d]: %#x", n, i, dst[i])
			}
		}
	}
}

func TestRangeDesc_Non8ByteValue(t *testing.T) {
	type val24 struct {
		a, b, c uint64
	}
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[val24](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer tree.Close()

	s := tree.NewSession()
	defer s.Close()

	const n = 500
	for k := uint64(0); k < n; k++ {
		s.ReplaceOrInsert(k, val24{a: k, b: k * 2, c: k * 3})
	}

	var got []val24
	s.RangeDesc(50, 450, func(vals []val24) bool {
		got = append(got, vals...)
		return true
	})
	if len(got) != 400 {
		t.Fatalf("got %d values, want 400", len(got))
	}
	for i, v := range got {
		wantK := uint64(449 - i)
		if v.a != wantK || v.b != wantK*2 || v.c != wantK*3 {
			t.Fatalf("got[%d] = %+v, want key %d", i, v, wantK)
		}
	}
}
