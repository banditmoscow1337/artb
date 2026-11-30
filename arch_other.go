//go:build !amd64 && !arm64 && !riscv64

package artb

const cacheLineSize = 64

type (
	padCacheLineMinus8 [cacheLineSize - 8]byte
	padHebrHandle      [32]byte // 32-byte header + 32 bytes = 64 bytes total
	padEbrShard        [80]byte // 368-byte fields + 80 bytes; adjacent shards cannot share a cache line.
)
