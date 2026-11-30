package artb

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
)

func TestSession_GetPinnedRequiresBatch(t *testing.T) {
	_, s := newScanTree(t)
	for _, name := range []string{"before_begin", "after_end"} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("GetPinned without Begin did not panic")
				}
			}()
			s.GetPinned(0)
		})
		s.Begin()
		s.End()
	}
}

func TestSession_GetPinnedSeesMutationsAndKeepsEpoch(t *testing.T) {
	tree, writer := newScanTree(t)
	reader := tree.NewSession()
	defer reader.Close()
	reader.Begin()
	defer reader.End()
	epoch := reader.handle.activeEpoch.Load()
	checkPin := func() {
		t.Helper()
		if reader.pinDepth != 1 || reader.handle.activeEpoch.Load() != epoch {
			t.Fatal("lookup changed the caller's reclamation pin")
		}
	}
	for _, key := range []uint64{0, math.MaxUint64} {
		if value, ok := reader.GetPinned(key); ok || value != 0 {
			t.Fatalf("empty GetPinned(%d) = (%d, %t)", key, value, ok)
		}
	}
	for key := uint64(0); key < 2048; key += 2 {
		writer.ReplaceOrInsert(key, key+1)
	}
	writer.ReplaceOrInsert(math.MaxUint64, 123)
	for _, i := range rand.New(rand.NewSource(170)).Perm(2048) {
		key := uint64(i)
		value, ok := reader.GetPinned(key)
		if ok != (key%2 == 0) || (ok && value != key+1) || (!ok && value != 0) {
			t.Fatalf("GetPinned(%d) = (%d, %t)", key, value, ok)
		}
		checkPin()
	}
	// A normal Get nests safely inside the same batch.
	if value, ok := reader.Get(math.MaxUint64); !ok || value != 123 {
		t.Fatalf("nested Get(MaxUint64) = (%d, %t)", value, ok)
	}
	checkPin()
	for key := uint64(128); key < 1920; key += 2 {
		writer.Delete(key)
	}
	writer.PruneEmptyLeaves()
	if value, ok := reader.GetPinned(1024); ok || value != 0 {
		t.Fatalf("deleted GetPinned(1024) = (%d, %t)", value, ok)
	}
	writer.ReplaceOrInsert(1024, 777)
	if value, ok := reader.GetPinned(1024); !ok || value != 777 {
		t.Fatalf("reinserted GetPinned(1024) = (%d, %t)", value, ok)
	}
	checkPin()
}

func TestReadCursorCoversPrunedGapAndTail(t *testing.T) {
	tree, writer := newScanTree(t)
	reader := tree.NewSession()
	defer reader.Close()
	for key := uint64(0); key < 4096; key++ {
		writer.ReplaceOrInsert(key, key+1)
	}
	for key := uint64(128); key < 3968; key++ {
		writer.Delete(key)
	}
	writer.PruneEmptyLeaves()
	if _, ok := reader.Get(2048); ok {
		t.Fatal("deleted key found")
	}
	cursor := reader.readCursor
	next := (*borderNode[uint64])(tree.arena.GetPtr(cursor.next))
	if cursor.maxKey != next.fenceKey-1 || cursor.maxKey < 2048 {
		t.Fatal("cursor does not cover the validated gap to the next leaf")
	}
	for _, key := range []uint64{2049, 3000, cursor.maxKey} {
		if _, ok := reader.Get(key); ok {
			t.Fatalf("deleted Get(%d) found a value", key)
		}
	}
	// Inserting enough values to split the cached gap must invalidate it.
	for key := uint64(2048); key < 2176; key++ {
		writer.ReplaceOrInsert(key, key+1)
	}
	if value, ok := reader.Get(2100); !ok || value != 2101 {
		t.Fatalf("Get after split = (%d, %t)", value, ok)
	}
	if _, ok := reader.Get(8192); ok {
		t.Fatal("unexpected key beyond the last leaf")
	}
	if reader.readCursor.maxKey != math.MaxUint64 {
		t.Fatal("rightmost cursor does not cover the remaining key space")
	}
	writer.ReplaceOrInsert(math.MaxUint64, 777)
	if value, ok := reader.Get(math.MaxUint64); !ok || value != 777 {
		t.Fatalf("Get(MaxUint64) after insertion = (%d, %t)", value, ok)
	}
}

func TestScanReusesValidatedStartCursor(t *testing.T) {
	tree, writer := newScanTree(t)
	reader := tree.NewSession()
	defer reader.Close()
	want := make(map[uint64]uint64)
	for key := uint64(0); key < 2048; key += 2 {
		writer.ReplaceOrInsert(key, key+1)
		want[key] = key + 1
	}
	const start, end = 1001, 1501
	check := func() {
		t.Helper()
		var values []uint64
		reader.Range(start, end, func(batch []uint64) bool {
			values = append(values, batch...)
			return true
		})
		i := 0
		for key := uint64(start); key < end; key++ {
			if value, present := want[key]; present {
				if i >= len(values) || values[i] != value {
					t.Fatalf("scan mismatch at key %d: values=%v", key, values)
				}
				i++
			}
		}
		if i != len(values) {
			t.Fatalf("scan returned %d values, want %d", len(values), i)
		}
		c := reader.readCursor
		if c.offset == 0 || c.minKey > start || c.maxKey < start {
			t.Fatal("scan did not cache its starting leaf")
		}
	}
	check()
	check() // Reuse the cursor over a range spanning multiple leaves.
	for key := uint64(960); key < 1536; key += 2 {
		writer.Delete(key)
		delete(want, key)
	}
	writer.PruneEmptyLeaves()
	check()
	writer.ReplaceOrInsert(1100, 777)
	want[1100] = 777
	check()
	if value, ok := reader.Get(1100); !ok || value != 777 {
		t.Fatalf("Get after scan = (%d, %t)", value, ok)
	}
}

// Every iteration covers all 65,536 keys in the same shuffled order. Report
// ns/lookup, not ns/op (one full sweep), when comparing different batch sizes.
func BenchmarkTree_GetPinnedBatchSizes(b *testing.B) {
	tree, arena := fixedWorkloadTree(b)
	defer arena.Close()
	keys := make([]uint64, fixedBenchmarkKeys)
	for i, key := range rand.New(rand.NewSource(170)).Perm(len(keys)) {
		keys[i] = 2 * uint64(key)
	}
	for _, batchSize := range []int{0, 1, 64, 256} {
		name := "Get"
		if batchSize != 0 {
			name = fmt.Sprintf("GetPinned/batch_%d", batchSize)
		}
		b.Run(name, func(b *testing.B) {
			s := tree.NewSession()
			defer s.Close()
			var sum, found uint64
			b.ReportAllocs()
			if batchSize == 0 {
				for b.Loop() {
					for _, key := range keys {
						value, ok := s.Get(key)
						if ok {
							found++
							sum += value
						}
					}
				}
			} else {
				for b.Loop() {
					for start := 0; start < len(keys); start += batchSize {
						s.Begin()
						for _, key := range keys[start : start+batchSize] {
							value, ok := s.GetPinned(key)
							if ok {
								found++
								sum += value
							}
						}
						s.End()
					}
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/(float64(b.N)*float64(len(keys))), "ns/lookup")
			b.ReportMetric(float64(len(keys)), "lookups/op")
			workloadBenchmarkSum = sum
			if want := uint64(b.N) * uint64(len(keys)); found != want {
				b.Fatalf("found %d keys, want %d", found, want)
			}
		})
	}
}

func BenchmarkTree_GetAfterPrune(b *testing.B) {
	tree, arena := fixedWorkloadTree(b)
	defer arena.Close()
	s := tree.NewSession()
	defer s.Close()
	const lo, hi = fixedBenchmarkKeys / 8, fixedBenchmarkKeys * 7 / 8
	for i := lo; i < hi; i++ {
		s.Delete(2 * uint64(i))
	}
	s.PruneEmptyLeaves()
	for _, reroute := range []bool{false, true} {
		name := "cursor_reuse"
		if reroute {
			name = "force_routing"
		}
		b.Run(name, func(b *testing.B) {
			reader := tree.NewSession()
			defer reader.Close()
			var found int
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				if reroute {
					// Expose routing cost separately from repeated misses in
					// one cached leaf interval. This is benchmark-only control.
					reader.readCursor.offset = 0
				}
				if _, ok := reader.Get(2 * uint64(lo+i%(hi-lo))); ok {
					found++
				}
			}
			if found != 0 {
				b.Fatalf("found %d deleted keys", found)
			}
		})
	}
}

func TestSession_DeletePinned(t *testing.T) {
	tree, s := newScanTree(t)

	// Must panic outside Begin/End.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("DeletePinned without Begin did not panic")
			}
		}()
		s.DeletePinned(0)
	}()

	for k := uint64(0); k < 256; k++ {
		s.ReplaceOrInsert(k, k+10)
	}

	s.Begin()
	epoch := s.handle.activeEpoch.Load()
	for k := uint64(0); k < 256; k += 2 {
		if !s.DeletePinned(k) {
			t.Fatalf("DeletePinned(%d) returned false", k)
		}
		if s.DeletePinned(k) {
			t.Fatalf("second DeletePinned(%d) returned true", k)
		}
		if s.pinDepth != 1 || s.handle.activeEpoch.Load() != epoch {
			t.Fatal("DeletePinned altered caller's epoch pin")
		}
	}
	s.End()

	if got := tree.Size(); got != 128 {
		t.Fatalf("Size() = %d, want 128", got)
	}
	for k := uint64(0); k < 256; k++ {
		v, ok := s.Get(k)
		if k%2 == 0 {
			if ok {
				t.Fatalf("deleted key %d still present with value %d", k, v)
			}
		} else if !ok || v != k+10 {
			t.Fatalf("surviving key %d: got (%d, %v), want (%d, true)", k, v, ok, k+10)
		}
	}
}
