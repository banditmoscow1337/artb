package artb

import (
	"math/rand"
	"testing"

	"github.com/banditmoscow1337/arena"
)

// Exercise different ART shapes rather than only small, densely packed keys.
// The odd multiplier is a permutation of uint64, so full_width has no duplicates.
func BenchmarkTree_GetKeyDistributions(b *testing.B) {
	for _, distribution := range []string{"dense_even", "common_prefix", "full_width"} {
		b.Run(distribution, func(b *testing.B) {
			const n = 1 << 16
			a, err := arena.New(64 << 20)
			if err != nil {
				b.Fatal(err)
			}
			defer a.Close()
			tree, err := New[uint64](a)
			if err != nil {
				b.Fatalf("New failed: %v", err)
			}
			s := tree.NewSession()
			defer s.Close()
			keys := make([]uint64, n)
			for i := range keys {
				switch distribution {
				case "dense_even":
					keys[i] = 2 * uint64(i)
				case "common_prefix":
					keys[i] = 0x7f10203040000000 | 2*uint64(i)
				case "full_width":
					keys[i] = uint64(i) * 0x9e3779b97f4a7c15
				}
			}
			for _, i := range rand.New(rand.NewSource(139)).Perm(n) {
				s.ReplaceOrInsert(keys[i], keys[i]^0xdeadbeef)
			}
			rand.New(rand.NewSource(170)).Shuffle(n, func(i, j int) {
				keys[i], keys[j] = keys[j], keys[i]
			})
			var found, sum uint64
			b.ReportAllocs()
			for b.Loop() {
				for _, key := range keys {
					value, ok := s.Get(key)
					if ok {
						found++
						sum += value
					}
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/(float64(b.N)*n), "ns/lookup")
			b.ReportMetric(n, "lookups/op")
			workloadBenchmarkSum = sum
			if want := uint64(b.N) * n; found != want {
				b.Fatalf("found %d keys, want %d", found, want)
			}
		})
	}
}
