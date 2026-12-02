//go:build amd64

package artb

import "unsafe"

//go:noescape
func reverseCopy8(dst, src unsafe.Pointer, n int)
