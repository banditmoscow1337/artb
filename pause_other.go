//go:build !arm64 && !amd64

package artb

import "runtime"

func cpuPause(_ uint32) {
	runtime.Gosched()
}
