package artb

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/banditmoscow1337/arena"
)

const (
	sessionGarbageLimit = 32
	scanBatchSize       = 1024
	sizeShardCount      = 16
	compactLeafQueueCap = 1024
)
const (
	type4 uint8 = iota
	type16
	type48
	type256
	typeBorder // 4
)

type sizeShard struct {
	val atomic.Int64
	_   padCacheLineMinus8
}

// ART type
type compactLeafQueue struct {
	mu       sync.Mutex
	buf      [compactLeafQueueCap]uint64
	head     uint32
	tail     uint32
	count    uint32
	overflow bool
}

// AdaptiveRadixTree is a concurrent, off-heap 64-bit ART / B+ Tree hybrid
// storing pointer-free values of type T in a caller-provided arena.
//
// Multiple goroutines may operate on the same tree concurrently, provided each
// goroutine uses its own [Session] created via [AdaptiveRadixTree.NewSession].
type AdaptiveRadixTree[T any] struct {
	rootOffset     atomic.Uint64
	_              padCacheLineMinus8 // Isolate read-heavy rootOffset from write-heavy sizeShards
	sizeShards     [sizeShardCount]sizeShard
	leafHeadOffset uint64
	arena          *arena.Arena
	sessionPool    sync.Pool
	hebr           hebrManager[T]
	pruneMu        sync.Mutex
	artNeedsPrune  atomic.Bool
	compactLeaves  compactLeafQueue
}

// Session holds per-goroutine state for reading, mutating, scanning, and
// compacting an [AdaptiveRadixTree].
//
// A Session is not safe for concurrent use by multiple goroutines. Always call
// [Session.Close] when finished so retired nodes are flushed and the HEBR
// handle is returned to the pool.
type Session[T any] struct {
	tree      *AdaptiveRadixTree[T]
	handle    *hebrHandle
	sizeShard *sizeShard

	// Unified 2D retirement queue: index 0-3 for ART nodes, 4 for border nodes
	localNodes [5][sessionGarbageLimit]uint64
	localCount [5]uint32
	// Independent write hint and validated read cursor.
	lastLeafOffset uint64
	lastMinKey     uint64
	lastMaxKey     uint64
	pinnedEpoch    uint64
	pinDepth       uint32
	readCursor     leafReadCursor
	scanBatch      []T
	scanKeys       []uint64
	opCount        uint16
}

// A read cursor contains a validated snapshot of one leaf's metadata, not values.
// Both cursors are invalidated by Begin when the pinned generation changes.
type leafReadCursor struct {
	offset  uint64
	next    uint64
	version uint64
	minKey  uint64
	maxKey  uint64
	count   uint16
	slot    uint16
}

type artNode struct {
	version   uint64  // 0..7:   8 bytes (OCC lock / version)
	prefix    uint64  // 8..15:  8 bytes (Left-justified prefix bytes, max 7 bytes)
	numEdges  uint16  // 16..17: 2 bytes (0..256)
	nodeType  uint8   // 18:     1 byte (type4..type256)
	prefixLen uint8   // 19:     1 byte (0..7)
	maxChar   byte    // 20:     1 byte
	_         [3]byte // 21..23: 3 bytes padding -> 24 bytes (8-byte aligned)
}

type node4 struct {
	header   artNode   // 24 bytes
	keys     [4]byte   // 4 bytes (+ 4 bytes alignment padding)
	children [4]uint64 // 32 bytes -> 64 bytes (1 cache line)
}

type node16 struct {
	header   artNode    // 24 bytes
	keys     [16]byte   // 16 bytes
	children [16]uint64 // 128 bytes
}

const node48FullFreeMask uint64 = (uint64(1) << 48) - 1

type node48 struct {
	header   artNode   // 24 bytes
	bitmap   [4]uint64 // 32 bytes
	freeMask uint64    // 8 bytes (header+bitmap+freeMask = 64B = 1 cache line)
	keys     [256]uint8
	children [48]uint64
}

type node256 struct {
	header   artNode   // 24 bytes
	bitmap   [4]uint64 // 32 bytes (header+bitmap = 56B <= 1 cache line)
	children [256]uint64
}

type borderNode[T any] struct {
	version    uint64                 // 8 bytes: OCC lock / version
	nextOffset uint64                 // 8 bytes: Sibling leaf pointer (forward)
	prevOffset uint64                 // 8 bytes: Sibling leaf pointer (backward)
	count      uint16                 // 2 bytes: Number of active items
	_          [6]byte                // Align the immutable range boundary.
	fenceKey   uint64                 // Stable lower bound; keys start at offset 40.
	keys       [BorderCapacity]uint64 // 512 bytes
	vals       [BorderCapacity]T      // Inline values
}

// HEBR
type hebrHandle struct {
	activeEpoch atomic.Int64
	stallEpoch  atomic.Int64
	stallSince  int64
	next        *hebrHandle
	_           padHebrHandle
}

type ebrShard[T any] struct {
	mu           sync.Mutex
	retiredNodes [epochCount][5][]uint64
	_            padEbrShard
}

type hebrManager[T any] struct {
	globalEpoch    atomic.Uint64
	_              padCacheLineMinus8
	garbageCount   atomic.Int64
	_              padCacheLineMinus8
	headHandle     atomic.Pointer[hebrHandle]
	_              padCacheLineMinus8
	reclaimMu      sync.Mutex
	_              padCacheLineMinus8
	handlePool     sync.Pool
	_              [cacheLineSize]byte // Separate the pool from the first shard.
	shards         [hebrShards]ebrShard[T]
	reclaimBufs    [hebrShards][5][]uint64
	stallThreshold time.Duration
	stallCount     atomic.Uint64
	onStall        func(epoch uint64, duration time.Duration)
}
