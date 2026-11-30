package artb

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/banditmoscow1337/arena"
)

var workingSetGetSink uint64

// workingSetQueries visits every key once per cycle in a fixed shuffled order.
// Hits and misses have the same probe order. There are only n-1 gaps between
// n even keys, so the final hit reuses one gap for an interior miss.
func workingSetQueries(n int) (hits, misses []uint64) {
	hits = make([]uint64, n)
	misses = make([]uint64, n)
	for i := range hits {
		hits[i] = 2 * uint64(i)
	}
	rand.New(rand.NewSource(20261025)).Shuffle(n, func(i, j int) {
		hits[i], hits[j] = hits[j], hits[i]
	})
	for i, key := range hits {
		if key == 2*uint64(n-1) {
			misses[i] = 1
		} else {
			misses[i] = key + 1
		}
	}
	return hits, misses
}

func TestTree_WorkingSetQueriesCoverAllKeys(t *testing.T) {
	for _, n := range []int{1 << 12, 1 << 16, 1 << 20} {
		t.Run(fmt.Sprintf("keys_%d", n), func(t *testing.T) {
			hits, misses := workingSetQueries(n)
			seen := make([]bool, n)
			for i, key := range hits {
				index := int(key / 2)
				if key%2 != 0 || index >= n || seen[index] {
					t.Fatalf("probe %d: repeated or invalid hit key %d", i, key)
				}
				seen[index] = true
				if miss := misses[i]; miss%2 != 1 || miss >= 2*uint64(n-1) {
					t.Fatalf("probe %d: miss key %d is not inside the tree", i, miss)
				}
			}
			for i, present := range seen {
				if !present {
					t.Fatalf("query sequence omits key %d", 2*i)
				}
			}
			if n != 1<<12 {
				return // One integration case is enough; the larger cases validate coverage.
			}
			a, err := arena.New(16 << 20)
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
			for _, key := range hits {
				s.ReplaceOrInsert(key, key+1)
			}
			if tree.Size() != int64(n) {
				t.Fatalf("Size() = %d, want %d", tree.Size(), n)
			}
			for i, key := range hits {
				if value, found := s.Get(key); !found || value != key+1 {
					t.Fatalf("Get(%d) = (%d, %t), want (%d, true)", key, value, found, key+1)
				}
				if value, found := s.Get(misses[i]); found {
					t.Fatalf("Get(%d) unexpectedly found %d", misses[i], value)
				}
			}
		})
	}
}

// A fixed-size tree is built outside the subbenchmark timer. Each benchmark
// iteration performs one complete permutation, including when b.N is only 1.
// The comparable metric is ns/lookup; ns/op is the time for an entire sweep.
// Hit and miss subbenchmarks use paired queries and identical tree topology.
func BenchmarkTree_GetWorkingSetSizes(b *testing.B) {
	for _, n := range []int{1 << 12, 1 << 16, 1 << 20} {
		b.Run(fmt.Sprintf("keys_%d", n), func(b *testing.B) {
			a, err := arena.New(512 << 20)
			if err != nil {
				b.Fatal(err)
			}
			defer a.Close()
			tree, err := New[uint64](a)
			if err != nil {
				b.Fatalf("New failed: %v", err)
			}
			setup := tree.NewSession()
			for _, i := range rand.New(rand.NewSource(139)).Perm(n) {
				key := 2 * uint64(i)
				setup.ReplaceOrInsert(key, key+1)
			}
			setup.Close()
			if tree.Size() != int64(n) {
				b.Fatalf("setup: Size() = %d, want %d", tree.Size(), n)
			}
			hits, misses := workingSetQueries(n)
			for _, tc := range []struct {
				name  string
				keys  []uint64
				found bool
			}{
				{"hit_full_cycle", hits, true},
				{"miss_interior_full_cycle", misses, false},
			} {
				b.Run(tc.name, func(b *testing.B) {
					s := tree.NewSession()
					defer s.Close()
					var sum uint64
					var found uint64
					b.ReportAllocs()
					for b.Loop() {
						for _, key := range tc.keys {
							value, ok := s.Get(key)
							if ok {
								found++
								sum += value
							}
						}
					}
					b.ReportMetric(float64(b.Elapsed().Nanoseconds())/(float64(b.N)*float64(n)), "ns/lookup")
					b.ReportMetric(float64(n), "lookups/op")
					workingSetGetSink = sum
					if expected := uint64(b.N) * uint64(n); (tc.found && found != expected) || (!tc.found && found != 0) {
						b.Fatalf("found %d of %d keys", found, expected)
					}
				})
			}
		})
	}
}
