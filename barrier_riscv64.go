//go:build riscv64

package artb

import (
	"sync/atomic"
	"unsafe"
)

type leafVersionCheck struct {
	addr uintptr
	v1   uint64
}

func validateLeafRun(checks *leafVersionCheck, count int) bool {
	loadLoadFence()
	s := unsafe.Slice(checks, count)
	for i := range s {
		if atomic.LoadUint64((*uint64)(unsafe.Pointer(s[i].addr))) != s[i].v1 {
			return false
		}
	}
	return true
}

//go:noescape
func loadLoadFence()
