// Package artb implements a concurrent, off-heap hybrid 64-bit Adaptive Radix
// Tree (ART) and threaded B+ Tree backed by github.com/banditmoscow1337/arena.
//
// Inner routing uses ART nodes (node4, node16, node48, node256) with tagged
// leaf pointers, while keys and values live in contiguous, doubly linked
// 64-entry border leaves ([BorderCapacity]). Reads are lock-free using
// Optimistic Lock Coupling (OLC) with explicit closing read barriers on arm64
// and riscv64, and memory reclamation uses Hybrid Epoch-Based Reclamation
// (HEBR).
//
// Ordered traversal supports both ascending scans ([Session.Range],
// [Session.GreaterThan], [Session.LessThan] and their *KV counterparts) and
// descending scans ([Session.RangeDesc], [Session.GreaterThanDesc],
// [Session.LessThanDesc] and their *KV counterparts), as well as O(1)/O(k)
// extreme-key lookups via [Session.Min] and [Session.Max].
//
// # Safety Invariants
//
//   - Pointer-free values: values of type T are stored in off-heap mmap memory
//     invisible to the Go garbage collector. Store only primitives, fixed-size
//     pointer-free structs, or arena offsets.
//   - Goroutine confinement: each goroutine must obtain its own [Session] via
//     [AdaptiveRadixTree.NewSession] and release it with [Session.Close].
//   - Short pinned batches: [Session.Begin] / [Session.End] batches defer epoch
//     reclamation while active and do not provide cross-key snapshot isolation.
//   - Supported architectures: 64-bit amd64, arm64, and riscv64 (closing OLC
//     read barriers are implemented for arm64 and riscv64; amd64 relies on TSO).
//
// # Arena Configuration
//
// Under delete/insert churn, either initialize the backing arena with
// arena.WithNonMoving() and call a.Trim() periodically after
// [Session.PruneEmptyLeaves] or [Session.CompactLeaves], or—when using default
// compacting arena regions—call [Session.Compact] periodically to evacuate
// sparse regions and reclaim memory.
package artb
