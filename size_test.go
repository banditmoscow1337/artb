package artb

import (
	"sync"
	"testing"

	"github.com/banditmoscow1337/arena"
)

func TestShardedSize_ConcurrentAccuracy(t *testing.T) {
	a, err := arena.New(32*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	const (
		numWorkers    = 16
		keysPerWorker = 1000
	)

	// Phase 1: 16 goroutines insert disjoint keys + overwrite existing keys.
	var wg sync.WaitGroup
	wg.Add(numWorkers)
	for w := 0; w < numWorkers; w++ {
		workerID := uint64(w)
		go func() {
			defer wg.Done()
			s := tree.NewSession()
			defer s.Close()
			base := workerID * keysPerWorker
			for i := uint64(0); i < keysPerWorker; i++ {
				s.ReplaceOrInsert(base+i, base+i)
			}
			// Overwrites must not change tree.Size().
			for i := uint64(0); i < 200; i++ {
				s.ReplaceOrInsert(base+i, base+i+1)
			}
		}()
	}
	wg.Wait()

	if got := tree.Size(); got != numWorkers*keysPerWorker {
		t.Fatalf("after inserts: Size() = %d, want %d", got, numWorkers*keysPerWorker)
	}

	// Phase 2: cross-worker deletes (shifted by 1 worker so inserts and deletes hit different shards)
	// plus deletes of non-existent keys.
	wg.Add(numWorkers)
	for w := 0; w < numWorkers; w++ {
		workerID := uint64((w + 1) % numWorkers)
		go func() {
			defer wg.Done()
			s := tree.NewSession()
			defer s.Close()
			base := workerID * keysPerWorker
			for i := uint64(0); i < keysPerWorker; i += 2 {
				if !s.Delete(base + i) {
					t.Errorf("Delete(%d) returned false", base+i)
				}
			}
			// Deleting non-existent keys must not decrement size.
			for i := uint64(0); i < 100; i++ {
				if s.Delete(1_000_000 + base + i) {
					t.Errorf("Delete(non-existent %d) returned true", 1_000_000+base+i)
				}
			}
		}()
	}
	wg.Wait()

	if got := tree.Size(); got != numWorkers*keysPerWorker/2 {
		t.Fatalf("after half deletes: Size() = %d, want %d", got, numWorkers*keysPerWorker/2)
	}

	// Phase 3: delete all remaining keys.
	wg.Add(numWorkers)
	for w := 0; w < numWorkers; w++ {
		workerID := uint64((w + 3) % numWorkers)
		go func() {
			defer wg.Done()
			s := tree.NewSession()
			defer s.Close()
			base := workerID * keysPerWorker
			for i := uint64(1); i < keysPerWorker; i += 2 {
				if !s.Delete(base + i) {
					t.Errorf("Delete(%d) returned false", base+i)
				}
			}
		}()
	}
	wg.Wait()

	if got := tree.Size(); got != 0 {
		t.Fatalf("after deleting all keys: Size() = %d, want 0", got)
	}
}
