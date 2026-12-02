# artb

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

`artb` is a concurrent, off-heap hybrid 64-bit Adaptive Radix Tree (ART) and threaded B+ Tree for Go, engineered for low-latency point lookups and bidirectional sequential range scans on 8-byte keys (`uint64`, `int64`, `float64`).

Inner routing uses ART nodes (`node4`, `node16`, `node48`, `node256`), while values live in contiguous, doubly linked 64-entry `borderNode` leaves backed by [`github.com/banditmoscow1337/arena`](https://github.com/banditmoscow1337/arena).

## Features

- **ART / B+ Tree hybrid:** $O(k)$ radix routing with bidirectional horizontal leaf-linked scans (`Range`/`RangeKV`, `GreaterThan`/`GreaterThanKV`, `LessThan`/`LessThanKV`, and descending `RangeDesc`/`RangeDescKV`, `GreaterThanDesc`/`GreaterThanDescKV`, `LessThanDesc`/`LessThanDescKV`) plus `Min()`/`Max()` extreme-key lookups.
- **8-byte comparable keys:** Native `uint64` keys with order-preserving encoding helpers for signed integers and floats.
- **Off-heap arena storage:** Zero-GC allocation with full 64-bit offsets (including >4 GiB mappings) via `arena`.
- **Optimistic Lock Coupling (OLC):** Lock-free reads validated with version checks and explicit closing read barriers on `arm64` and `riscv64`.
- **Hybrid Epoch-Based Reclamation (HEBR):** Deferred node reclamation without stalling concurrent readers, with stall detection.

## Installation

```bash
go get github.com/banditmoscow1337/artb
```

## Quick Start

```go
package main

import (
	"fmt"
	"log"

	"github.com/banditmoscow1337/arena"
	"github.com/banditmoscow1337/artb"
)

func main() {
	a, err := arena.New(uint64(8)<<30, arena.WithNonMoving()) // 8 GiB virtual mapping
	if err != nil {
		log.Fatalf("failed to allocate arena: %v", err)
	}
	defer a.Close()

	tree, err := artb.New[int](a)
	if err != nil {
		log.Fatalf("failed to create tree: %v", err)
	}
	defer tree.Close()

	session := tree.NewSession()
	defer session.Close()

	session.ReplaceOrInsert(100500, 42)

	if val, found := session.Get(100500); found {
		fmt.Println("Found:", val)
	}

	if minK, minV, ok := session.Min(); ok {
		fmt.Println("Min:", minK, minV)
	}
	if maxK, maxV, ok := session.Max(); ok {
		fmt.Println("Max:", maxK, maxV)
	}

	session.GreaterThan(100000, func(batch []int) bool {
		for _, v := range batch {
			fmt.Println("Scanned asc:", v)
		}
		return true
	})

	session.RangeDesc(100000, 200000, func(batch []int) bool {
		for _, v := range batch {
			fmt.Println("Scanned desc:", v)
		}
		return true
	})
}
```

> **Arena configuration note:** Under heavy delete/insert churn, the simplest setup is `arena.WithNonMoving()` combined with periodic `session.PruneEmptyLeaves()` (or `session.CompactLeaves()`) and `a.Trim()`. If you use the default compacting `arena` mode, call `session.Compact()` periodically to merge half-empty leaves, evacuate nodes from sparse regions, and reclaim memory.

### Batched Operations

Use `Begin`/`End` with `GetPinned`, `ReplaceOrInsertPinned`, or `DeletePinned` to amortize epoch pin/unpin overhead across short batches (e.g. 64–256 ops). This is especially impactful on `amd64`, where `atomic.Store` lowers to `XCHG` (~15–20 ns per `Begin`/`End` pair):

```go
func readBatch(s *artb.Session[uint64], keys []uint64) uint64 {
	s.Begin()
	defer s.End()
	var sum uint64
	for _, k := range keys {
		if v, ok := s.GetPinned(k); ok {
			sum += v
		}
	}
	return sum
}
```

## Benchmarks

Measured on Apple M1 (`darwin/arm64`, 8 cores, via `go test -bench . -benchmem`). `B/op` reflects Go heap allocations only (excluding off-heap arena `mmap` usage).

| Benchmark | Time / op | Throughput / Notes | Allocs / op |
| :--- | ---: | :--- | ---: |
| `BenchmarkTree_Get_Sequential-8` | `10.35 ns/op` | includes `DMB ISHLD` OLC barrier | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Get_Random-8` | `167.4 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Get_Parallel-8` | `31.25 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Min-8` | `8.239 ns/op` | head-leaf OLC read | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Max/cursor_reuse-8` | `8.554 ns/op` | cached tail-leaf cursor | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Max/force_routing-8` | `47.75 ns/op` | ART rightmost descent | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Insert_Sequential-8` | `21.93 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Insert_Random-8` | `331.1 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Insert_Parallel-8` | `12.77 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Delete_Random-8` | `394.3 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Delete_Parallel-8` | `112.5 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Mixed_Read90_Write10-8` | `42.73 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Mixed_Read50_Write50-8` | `88.36 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Range-8` | `1248 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Range_Parallel-8` | `742.7 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkScanForwardFixed/Range-8` | `1250 ns/op` | `32005.04 MB/s` | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_RangeDesc-8` | `1516 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_RangeDesc_Parallel-8` | `1025 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkScanBackwardFixed/RangeDesc-8` | `1561 ns/op` | `25631.75 MB/s` | `0 B/op, 0 allocs/op` |
| `BenchmarkScanBackwardFixed/GreaterThanDesc-8` | `1500 ns/op` | `26664.30 MB/s` | `0 B/op, 0 allocs/op` |
| `BenchmarkScanBackwardFixed/LessThanDesc-8` | `1517 ns/op` | `26372.36 MB/s` | `0 B/op, 0 allocs/op` |
| `BenchmarkScanBackwardFixed/RangeDescKV-8` | `2992 ns/op` | `13367.93 MB/s` | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_ChurnFixed-8` | `122.9 ns/op` | `2.000 mutations/op` | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_UpdateParallelContention/disjoint_leaves-8` | `8.076 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_UpdateParallelContention/same_leaf-8` | `34.10 ns/op` | — | `0 B/op, 0 allocs/op` |

<details>
<summary>Full benchmark output (go test -bench . -benchmem)</summary>

```text
goos: darwin
goarch: arm64
pkg: github.com/banditmoscow1337/artb
cpu: Apple M1
BenchmarkTree_Insert_Sequential-8               50198791                21.93 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Insert_Random-8                    7761110               331.1 ns/op             0 B/op          0 allocs/op
BenchmarkTree_Insert_Parallel-8                 97431097                12.77 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Delete_Random-8                    6426600               394.3 ns/op             0 B/op          0 allocs/op
BenchmarkTree_Get_Sequential-8                  100000000               10.35 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Get_Random-8                       7083114               167.4 ns/op             0 B/op          0 allocs/op
BenchmarkTree_Get_Parallel-8                    39971852                31.25 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Range-8                             912200              1248 ns/op               0 B/op          0 allocs/op
BenchmarkTree_GreaterThan-8                       893942              1263 ns/op               0 B/op          0 allocs/op
BenchmarkTree_LessThan-8                          884474              1311 ns/op               0 B/op          0 allocs/op
BenchmarkScanForwardFixed/Range-8                 959666              1250 ns/op        32005.04 MB/s          0 B/op          0 allocs/op
BenchmarkScanForwardFixed/GreaterThan-8           909865              1239 ns/op        32271.73 MB/s          0 B/op          0 allocs/op
BenchmarkScanForwardFixed/LessThan-8              940192              1241 ns/op        32222.24 MB/s          0 B/op          0 allocs/op
BenchmarkTree_Mixed_Read90_Write10-8            29866347                42.73 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Range_Parallel-8                   1568727               742.7 ns/op             0 B/op          0 allocs/op
BenchmarkTree_Mixed_Read50_Write50-8            13310618                88.36 ns/op            0 B/op          0 allocs/op
BenchmarkTree_NodeGrowth_Sequential-8             208312              5745 ns/op               0 B/op          0 allocs/op
BenchmarkTree_Delete_Parallel-8                 16294412               112.5 ns/op             0 B/op          0 allocs/op
BenchmarkTree_RangeDesc-8                         754443              1516 ns/op               0 B/op          0 allocs/op
BenchmarkScanBackwardFixed/RangeDesc-8            731578              1561 ns/op        25631.75 MB/s          0 B/op          0 allocs/op
BenchmarkScanBackwardFixed/GreaterThanDesc-8      769269              1500 ns/op        26664.30 MB/s          0 B/op          0 allocs/op
BenchmarkScanBackwardFixed/LessThanDesc-8         749785              1517 ns/op        26372.36 MB/s          0 B/op          0 allocs/op
BenchmarkScanBackwardFixed/RangeDescKV-8          391544              2992 ns/op        13367.93 MB/s          0 B/op          0 allocs/op
BenchmarkTree_RangeDesc_Parallel-8               1000000              1025 ns/op               0 B/op          0 allocs/op
BenchmarkTree_Min-8                            145522646                 8.239 ns/op           0 B/op          0 allocs/op
BenchmarkTree_Max/cursor_reuse-8               140465617                 8.554 ns/op           0 B/op          0 allocs/op
BenchmarkTree_Max/force_routing-8               24820075                47.75 ns/op            0 B/op          0 allocs/op
BenchmarkEncodeNumber-8                        581826528                 2.061 ns/op           0 B/op          0 allocs/op
BenchmarkEncodeNumberTo-8                      574710807                 2.062 ns/op           0 B/op          0 allocs/op
BenchmarkGetEncoder-8                          580672321                 2.062 ns/op           0 B/op          0 allocs/op
BenchmarkToComparableUint64-8                  546044851                 2.186 ns/op           0 B/op          0 allocs/op
BenchmarkTree_GetPinnedBatchSizes/Get-8              202           5885735 ns/op             65536 lookups/op           89.81 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetPinnedBatchSizes/GetPinned/batch_1-8                206           5783676 ns/op             65536 lookups/op           88.25 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetPinnedBatchSizes/GetPinned/batch_64-8               211           5647625 ns/op             65536 lookups/op           86.18 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetPinnedBatchSizes/GetPinned/batch_256-8              211           5646143 ns/op             65536 lookups/op           86.15 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetAfterPrune/cursor_reuse-8                      100000000               11.05 ns/op            0 B/op          0 allocs/op
BenchmarkTree_GetAfterPrune/force_routing-8                     22464810                52.96 ns/op            0 B/op          0 allocs/op
BenchmarkTree_GetKeyDistributions/dense_even-8                       202           5886581 ns/op             65536 lookups/op           89.82 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetKeyDistributions/common_prefix-8                    202           5889272 ns/op             65536 lookups/op           89.86 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetKeyDistributions/full_width-8                       226           5257375 ns/op             65536 lookups/op           80.22 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_4096/hit_full_cycle-8         3776            311085 ns/op              4096 lookups/op           75.95 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_4096/miss_interior_full_cycle-8               3892            301359 ns/op              4096 lookups/op           73.57 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_65536/hit_full_cycle-8                         201           5936616 ns/op             65536 lookups/op           90.59 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_65536/miss_interior_full_cycle-8               202           5895642 ns/op             65536 lookups/op           89.96 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_1048576/hit_full_cycle-8                         6         183558236 ns/op           1048576 lookups/op          175.1 ns/lookup         0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_1048576/miss_interior_full_cycle-8               7         147485696 ns/op           1048576 lookups/op          140.7 ns/lookup         0 B/op          0 allocs/op
BenchmarkTree_GetHitMissFixed/hit_uniform-8                                     13420491                88.82 ns/op            0 B/op          0 allocs/op
BenchmarkTree_GetHitMissFixed/hit_hot64-8                                       90920854                12.66 ns/op            0 B/op          0 allocs/op
BenchmarkTree_GetHitMissFixed/miss_interior-8                                   13430272                88.22 ns/op            0 B/op          0 allocs/op
BenchmarkTree_ReplaceExistingFixed/hot64-8                                      60937291                19.30 ns/op            0 B/op          0 allocs/op
BenchmarkTree_ReplaceExistingFixed/uniform-8                                    13342178                88.99 ns/op            0 B/op          0 allocs/op
BenchmarkTree_ChurnFixed-8                                                       9681267               122.9 ns/op               2.000 mutations/op            0 B/op          0 allocs/op
BenchmarkTree_RangeWidthFixed/values_1-8                                        47128437                25.49 ns/op              1.000 values/op               0 B/op          0 allocs/op
BenchmarkTree_RangeWidthFixed/values_64-8                                       14056047                84.56 ns/op             64.00 values/op        0 B/op          0 allocs/op
BenchmarkTree_RangeWidthFixed/values_1024-8                                       947551              1242 ns/op              1024 values/op           0 B/op          0 allocs/op
BenchmarkTree_RangeWidthFixed/values_8192-8                                       118962             10015 ns/op              8192 values/op           0 B/op          0 allocs/op
BenchmarkTree_UpdateParallelContention/same_leaf-8                              36983007                34.10 ns/op            0 B/op          0 allocs/op
BenchmarkTree_UpdateParallelContention/disjoint_leaves-8                        309557956                8.076 ns/op           0 B/op          0 allocs/op
```

</details>

## Safety & Caveats

- **No Go pointers in `T`:** Payloads live in off-heap `mmap` memory invisible to the Go GC. Store only primitives, fixed-size pointer-free structs, or arena offsets.
- **Session confinement:** Each goroutine must use its own `Session` and call `Close()` when done.
- **Short pinned batches:** `GetPinned`, `ReplaceOrInsertPinned`, and `DeletePinned` require an active `Begin()`/`End()` pair. Keep batches short because an active pin defers epoch reclamation and does not provide cross-key snapshot isolation.
- **Supported architectures:** 64-bit `amd64`, `arm64`, and `riscv64` (closing OLC read barriers are provided for `arm64` and `riscv64`; `amd64` relies on TSO). Other weakly ordered architectures are not supported.

## License

[MIT](LICENSE)
