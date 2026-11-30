# artb

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

`artb` is a concurrent, off-heap hybrid 64-bit Adaptive Radix Tree (ART) and threaded B+ Tree for Go, engineered for low-latency point lookups and sequential range scans on 8-byte keys (`uint64`, `int64`, `float64`).

Inner routing uses ART nodes (`node4`, `node16`, `node48`, `node256`), while values live in contiguous, linked 64-entry `borderNode` leaves backed by [`github.com/banditmoscow1337/arena`](https://github.com/banditmoscow1337/arena).

## Features

- **ART / B+ Tree hybrid:** $O(k)$ radix routing with horizontal leaf-linked scans (`Range`/`RangeKV`, `GreaterThan`/`GreaterThanKV`, `LessThan`/`LessThanKV`) that skip vertical traversal after the initial lookup.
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

	session.GreaterThan(100000, func(batch []int) bool {
		for _, v := range batch {
			fmt.Println("Scanned:", v)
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
| `BenchmarkTree_Get_Sequential-8` | `10.37 ns/op` | includes `DMB ISHLD` OLC barrier | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Get_Random-8` | `169.6 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Get_Parallel-8` | `32.34 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Insert_Sequential-8` | `22.48 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Insert_Random-8` | `323.8 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Insert_Parallel-8` | `11.13 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Delete_Random-8` | `400.0 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Delete_Parallel-8` | `109.7 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Mixed_Read90_Write10-8` | `45.26 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Mixed_Read50_Write50-8` | `90.85 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Range-8` | `1243 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_Range_Parallel-8` | `741.2 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkScanForwardFixed/Range-8` | `1273 ns/op` | `31433.29 MB/s` | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_ChurnFixed-8` | `123.5 ns/op` | `2.000 mutations/op` | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_UpdateParallelContention/disjoint_leaves-8` | `11.58 ns/op` | — | `0 B/op, 0 allocs/op` |
| `BenchmarkTree_UpdateParallelContention/same_leaf-8` | `34.92 ns/op` | — | `0 B/op, 0 allocs/op` |

<details>
<summary>Full benchmark output (go test -bench . -benchmem)</summary>

```text
goos: darwin
goarch: arm64
pkg: github.com/banditmoscow1337/artb
cpu: Apple M1
BenchmarkTree_Insert_Sequential-8               54425779                22.48 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Insert_Random-8                    6842692               323.8 ns/op             0 B/op          0 allocs/op
BenchmarkTree_Insert_Parallel-8                 106183532               11.13 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Delete_Random-8                    6385206               400.0 ns/op             0 B/op          0 allocs/op
BenchmarkTree_Get_Sequential-8                  100000000               10.37 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Get_Random-8                       6687015               169.6 ns/op             0 B/op          0 allocs/op
BenchmarkTree_Get_Parallel-8                    39499995                32.34 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Range-8                             861320              1243 ns/op               0 B/op          0 allocs/op
BenchmarkTree_GreaterThan-8                       874008              1320 ns/op               0 B/op          0 allocs/op
BenchmarkTree_LessThan-8                          932322              1197 ns/op               0 B/op          0 allocs/op
BenchmarkScanForwardFixed/Range-8                 906825              1273 ns/op        31433.29 MB/s          0 B/op          0 allocs/op
BenchmarkScanForwardFixed/GreaterThan-8           894626              1255 ns/op        31864.14 MB/s          0 B/op          0 allocs/op
BenchmarkScanForwardFixed/LessThan-8              925970              1256 ns/op        31850.21 MB/s          0 B/op          0 allocs/op
BenchmarkTree_Mixed_Read90_Write10-8            28699550                45.26 ns/op            0 B/op          0 allocs/op
BenchmarkTree_Range_Parallel-8                   1619902               741.2 ns/op             0 B/op          0 allocs/op
BenchmarkTree_Mixed_Read50_Write50-8            13175440                90.85 ns/op            0 B/op          0 allocs/op
BenchmarkTree_NodeGrowth_Sequential-8             208668              5734 ns/op               0 B/op          0 allocs/op
BenchmarkTree_Delete_Parallel-8                 15970374               109.7 ns/op             0 B/op          0 allocs/op
BenchmarkEncodeNumber-8                         578987109                2.062 ns/op           0 B/op          0 allocs/op
BenchmarkEncodeNumberTo-8                       579811798                2.063 ns/op           0 B/op          0 allocs/op
BenchmarkGetEncoder-8                           576210544                2.075 ns/op           0 B/op          0 allocs/op
BenchmarkToComparableUint64-8                   547551937                2.177 ns/op           0 B/op          0 allocs/op
BenchmarkTree_GetPinnedBatchSizes/Get-8              202           6087298 ns/op             65536 lookups/op           92.88 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetPinnedBatchSizes/GetPinned/batch_1-8                204           5848894 ns/op             65536 lookups/op           89.25 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetPinnedBatchSizes/GetPinned/batch_64-8               210           5683192 ns/op             65536 lookups/op           86.72 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetPinnedBatchSizes/GetPinned/batch_256-8              208           5709941 ns/op             65536 lookups/op           87.13 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetAfterPrune/cursor_reuse-8                      100000000               10.96 ns/op            0 B/op          0 allocs/op
BenchmarkTree_GetAfterPrune/force_routing-8                     22299582                53.65 ns/op            0 B/op          0 allocs/op
BenchmarkTree_GetKeyDistributions/dense_even-8                       200           5929503 ns/op             65536 lookups/op           90.48 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetKeyDistributions/common_prefix-8                    202           5915540 ns/op             65536 lookups/op           90.26 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetKeyDistributions/full_width-8                       228           5250452 ns/op             65536 lookups/op           80.12 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_4096/hit_full_cycle-8         3891            303474 ns/op              4096 lookups/op           74.09 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_4096/miss_interior_full_cycle-8               3876            301079 ns/op              4096 lookups/op           73.51 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_65536/hit_full_cycle-8                         201           5944434 ns/op             65536 lookups/op           90.70 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_65536/miss_interior_full_cycle-8               201           5938476 ns/op             65536 lookups/op           90.61 ns/lookup        0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_1048576/hit_full_cycle-8                         6         188281688 ns/op           1048576 lookups/op          179.6 ns/lookup         0 B/op          0 allocs/op
BenchmarkTree_GetWorkingSetSizes/keys_1048576/miss_interior_full_cycle-8               7         151286679 ns/op           1048576 lookups/op          144.3 ns/lookup         0 B/op          0 allocs/op
BenchmarkTree_GetHitMissFixed/hit_uniform-8                                     13463680                88.71 ns/op            0 B/op          0 allocs/op
BenchmarkTree_GetHitMissFixed/hit_hot64-8                                       91602472                12.66 ns/op            0 B/op          0 allocs/op
BenchmarkTree_GetHitMissFixed/miss_interior-8                                   13368579                88.52 ns/op            0 B/op          0 allocs/op
BenchmarkTree_ReplaceExistingFixed/hot64-8                                      58681617                19.67 ns/op            0 B/op          0 allocs/op
BenchmarkTree_ReplaceExistingFixed/uniform-8                                    13339718                89.13 ns/op            0 B/op          0 allocs/op
BenchmarkTree_ChurnFixed-8                                                       9665340               123.5 ns/op               2.000 mutations/op            0 B/op          0 allocs/op
BenchmarkTree_RangeWidthFixed/values_1-8                                        46863252                25.47 ns/op              1.000 values/op               0 B/op          0 allocs/op
BenchmarkTree_RangeWidthFixed/values_64-8                                       14174434                83.05 ns/op             64.00 values/op        0 B/op          0 allocs/op
BenchmarkTree_RangeWidthFixed/values_1024-8                                       943977              1249 ns/op              1024 values/op           0 B/op          0 allocs/op
BenchmarkTree_RangeWidthFixed/values_8192-8                                       118442             10496 ns/op              8192 values/op           0 B/op          0 allocs/op
BenchmarkTree_UpdateParallelContention/same_leaf-8                              35684828                34.92 ns/op            0 B/op          0 allocs/op
BenchmarkTree_UpdateParallelContention/disjoint_leaves-8                        100000000               11.58 ns/op            0 B/op          0 allocs/op
```

</details>

## Safety & Caveats

- **No Go pointers in `T`:** Payloads live in off-heap `mmap` memory invisible to the Go GC. Store only primitives, fixed-size pointer-free structs, or arena offsets.
- **Session confinement:** Each goroutine must use its own `Session` and call `Close()` when done.
- **Short pinned batches:** `GetPinned`, `ReplaceOrInsertPinned`, and `DeletePinned` require an active `Begin()`/`End()` pair. Keep batches short because an active pin defers epoch reclamation and does not provide cross-key snapshot isolation.
- **Supported architectures:** 64-bit `amd64`, `arm64`, and `riscv64` (closing OLC read barriers are provided for `arm64` and `riscv64`; `amd64` relies on TSO). Other weakly ordered architectures are not supported.

## License

[MIT](LICENSE)
