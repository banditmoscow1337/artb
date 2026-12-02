//go:build !arm64 && !amd64

package artb

import "unsafe"

func reverseCopy8(dst, src unsafe.Pointer, n int) {
	if n <= 0 {
		return
	}
	d := unsafe.Slice((*uint64)(dst), n)
	s := unsafe.Slice((*uint64)(src), n)
	i, j := 0, n-1
	for i+3 < n {
		d[i] = s[j]
		d[i+1] = s[j-1]
		d[i+2] = s[j-2]
		d[i+3] = s[j-3]
		i += 4
		j -= 4
	}
	for i < n {
		d[i] = s[j]
		i++
		j--
	}
}
