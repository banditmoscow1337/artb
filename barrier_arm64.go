//go:build arm64

package artb

type leafVersionCheck struct {
	addr uintptr
	v1   uint64
}

//go:noescape
func validateLeafRun(checks *leafVersionCheck, count int) bool

//go:noescape
func loadLoadFence()
