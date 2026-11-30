package artb

import (
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"slices"
	"sort"
	"sync"
	"testing"
)

// Compare the raw ART route with an independent search of the ordered leaf
// boundaries. Get alone cannot expose a routing regression: sibling traversal
// can repair a wrong starting leaf and hide the extra dependent memory loads.
func checkRoutes(t *testing.T, tree *AdaptiveRadixTree[uint64], queries []uint64) {
	t.Helper()
	var fences, offsets []uint64
	for off := tree.leafHeadOffset; off != 0; {
		n := (*borderNode[uint64])(tree.arena.GetPtr(off))
		fences = append(fences, n.fenceKey)
		offsets = append(offsets, off)
		off = n.nextOffset
	}
	probes := append([]uint64{0, math.MaxUint64}, queries...)
	for _, fence := range fences {
		probes = append(probes, fence)
		if fence != 0 {
			probes = append(probes, fence-1)
		}
		if fence != math.MaxUint64 {
			probes = append(probes, fence+1)
		}
	}
	for _, key := range probes {
		idx := sort.Search(len(fences), func(i int) bool { return fences[i] > key }) - 1
		got := tree.routeToBorderNode(key)
		if got == 0 {
			got = tree.leafHeadOffset
		}
		if got != offsets[idx] {
			n := (*borderNode[uint64])(tree.arena.GetPtr(got))
			t.Fatalf("key %#016x: route fence %#016x, want %#016x", key, n.fenceKey, fences[idx])
		}
	}
}

func TestTree_RoutesDirectlyToOwningLeaf(t *testing.T) {
	for _, distribution := range []string{"dense", "prefixes", "full_width"} {
		t.Run(distribution, func(t *testing.T) {
			tree, s := newScanTree(t)
			rng := rand.New(rand.NewSource(139))
			keys := make([]uint64, 1<<14)
			for i := range keys {
				switch distribution {
				case "dense":
					keys[i] = 2 * uint64(i)
				case "prefixes":
					keys[i] = uint64(i/64)<<56 | 0x0010203040506000 | uint64(i%64)*2
				case "full_width":
					keys[i] = rng.Uint64()
				}
			}
			keys = append(keys, 0, 1, math.MaxUint64-1, math.MaxUint64)
			slices.Sort(keys)
			keys = slices.Compact(keys)
			for _, i := range rng.Perm(len(keys)) {
				s.ReplaceOrInsert(keys[i], keys[i]^0xdeadbeef)
			}
			queries := append([]uint64(nil), keys...)
			for _, key := range keys {
				if key != math.MaxUint64 {
					queries = append(queries, key+1)
				}
			}
			for i := 0; i < 1024; i++ {
				queries = append(queries, rng.Uint64())
			}
			checkRoutes(t, tree, queries)

			// Leave empty radix subtrees, including nested ones, between two
			// surviving ranges. The predecessor search must backtrack over them.
			lo, hi := len(keys)/8, len(keys)*7/8
			for _, key := range keys[lo:hi] {
				if !s.Delete(key) {
					t.Fatalf("Delete(%d) failed", key)
				}
			}
			s.PruneEmptyLeaves()
			checkRoutes(t, tree, queries)
			for _, i := range rng.Perm(hi - lo) {
				key := keys[lo+i]
				s.ReplaceOrInsert(key, key^0xdeadbeef)
			}
			checkRoutes(t, tree, queries)
		})
	}
}

// A controlled index fixture exercises every fanout and compressed-prefix
// length, without depending on where border splits happen to fall.
func TestTree_RouteAcrossCompressedPrefixes(t *testing.T) {
	for _, fanout := range []int{4, 16, 48, 256} {
		for depth := 0; depth < 8; depth++ {
			t.Run(fmt.Sprintf("edges_%d/depth_%d", fanout, depth), func(t *testing.T) {
				tree, s := newScanTree(t)
				shift := (7 - depth) * 8
				var fences []uint64
				for i := 0; i < fanout; i++ {
					char := uint64(i * 255 / (fanout - 1))
					fence := (uint64(0x2020202020202020) &^ (uint64(255) << shift)) | char<<shift
					if fence != 0 {
						fences = append(fences, fence)
					}
				}
				prev := tree.leafHeadOffset
				for _, fence := range fences {
					off := s.allocBorderNode()
					n := (*borderNode[uint64])(tree.arena.GetPtr(off))
					n.fenceKey, n.prevOffset = fence, prev
					(*borderNode[uint64])(tree.arena.GetPtr(prev)).nextOffset = off
					s.insertARTIndex(fence, off)
					prev = off
				}
				var queries []uint64
				for _, fence := range fences {
					// Change every byte, including bytes inside the compressed
					// prefix and those below the discriminating edge.
					for bit := 0; bit < 64; bit += 8 {
						queries = append(queries, fence^(uint64(1)<<bit), fence^(uint64(128)<<bit))
					}
				}
				checkRoutes(t, tree, queries)
				// First remove only border leaves, deliberately retaining empty
				// ART branches to exercise the router's concurrent-prune fallback.
				for off := tree.leafHeadOffset; off != 0; {
					node := (*borderNode[uint64])(tree.arena.GetPtr(off))
					next := node.nextOffset
					s.tryUnlinkLeaf(off, node)
					off = next
				}
				checkRoutes(t, tree, queries)
				s.PruneEmptyLeaves()
				checkRoutes(t, tree, queries)
				root := (*artNode)(tree.arena.GetPtr(tree.rootOffset.Load()))
				if root.numEdges != 0 {
					t.Fatal("pruning left empty ART branches reachable from the root")
				}
			})
		}
	}
}

func TestTree_ReadDuringRoutingChanges(t *testing.T) {
	tree, writer := newScanTree(t)
	var stable []uint64
	for i := uint64(0); i < 256; i += 8 {
		key := i<<56 | 1
		stable = append(stable, key)
		writer.ReplaceOrInsert(key, key^0xdeadbeef)
	}
	done := make(chan struct{})
	var readers, started sync.WaitGroup
	readers.Add(4)
	started.Add(4)
	for i := 0; i < 4; i++ {
		go func() {
			defer readers.Done()
			s := tree.NewSession()
			defer s.Close()
			started.Done()
			for {
				s.Begin()
				for _, key := range stable {
					value, ok := s.GetPinned(key)
					if !ok || value != key^0xdeadbeef {
						s.End()
						t.Errorf("stable Get(%#x) = (%#x, %t)", key, value, ok)
						return
					}
				}
				s.End()
				select {
				case <-done:
					return
				default:
				}
			}
		}()
	}
	started.Wait()
	for round := 0; round < 3; round++ {
		for group := uint64(0); group < 256; group++ {
			for i := uint64(128); i < 256; i++ {
				key := group<<56 | i
				writer.ReplaceOrInsert(key, key)
			}
		}
		for group := uint64(0); group < 256; group++ {
			for i := uint64(128); i < 256; i++ {
				writer.Delete(group<<56 | i)
			}
		}
		writer.PruneEmptyLeaves()
	}
	close(done)
	readers.Wait()
	checkRoutes(t, tree, stable)
}

func TestTree_ConcurrentPruneAndInsert(t *testing.T) {
	tree, setup := newScanTree(t)
	const groups, width, rounds = 64, 128, 3
	var keys []uint64
	for group := 0; group < groups; group++ {
		for i := 0; i < width; i++ {
			key := uint64(group)<<56 | 2*uint64(i)
			keys = append(keys, key)
			setup.ReplaceOrInsert(key, key)
		}
	}
	stop := make(chan struct{})
	var pruners, ready sync.WaitGroup
	pruners.Add(2)
	ready.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer pruners.Done()
			s := tree.NewSession()
			defer s.Close()
			ready.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				s.PruneEmptyLeaves()
				runtime.Gosched()
			}
		}()
	}
	ready.Wait()
	var writers sync.WaitGroup
	writers.Add(2)
	for worker := 0; worker < 2; worker++ {
		go func(worker int) {
			defer writers.Done()
			s := tree.NewSession()
			defer s.Close()
			for round := uint64(1); round <= rounds; round++ {
				for group := worker; group < groups; group += 2 {
					for i := 0; i < width; i++ {
						key := uint64(group)<<56 | 2*uint64(i)
						if !s.Delete(key) {
							t.Errorf("Delete(%#x) failed in round %d", key, round)
							return
						}
					}
				}
				s.PruneEmptyLeaves()
				for group := worker; group < groups; group += 2 {
					for i := 0; i < width; i++ {
						key := uint64(group)<<56 | 2*uint64(i)
						s.ReplaceOrInsert(key, key^round)
					}
				}
			}
		}(worker)
	}
	writers.Wait()
	close(stop)
	pruners.Wait()
	if tree.Size() != int64(len(keys)) {
		t.Fatalf("Size() = %d, want %d", tree.Size(), len(keys))
	}
	for _, key := range keys {
		if value, ok := setup.Get(key); !ok || value != key^rounds {
			t.Fatalf("Get(%#x) = (%#x, %t)", key, value, ok)
		}
	}
	checkRoutes(t, tree, keys)
}
