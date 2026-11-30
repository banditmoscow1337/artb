package artb

import (
	"encoding/binary"
	"math"
	"unsafe"
)

// Numeric constrains keys supported by the order-preserving numeric encoding helpers.
type Numeric interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr |
		~float32 | ~float64
}

// EncodeNumberTo encodes n into an order-preserving big-endian byte representation
// written into buf, which must be at least unsafe.Sizeof(n) bytes long (up to 8).
// For floating-point values, -0.0 is normalized to +0.0; NaN values are not
// canonicalized (positive NaN bit patterns sort above +Inf; negative NaNs sort
// below -Inf).
func EncodeNumberTo[T Numeric](n T, buf []byte) []byte {
	size := int(unsafe.Sizeof(n))
	var u uint64

	if T(1)/T(2) != 0 {
		if size == 4 {
			f := float32(n)
			if f == 0 {
				f = 0
			}
			bits := math.Float32bits(f)
			if bits&(uint32(1)<<31) != 0 {
				bits = ^bits
			} else {
				bits |= uint32(1) << 31
			}
			u = uint64(bits)
		} else {
			u = ToComparableUint64(n)
		}
	} else {
		u = uint64(n)
		var zero T
		if zero-1 < zero {
			u ^= uint64(1) << (size*8 - 1)
		}
	}
	switch size {
	case 1:
		buf[0] = byte(u)
	case 2:
		binary.BigEndian.PutUint16(buf, uint16(u))
	case 4:
		binary.BigEndian.PutUint32(buf, uint32(u))
	case 8:
		binary.BigEndian.PutUint64(buf, u)
	}
	return buf[:size]
}

// GetEncoder returns the order-preserving [EncodeNumberTo] function
// specialized for numeric type T.
func GetEncoder[T Numeric]() func(T, []byte) []byte {
	return EncodeNumberTo[T]
}

// EncodeNumber allocates a new byte slice containing the order-preserving
// big-endian encoding of n. For zero-allocation encoding, use [EncodeNumberTo].
func EncodeNumber[T Numeric](n T) []byte {
	buf := make([]byte, 8)
	return EncodeNumberTo(n, buf)
}

// ToComparableUint64 maps any signed/unsigned integer or IEEE 754 float to a
// uint64 whose unsigned order matches the numeric order of n.
//
// For floating-point inputs, -0.0 is normalized to +0.0 so both map to the same
// key. NaN values are not canonicalized and sort above +Inf (positive NaN bit
// patterns map to the highest uint64 values; negative quiet NaNs map below -Inf).
func ToComparableUint64[T Numeric](n T) uint64 {
	if T(1)/T(2) != 0 {
		f := float64(n)
		if f == 0 {
			f = 0
		}
		u := math.Float64bits(f)
		if u&(uint64(1)<<63) != 0 {
			return ^u
		}
		return u | (uint64(1) << 63)
	}
	var zero T
	if zero-1 < zero {
		return uint64(n) ^ (uint64(1) << 63)
	}
	return uint64(n)
}
