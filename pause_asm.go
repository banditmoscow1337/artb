//go:build arm64 || amd64

package artb

//go:noescape
func cpuPause(cycles uint32)
