package artb

import (
	"math/rand"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/banditmoscow1337/arena"
)

func generateSeqKeys(n int) []uint64 {
	keys := make([]uint64, n)
	for i := 0; i < n; i++ {
		keys[i] = uint64(i)
	}
	return keys
}

func generateRandKeys(n int) []uint64 {
	keys := generateSeqKeys(n)
	rand.Shuffle(n, func(i, j int) {
		keys[i], keys[j] = keys[j], keys[i]
	})
	return keys
}

const benchmarkTreeSize = 1_000_000

// setupBaselineTree guarantees identical topology for baseline comparisons.
func setupBaselineTree(b *testing.B) (*arena.Arena, *AdaptiveRadixTree[int], []uint64) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}

	keys := generateRandKeys(benchmarkTreeSize)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	return a, tree, keys
}

func BenchmarkTree_Insert_Sequential(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	keys := generateSeqKeys(b.N)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}
	session := tree.NewSession()
	defer session.Close()

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		session.ReplaceOrInsert(keys[i], i)
	}
}

func BenchmarkTree_Insert_Random(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	keys := generateRandKeys(b.N)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}
	session := tree.NewSession()
	defer session.Close()

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		session.ReplaceOrInsert(keys[i], i)
	}
}

func BenchmarkTree_Insert_Parallel(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}
	var threadCounter atomic.Uint64

	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		session := tree.NewSession()
		defer session.Close()

		// Allocate a distinct 2^32-key partition to this specific thread.
		// This prevents threads from colliding even on long benchmark runs.
		threadID := threadCounter.Add(1)
		basePartitionKey := threadID << 32
		var localOffset uint64

		for pb.Next() {
			key := basePartitionKey + localOffset
			localOffset++

			session.ReplaceOrInsert(key, int(key))
		}
	})
}

func BenchmarkTree_Delete_Random(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := b.N
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	session := tree.NewSession()
	defer session.Close()

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		session.Delete(keys[i])
	}
}

func BenchmarkTree_Get_Sequential(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 1_000_000
	keys := generateSeqKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	session := tree.NewSession()
	defer session.Close()

	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		session.Get(keys[i%size])
	}
}

func BenchmarkTree_Get_Random(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 1_000_000
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	session := tree.NewSession()
	defer session.Close()

	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		session.Get(keys[i%size])
	}
}

func BenchmarkTree_Get_Parallel(b *testing.B) {
	a, tree, keys := setupBaselineTree(b)
	defer a.Close()

	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		session := tree.NewSession()
		defer session.Close()

		i := 0
		for pb.Next() {
			session.Get(keys[i%benchmarkTreeSize])
			i++
		}
	})
}

func BenchmarkTree_Range(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 10_000
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	startKey := uint64(size / 4)
	endKey := uint64(size * 3 / 4)

	session := tree.NewSession()
	defer session.Close()

	var count int
	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		session.Range(startKey, endKey, func(vals []int) bool {
			count += len(vals)
			return true
		})
	}
}

func BenchmarkTree_GreaterThan(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 10_000
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	startKey := uint64(size / 2)

	session := tree.NewSession()
	defer session.Close()

	var count int
	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		session.GreaterThan(startKey, func(vals []int) bool {
			count += len(vals)
			return true
		})
	}
}

func BenchmarkTree_LessThan(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 10_000
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	endKey := uint64(size / 2)

	session := tree.NewSession()
	defer session.Close()

	var count int
	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		session.LessThan(endKey, func(vals []int) bool {
			count += len(vals)
			return true
		})
	}
}

// BenchmarkScanForwardFixed measures fixed-topology scans returning 5000 values from 10000 keys.
func BenchmarkScanForwardFixed(b *testing.B) {
	tree, setup := newScanTree(b)
	for _, key := range rand.New(rand.NewSource(1337)).Perm(10000) {
		setup.ReplaceOrInsert(uint64(key), uint64(key))
	}
	for _, name := range []string{"Range", "GreaterThan", "LessThan"} {
		b.Run(name, func(b *testing.B) {
			s := tree.NewSession()
			defer s.Close()
			var seen uint64
			yield := func(vals []uint64) bool {
				seen += uint64(len(vals))
				return true
			}
			b.ReportAllocs()
			b.SetBytes(5000 * 8)
			switch name {
			case "Range":
				for b.Loop() {
					s.Range(2500, 7500, yield)
				}
			case "GreaterThan":
				for b.Loop() {
					s.GreaterThan(4999, yield)
				}
			case "LessThan":
				for b.Loop() {
					s.LessThan(5000, yield)
				}
			}
			if want := uint64(b.N) * 5000; seen != want {
				b.Fatalf("returned %d values, want %d", seen, want)
			}
		})
	}
}

// BenchmarkTree_Mixed_Read90_Write10 measures read throughput and optimistic
// concurrency retry overhead when 90% of operations are Gets and 10% are ReplaceOrInserts.
func BenchmarkTree_Mixed_Read90_Write10(b *testing.B) {
	a, tree, _ := setupBaselineTree(b)
	defer a.Close()

	var keyCounter uint64 = benchmarkTreeSize

	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		session := tree.NewSession()
		defer session.Close()

		// Local PRNG instance per goroutine to avoid lock contention
		r := rand.New(rand.NewSource(1337))

		for pb.Next() {
			if r.Intn(100) < 90 {
				k := uint64(r.Intn(benchmarkTreeSize))
				session.Get(k)
			} else {
				k := atomic.AddUint64(&keyCounter, 1)
				session.ReplaceOrInsert(k, int(k))
			}
		}
	})
}

// BenchmarkTree_Range_Parallel evaluates range scan throughput under
// concurrent multi-threaded execution.
func BenchmarkTree_Range_Parallel(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 100_000
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		session := tree.NewSession()
		defer session.Close()

		// Use a local PRNG seeded by the session pointer to ensure each
		// goroutine scans a completely disjoint, random segment.
		r := rand.New(rand.NewSource(int64(uintptr(unsafe.Pointer(session)))))
		scanSize := uint64(10_000)

		for pb.Next() {
			// Jitter the start key so threads aren't sharing L1 cache lines
			startKey := uint64(r.Intn(size - int(scanSize)))
			endKey := startKey + scanSize

			session.Range(startKey, endKey, func(vals []int) bool {
				return true
			})
		}
	})
}

// BenchmarkTree_Mixed_Read50_Write50 evaluates optimistic concurrency control (OCC)
// retry behavior under equal read and write contention.
func BenchmarkTree_Mixed_Read50_Write50(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	const initialSize = 100_000
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}
	setupSession := tree.NewSession()
	for i := 0; i < initialSize; i++ {
		setupSession.ReplaceOrInsert(uint64(i), i)
	}
	setupSession.Close()

	var keyCounter uint64 = initialSize
	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		session := tree.NewSession()
		defer session.Close()
		r := rand.New(rand.NewSource(1337))

		for pb.Next() {
			if r.Intn(100) < 50 {
				k := uint64(r.Intn(initialSize))
				session.Get(k)
			} else {
				k := atomic.AddUint64(&keyCounter, 1)
				session.ReplaceOrInsert(k, int(k))
			}
		}
	})
}

// BenchmarkTree_NodeGrowth_Sequential isolates allocation overhead during radix tree
// expansion (Node4 -> Node16 -> Node48 -> Node256).
func BenchmarkTree_NodeGrowth_Sequential(b *testing.B) {
	b.ReportAllocs()

	// Switch to standard b.N to safely control the timer per-iteration
	// without breaking b.Loop() overhead calculations.
	for b.Loop() {
		b.StopTimer() // Pause tracking

		a, err := arena.New(testArenaSize)
		if err != nil {
			b.Fatalf("failed to init arena: %v", err)
		}
		tree, err := New[int](a)
		if err != nil {
			b.Fatalf("New failed: %v", err)
		}
		session := tree.NewSession()
		const basePrefix uint64 = 0xFF00FF00FF000000

		b.StartTimer() // Resume tracking

		for j := 0; j < 256; j++ {
			session.ReplaceOrInsert(basePrefix|uint64(j), j)
		}

		b.StopTimer() // Pause tracking

		session.Close()
		a.Close()

		b.StartTimer() // Resume for next iteration's bookkeeping
	}
}

// BenchmarkTree_Delete_Parallel measures concurrent border node locking
// and HEBR epoch garbage retirement throughput.
func BenchmarkTree_Delete_Parallel(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}
	keys := generateRandKeys(b.N)

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	var idx atomic.Uint64

	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		session := tree.NewSession()
		defer session.Close()

		for pb.Next() {
			i := idx.Add(1) - 1
			if i < uint64(len(keys)) {
				session.Delete(keys[i])
			}
		}
	})
}

func BenchmarkTree_RangeDesc(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 10_000
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	startKey := uint64(size / 4)
	endKey := uint64(size * 3 / 4)

	session := tree.NewSession()
	defer session.Close()

	var count int
	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		session.RangeDesc(startKey, endKey, func(vals []int) bool {
			count += len(vals)
			return true
		})
	}
}

func BenchmarkTree_GreaterThanDesc(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 10_000
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	startKey := uint64(size / 2)

	session := tree.NewSession()
	defer session.Close()

	var count int
	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		session.GreaterThanDesc(startKey, func(vals []int) bool {
			count += len(vals)
			return true
		})
	}
}

func BenchmarkTree_LessThanDesc(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 10_000
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	endKey := uint64(size / 2)

	session := tree.NewSession()
	defer session.Close()

	var count int
	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		session.LessThanDesc(endKey, func(vals []int) bool {
			count += len(vals)
			return true
		})
	}
}

// BenchmarkScanBackwardFixed measures fixed-topology descending scans returning 5000 values from 10000 keys.
func BenchmarkScanBackwardFixed(b *testing.B) {
	tree, setup := newScanTree(b)
	for _, key := range rand.New(rand.NewSource(1337)).Perm(10000) {
		setup.ReplaceOrInsert(uint64(key), uint64(key))
	}
	for _, name := range []string{"RangeDesc", "GreaterThanDesc", "LessThanDesc", "RangeDescKV"} {
		b.Run(name, func(b *testing.B) {
			s := tree.NewSession()
			defer s.Close()
			var seen uint64
			yield := func(vals []uint64) bool {
				seen += uint64(len(vals))
				return true
			}
			yieldKV := func(keys, vals []uint64) bool {
				seen += uint64(len(vals))
				return true
			}
			b.ReportAllocs()
			b.SetBytes(5000 * 8)
			switch name {
			case "RangeDesc":
				for b.Loop() {
					s.RangeDesc(2500, 7500, yield)
				}
			case "GreaterThanDesc":
				for b.Loop() {
					s.GreaterThanDesc(4999, yield)
				}
			case "LessThanDesc":
				for b.Loop() {
					s.LessThanDesc(5000, yield)
				}
			case "RangeDescKV":
				for b.Loop() {
					s.RangeDescKV(2500, 7500, yieldKV)
				}
			}
			if want := uint64(b.N) * 5000; seen != want {
				b.Fatalf("returned %d values, want %d", seen, want)
			}
		})
	}
}

// BenchmarkTree_RangeDesc_Parallel evaluates descending range scan throughput
// under concurrent multi-threaded execution.
func BenchmarkTree_RangeDesc_Parallel(b *testing.B) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		b.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	size := 100_000
	keys := generateRandKeys(size)
	tree, err := New[int](a)
	if err != nil {
		b.Fatalf("New failed: %v", err)
	}

	setupSession := tree.NewSession()
	for i, k := range keys {
		setupSession.ReplaceOrInsert(k, i)
	}
	setupSession.Close()

	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		session := tree.NewSession()
		defer session.Close()

		r := rand.New(rand.NewSource(int64(uintptr(unsafe.Pointer(session)))))
		scanSize := uint64(10_000)

		for pb.Next() {
			startKey := uint64(r.Intn(size - int(scanSize)))
			endKey := startKey + scanSize

			session.RangeDesc(startKey, endKey, func(vals []int) bool {
				return true
			})
		}
	})
}

func BenchmarkTree_Min(b *testing.B) {
	a, tree, _ := setupBaselineTree(b)
	defer a.Close()

	session := tree.NewSession()
	defer session.Close()

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		if _, _, ok := session.Min(); !ok {
			b.Fatal("Min returned false on non-empty tree")
		}
	}
}

func BenchmarkTree_Max(b *testing.B) {
	a, tree, _ := setupBaselineTree(b)
	defer a.Close()

	session := tree.NewSession()
	defer session.Close()

	b.Run("cursor_reuse", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, _, ok := session.Max(); !ok {
				b.Fatal("Max returned false on non-empty tree")
			}
		}
	})

	b.Run("force_routing", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			session.readCursor.offset = 0
			if _, _, ok := session.Max(); !ok {
				b.Fatal("Max returned false on non-empty tree")
			}
		}
	})
}
