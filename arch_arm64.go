//go:build arm64

package artb

const cacheLineSize = 128

type (
	padCacheLineMinus8 [cacheLineSize - 8]byte
	padHebrHandle      [96]byte  // 32-byte header + 96 bytes = 128 bytes total
	padEbrShard        [144]byte // 368-byte fields + 144 bytes = 512 bytes total (4 cache lines)
)
