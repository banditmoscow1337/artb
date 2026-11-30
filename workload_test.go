package artb

import (
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/banditmoscow1337/arena"
)

// Keep the reference model independent of the ART routing and leaf list.
// Values encode both the key and the write number, so a stale read cannot
// pass merely because the key was reinserted.
func TestTree_AgainstMapAcrossSplitsAndPruning(t *testing.T) {
	for _, seed := range []int64{1, 1337} {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			tree, writer := newScanTree(t)
			reader := tree.NewSession()
			defer reader.Close()
			rng := rand.New(rand.NewSource(seed))
			keys := make([]uint64, 0, 1024)
			for i := uint64(0); i < 768; i++ {
				keys = append(keys, i)
			}
			for i := uint64(0); i < 256; i++ {
				keys = append(keys, 0x7f00000000000000|(i<<48)|i)
			}
			keys = append(keys, 1<<32-1, 1<<32, 1<<32+1, math.MaxUint64-1, math.MaxUint64)
			want := make(map[uint64]uint64, len(keys))

			checkScan := func(name string, run func(func([]uint64) bool), include func(uint64) bool) {
				t.Helper()
				ordered := make([]uint64, 0, len(want))
				for key := range want {
					if include(key) {
						ordered = append(ordered, key)
					}
				}
				slices.Sort(ordered)
				var got []uint64
				run(func(batch []uint64) bool {
					if len(batch) == 0 || len(batch) > len(reader.scanBatch) {
						t.Fatalf("%s: invalid batch length %d", name, len(batch))
					}
					got = append(got, batch...)
					return true
				})
				if len(got) != len(ordered) {
					t.Fatalf("%s: returned %d values, want %d", name, len(got), len(ordered))
				}
				for i, key := range ordered {
					if got[i] != want[key] {
						t.Fatalf("%s: value %d at key %d = %d, want %d", name, i, key, got[i], want[key])
					}
				}
			}

			verify := func(stage string) {
				t.Helper()
				if size := tree.Size(); size != int64(len(want)) {
					t.Fatalf("%s: Size() = %d, want %d", stage, size, len(want))
				}
				for _, key := range keys {
					got, found := reader.Get(key)
					value, present := want[key]
					if found != present || (found && got != value) {
						t.Fatalf("%s: Get(%d) = (%d, %t), want (%d, %t)", stage, key, got, found, value, present)
					}
				}
				for _, bounds := range [][2]uint64{
					{0, math.MaxUint64}, {0, 64}, {63, 65}, {255, 512},
					{1<<32 - 1, 1<<32 + 1}, {math.MaxUint64 - 1, math.MaxUint64},
					{512, 512}, {513, 512},
				} {
					start, end := bounds[0], bounds[1]
					checkScan(fmt.Sprintf("%s/Range(%d,%d)", stage, start, end),
						func(y func([]uint64) bool) { reader.Range(start, end, y) },
						func(key uint64) bool { return key >= start && key < end })
				}
				for _, boundary := range []uint64{0, 63, 511, 1 << 32, math.MaxUint64 - 1, math.MaxUint64} {
					checkScan(fmt.Sprintf("%s/GreaterThan(%d)", stage, boundary),
						func(y func([]uint64) bool) { reader.GreaterThan(boundary, y) },
						func(key uint64) bool { return key > boundary })
					checkScan(fmt.Sprintf("%s/LessThan(%d)", stage, boundary),
						func(y func([]uint64) bool) { reader.LessThan(boundary, y) },
						func(key uint64) bool { return key < boundary })
				}
			}

			insert := func(key uint64, step uint64) {
				value := key ^ (step * 0x9e3779b97f4a7c15)
				writer.ReplaceOrInsert(key, value)
				want[key] = value
			}
			deleteKey := func(key uint64) {
				t.Helper()
				_, present := want[key]
				if got := writer.Delete(key); got != present {
					t.Fatalf("Delete(%d) = %t, want %t", key, got, present)
				}
				delete(want, key)
			}

			for step, index := range rng.Perm(len(keys)) {
				insert(keys[index], uint64(step+1))
			}
			verify("filled")
			// Empty entire runs of linked leaves, including a radix subtree.
			for _, index := range rng.Perm(640) {
				deleteKey(keys[index+128])
			}
			writer.PruneEmptyLeaves()
			verify("pruned")
			for step, index := range rng.Perm(640) {
				insert(keys[index+128], uint64(step+10000))
			}
			verify("reinserted")
			for step := 0; step < 4096; step++ {
				key := keys[rng.Intn(len(keys))]
				if rng.Intn(3) == 0 {
					deleteKey(key)
				} else {
					insert(key, uint64(step+20000))
				}
				if step%256 == 255 {
					writer.PruneEmptyLeaves()
					verify(fmt.Sprintf("random_step_%d", step))
				}
			}
		})
	}
}

// Writers share leaves but own distinct keys. Readers may see a key absent
// during its delete/insert pair; any value they do see must belong to that key.
func TestTree_ConcurrentChurnPreservesContents(t *testing.T) {
	tree, setup := newScanTree(t)
	const keys = 512
	const writers = 4
	const rounds = 4
	for key := uint64(0); key < keys; key++ {
		setup.ReplaceOrInsert(key, key)
	}
	var writersWG, readersWG sync.WaitGroup
	var badDelete atomic.Bool
	start := make(chan struct{})
	stop := make(chan struct{})
	for i := 0; i < 2; i++ {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			s := tree.NewSession()
			defer s.Close()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
				}
				for key := uint64(0); key < keys; key++ {
					if value, found := s.Get(key); found && value&0xffffffff != key {
						badDelete.Store(true)
						return
					}
				}
			}
		}()
	}
	for worker := uint64(0); worker < writers; worker++ {
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			s := tree.NewSession()
			defer s.Close()
			<-start
			for round := uint64(1); round <= rounds; round++ {
				for key := worker; key < keys; key += writers {
					if !s.Delete(key) {
						badDelete.Store(true)
						return
					}
					s.ReplaceOrInsert(key, round<<32|key)
				}
			}
		}()
	}
	close(start)
	writersWG.Wait()
	close(stop)
	readersWG.Wait()
	if badDelete.Load() {
		t.Fatal("a writer lost its key or a reader saw a value belonging to another key")
	}
	if tree.Size() != keys {
		t.Fatalf("Size() = %d, want %d", tree.Size(), keys)
	}
	reader := tree.NewSession()
	defer reader.Close()
	for key := uint64(0); key < keys; key++ {
		if value, found := reader.Get(key); !found || value != rounds<<32|key {
			t.Fatalf("Get(%d) = (%d, %t)", key, value, found)
		}
	}
	var got []uint64
	reader.Range(0, keys, func(values []uint64) bool {
		got = append(got, values...)
		return true
	})
	if len(got) != keys {
		t.Fatalf("Range returned %d values, want %d", len(got), keys)
	}
	for key, value := range got {
		if value != rounds<<32|uint64(key) {
			t.Fatalf("Range value for key %d = %d", key, value)
		}
	}
}

// Session.Close returns unused blocks to the arena; a later session must
// follow full-width free-list links when the blocks live beyond 4 GiB.
func TestSessionCacheReusesOffsetsAboveFourGiB(t *testing.T) {
	const boundary = uint64(1) << 32
	a, err := arena.New(boundary+8*arena.RegionSize, arena.WithNumTLABs(1))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	for {
		off, err := a.AllocChunk(arena.RegionSize, 1)
		if err != nil {
			t.Fatal(err)
		}
		if off >= boundary {
			break
		}
	}
	// Keep this region above the arena's relocation watermark. Otherwise Free
	// deliberately evacuates sparse regions instead of recycling their blocks.
	anchor, err := a.AllocDense(arena.RegionSize / 2)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Free(anchor)
	const allocs = 33
	size := uint64(unsafe.Sizeof(node4{}))
	first := tree.NewSession()
	used := make(map[uint64]bool, allocs)
	for i := 0; i < allocs; i++ {
		off := first.alloc(size)
		if off < boundary || off/arena.RegionSize != anchor/arena.RegionSize || used[off] {
			t.Fatalf("first session returned invalid or duplicate offset %d", off)
		}
		used[off] = true
	}
	first.Close()
	for off := range used {
		a.Free(off)
	}
	second := tree.NewSession()
	defer second.Close()
	seen := make(map[uint64]bool, 48)
	for i := 0; i < 48; i++ {
		off := second.alloc(size)
		if off < boundary || seen[off] {
			t.Fatalf("second session returned invalid or duplicate offset %d", off)
		}
		seen[off] = true
	}
	for off := range used {
		if !seen[off] {
			t.Fatalf("block %d was lost when freed above 4 GiB", off)
		}
	}
	for off := range seen {
		a.Free(off)
	}
}

// The corpus fills and splits a border leaf. Fuzzing changes the order of
// inserts, updates, deletes, lookups, and pruning across four key regions.
func FuzzTreeMutationsAgainstMap(f *testing.F) {
	seed := make([]byte, 0, 3*192)
	for i := 0; i < 96; i++ {
		seed = append(seed, 0x06, byte(i), byte(i)) // insert small key
	}
	for i := 0; i < 64; i++ {
		seed = append(seed, 0x0a, byte(i), 0) // delete small key
	}
	f.Add(seed)
	f.Add([]byte{0x04, 0, 1, 0x05, 1, 2, 0x07, 2, 3, 0x0c, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 3*512 {
			data = data[:3*512]
		}
		_, s := newScanTree(t)
		want := make(map[uint64]uint64)
		for i := 0; i+2 < len(data); i += 3 {
			key := uint64(data[i+1])
			switch data[i] & 3 {
			case 0:
				key = math.MaxUint64 - key
			case 1:
				key <<= 56
			case 3:
				key += 1 << 32
			}
			switch (data[i] >> 2) & 3 {
			case 0, 1:
				value := uint64(i)<<8 | uint64(data[i+2])
				s.ReplaceOrInsert(key, value)
				want[key] = value
			case 2:
				_, present := want[key]
				if deleted := s.Delete(key); deleted != present {
					t.Fatalf("step %d: Delete(%d) = %t, want %t", i/3, key, deleted, present)
				}
				delete(want, key)
			case 3:
				value, present := want[key]
				if got, found := s.Get(key); found != present || (found && got != value) {
					t.Fatalf("step %d: Get(%d) = (%d, %t), want (%d, %t)", i/3, key, got, found, value, present)
				}
			}
			if i%96 == 0 {
				s.PruneEmptyLeaves()
			}
			if size := s.tree.Size(); size != int64(len(want)) {
				t.Fatalf("step %d: Size() = %d, want %d", i/3, size, len(want))
			}
		}
		ordered := make([]uint64, 0, len(want))
		for key := range want {
			ordered = append(ordered, key)
		}
		slices.Sort(ordered)
		var got []uint64
		s.Range(0, math.MaxUint64, func(batch []uint64) bool {
			got = append(got, batch...)
			return true
		})
		wantScan := ordered
		if len(wantScan) != 0 && wantScan[len(wantScan)-1] == math.MaxUint64 {
			wantScan = wantScan[:len(wantScan)-1] // Range's upper bound is exclusive.
		}
		if len(got) != len(wantScan) {
			t.Fatalf("Range returned %d values, want %d", len(got), len(wantScan))
		}
		for i, key := range ordered {
			if value, found := s.Get(key); !found || value != want[key] {
				t.Fatalf("Get(%d) = (%d, %t), want %d", key, value, found, want[key])
			}
			if i < len(wantScan) && got[i] != want[key] {
				t.Fatalf("Range mismatch at sorted key %d (index %d)", key, i)
			}
		}
	})
}

const fixedBenchmarkKeys = 1 << 16
const fixedBenchmarkProbes = 1 << 12

var workloadBenchmarkSum uint64

func fixedWorkloadTree(b *testing.B) (*AdaptiveRadixTree[uint64], *arena.Arena) {
	b.Helper()
	a, err := arena.New(64 << 20)
	if err != nil {
		b.Fatal(err)
	}
	tree, err := New[uint64](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	for _, i := range rand.New(rand.NewSource(139)).Perm(fixedBenchmarkKeys) {
		key := uint64(i) * 2 // odd keys are interior misses
		s.ReplaceOrInsert(key, key+1)
	}
	s.Close()
	if tree.Size() != fixedBenchmarkKeys {
		b.Fatalf("setup: Size() = %d", tree.Size())
	}
	return tree, a
}

func fixedProbes() []uint64 {
	probes := make([]uint64, fixedBenchmarkProbes)
	rng := rand.New(rand.NewSource(140))
	for i := range probes {
		probes[i] = 2 * uint64(rng.Intn(fixedBenchmarkKeys))
	}
	return probes
}

// All cases query the same fully built tree, independently of b.N.
func BenchmarkTree_GetHitMissFixed(b *testing.B) {
	tree, a := fixedWorkloadTree(b)
	defer a.Close()
	uniform := fixedProbes()
	hot := make([]uint64, len(uniform))
	misses := make([]uint64, len(uniform))
	for i, key := range uniform {
		hot[i] = 2 * uint64(i&63)
		misses[i] = key + 1
	}
	for _, tc := range []struct {
		name   string
		probes []uint64
		found  bool
	}{
		{"hit_uniform", uniform, true},
		{"hit_hot64", hot, true},
		{"miss_interior", misses, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s := tree.NewSession()
			defer s.Close()
			var sum uint64
			var found int
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				value, ok := s.Get(tc.probes[i&(fixedBenchmarkProbes-1)])
				if ok {
					found++
					sum += value
				}
			}
			workloadBenchmarkSum = sum
			if (tc.found && found != b.N) || (!tc.found && found != 0) {
				b.Fatalf("found %d of %d keys", found, b.N)
			}
		})
	}
}

func BenchmarkTree_ReplaceExistingFixed(b *testing.B) {
	tree, a := fixedWorkloadTree(b)
	defer a.Close()
	uniform := fixedProbes()
	hot := make([]uint64, len(uniform))
	for i := range hot {
		hot[i] = 2 * uint64(i&63)
	}
	for _, tc := range []struct {
		name   string
		probes []uint64
	}{
		{"hot64", hot},
		{"uniform", uniform},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s := tree.NewSession()
			defer s.Close()
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				s.ReplaceOrInsert(tc.probes[i&(fixedBenchmarkProbes-1)], uint64(i))
			}
			if size := tree.Size(); size != fixedBenchmarkKeys {
				b.Fatalf("Size() = %d after replacement", size)
			}
		})
	}
}

// One iteration is one delete plus one insert; the key count stays fixed.
func BenchmarkTree_ChurnFixed(b *testing.B) {
	tree, a := fixedWorkloadTree(b)
	defer a.Close()
	s := tree.NewSession()
	defer s.Close()
	const workingSet = 1 << 12
	present, absent := make([]uint64, workingSet), make([]uint64, workingSet)
	for i := range present {
		present[i], absent[i] = 2*uint64(i), 2*uint64(i)+1
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		idx := i & (workingSet - 1)
		if !s.Delete(present[idx]) {
			b.Fatalf("Delete(%d) failed", present[idx])
		}
		s.ReplaceOrInsert(absent[idx], uint64(i))
		present[idx], absent[idx] = absent[idx], present[idx]
	}
	b.ReportMetric(2, "mutations/op")
	if size := tree.Size(); size != fixedBenchmarkKeys {
		b.Fatalf("Size() = %d after churn", size)
	}
}

// The callback reads every value. values/op reports logical items returned;
// no physical memory-bandwidth claim is made from a cached tree traversal.
func BenchmarkTree_RangeWidthFixed(b *testing.B) {
	tree, a := fixedWorkloadTree(b)
	defer a.Close()
	for _, width := range []uint64{1, 64, 1024, 8192} {
		b.Run(fmt.Sprintf("values_%d", width), func(b *testing.B) {
			s := tree.NewSession()
			defer s.Close()
			start := uint64(fixedBenchmarkKeys)
			end := start + width*2
			var sum, seen uint64
			yield := func(values []uint64) bool {
				seen += uint64(len(values))
				for _, value := range values {
					sum += value
				}
				return true
			}
			b.ReportAllocs()
			for b.Loop() {
				s.Range(start, end, yield)
			}
			b.ReportMetric(float64(width), "values/op")
			workloadBenchmarkSum = sum
			if seen != uint64(b.N)*width {
				b.Fatalf("scanned %d values, want %d", seen, uint64(b.N)*width)
			}
		})
	}
}

// These cases separate lock contention on one leaf from concurrent updates
// to leaves far apart in a fixed tree. Each worker owns its own Session.
func BenchmarkTree_UpdateParallelContention(b *testing.B) {
	tree, a := fixedWorkloadTree(b)
	defer a.Close()
	for _, shared := range []bool{true, false} {
		name := "disjoint_leaves"
		if shared {
			name = "same_leaf"
		}
		b.Run(name, func(b *testing.B) {
			var workerID atomic.Uint64
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				s := tree.NewSession()
				defer s.Close()
				id := workerID.Add(1) - 1
				base := uint64(0)
				if !shared {
					base = (id % 128) * 256
				}
				var i uint64
				for pb.Next() {
					s.ReplaceOrInsert(2*(base+(i&31)), i)
					i++
				}
			})
			if size := tree.Size(); size != fixedBenchmarkKeys {
				b.Fatalf("Size() = %d after parallel replacements", size)
			}
		})
	}
}
