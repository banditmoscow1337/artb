package artb

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

// TestEncodeNumber_IntegerBoundaries verifies that extreme integer limits
// maintain strict lexicographical ordering after sign-bit flipping.
func TestEncodeNumber_IntegerBoundaries(t *testing.T) {
	tests := []struct {
		name string
		val  int64
	}{
		{"MinInt64", math.MinInt64},
		{"NegativeOne", -1},
		{"Zero", 0},
		{"PositiveOne", 1},
		{"MaxInt64", math.MaxInt64},
	}

	var previous []byte
	var prevName string
	for _, tc := range tests {
		encoded := EncodeNumber(tc.val)
		if previous != nil {
			if bytes.Compare(previous, encoded) >= 0 {
				t.Fatalf("Ordering failure: %s (%x) should be strictly less than %s (%x)", prevName, previous, tc.name, encoded)
			}
		}
		previous = encoded
		prevName = tc.name
	}
}

// TestEncodeNumber_FloatAnomalies guarantees that IEEE 754 floating-point edge cases
// (Infinity, signed zero, NaN) map to valid lexicographical byte sequences.
func TestEncodeNumber_FloatAnomalies(t *testing.T) {
	// -0.0 must normalize to +0.0 for both float64 and float32.
	negZero64 := math.Copysign(0, -1)
	if ToComparableUint64(negZero64) != ToComparableUint64(float64(0.0)) {
		t.Fatalf("expected ToComparableUint64(-0.0) == ToComparableUint64(+0.0), got %#x vs %#x",
			ToComparableUint64(negZero64), ToComparableUint64(float64(0.0)))
	}
	if !bytes.Equal(EncodeNumber(negZero64), EncodeNumber(float64(0.0))) {
		t.Fatalf("expected EncodeNumber(-0.0) == EncodeNumber(+0.0)")
	}
	negZero32 := float32(negZero64)
	if !bytes.Equal(EncodeNumber(negZero32), EncodeNumber(float32(0.0))) {
		t.Fatalf("expected EncodeNumber(float32(-0.0)) == EncodeNumber(float32(+0.0))")
	}

	tests := []struct {
		name string
		val  float64
	}{
		{"-NaN", math.Copysign(math.NaN(), -1)},
		{"-Inf", math.Inf(-1)},
		{"-MaxFloat", -math.MaxFloat64},
		{"-1.0", -1.0},
		{"+0.0", 0.0},
		{"+1.0", 1.0},
		{"+MaxFloat", math.MaxFloat64},
		{"+Inf", math.Inf(1)},
		{"NaN", math.NaN()},
	}

	var previous []byte
	var prevName string
	for _, tc := range tests {
		encoded := EncodeNumber(tc.val)
		if previous != nil {
			if bytes.Compare(previous, encoded) >= 0 {
				t.Fatalf("Float ordering failure: %s (%x) should be less than %s (%x)", prevName, previous, tc.name, encoded)
			}
		}
		previous = encoded
		prevName = tc.name
	}
}

// TestEncodeNumberTo_AllTypes checks that the type switch covers all defined
// constraints without panicking on `noescape` pointer operations.
func TestEncodeNumberTo_AllTypes(t *testing.T) {
	buf := make([]byte, 8)
	// We only need to ensure these do not panic and return the correct length slice
	if len(EncodeNumberTo(int8(-1), buf)) != 1 {
		t.Fatal("int8 length mismatch")
	}
	if len(EncodeNumberTo(int16(-1), buf)) != 2 {
		t.Fatal("int16 length mismatch")
	}
	if len(EncodeNumberTo(int32(-1), buf)) != 4 {
		t.Fatal("int32 length mismatch")
	}
	if len(EncodeNumberTo(uint8(1), buf)) != 1 {
		t.Fatal("uint8 length mismatch")
	}
	if len(EncodeNumberTo(uint16(1), buf)) != 2 {
		t.Fatal("uint16 length mismatch")
	}
	if len(EncodeNumberTo(uint32(1), buf)) != 4 {
		t.Fatal("uint32 length mismatch")
	}
	if len(EncodeNumberTo(float32(1.0), buf)) != 4 {
		t.Fatal("float32 length mismatch")
	}
}

func TestEncodeNumber(t *testing.T) {
	v1 := binary.BigEndian.Uint64(EncodeNumber(int64(-1)))
	v2 := binary.BigEndian.Uint64(EncodeNumber(int64(0)))
	v3 := binary.BigEndian.Uint64(EncodeNumber(int64(1)))

	if v1 >= v2 || v2 >= v3 {
		t.Fatal("EncodeNumber failed to preserve sequential ordering for int64")
	}
	if ToComparableUint64(int64(-1)) != v1 {
		t.Fatal("EncodeNumber and ToComparableUint64 mismatch for int64")
	}

	// Floats
	f1 := EncodeNumber(float64(1.0))
	if len(f1) != 8 {
		t.Fatalf("expected 8 bytes for float64, got %d", len(f1))
	}
}

func TestToComparableUint64(t *testing.T) {
	if ToComparableUint64(int(-500)) >= ToComparableUint64(int(0)) {
		t.Fatal("expected -500 to be less than 0 in comparable uint64 space")
	}
	if ToComparableUint64(float64(-1.0)) >= ToComparableUint64(float64(0.0)) {
		t.Fatal("expected -1.0 to be less than 0.0 in comparable uint64 space")
	}
}

func checkNumericOrder[T Numeric](t *testing.T, values ...T) {
	t.Helper()
	for i := 1; i < len(values); i++ {
		a, b := values[i-1], values[i]
		if ToComparableUint64(a) >= ToComparableUint64(b) {
			t.Errorf("uint64 encoding is not ordered for %T: %v, %v", a, a, b)
		}
		if bytes.Compare(EncodeNumber(a), EncodeNumber(b)) >= 0 {
			t.Errorf("byte encoding is not ordered for %T: %v, %v", a, a, b)
		}
	}
}

func TestNumericOrderingExtremes(t *testing.T) {
	checkNumericOrder(t, int(-2), -1, 0, 1, 2)
	checkNumericOrder(t, int8(-128), -1, 0, 1, 127)
	checkNumericOrder(t, int16(-32768), -1, 0, 1, 32767)
	checkNumericOrder(t, int32(math.MinInt32), -1, 0, 1, math.MaxInt32)
	checkNumericOrder(t, int64(math.MinInt64), -1, 0, 1, math.MaxInt64)
	checkNumericOrder(t, uint(0), 1, 2, ^uint(0))
	checkNumericOrder(t, uint8(0), 1, 254, 255)
	checkNumericOrder(t, uint16(0), 1, 65534, 65535)
	checkNumericOrder(t, uint32(0), 1, math.MaxUint32-1, math.MaxUint32)
	checkNumericOrder(t, uint64(0), 1, 1<<53, 1<<53+1, math.MaxUint64-1, math.MaxUint64)
	checkNumericOrder(t, uintptr(0), 1, 2, ^uintptr(0))
	checkNumericOrder(t, float32(-math.MaxFloat32), -1, -math.SmallestNonzeroFloat32, 0, math.SmallestNonzeroFloat32, 1, math.MaxFloat32)
	checkNumericOrder(t, math.Inf(-1), -math.MaxFloat64, -1, -math.SmallestNonzeroFloat64, 0, math.SmallestNonzeroFloat64, 1, math.MaxFloat64, math.Inf(1))
}

func TestNumericDefinedEncoding(t *testing.T) {
	type Signed int32
	type ID uint64
	type Sample float32
	checkNumericOrder(t, Signed(math.MinInt32), -1, 0, 1, math.MaxInt32)
	checkNumericOrder(t, ID(0), 1, 1<<53, 1<<53+1, math.MaxUint64)
	checkNumericOrder(t, Sample(-1), 0, 1)
	if !bytes.Equal(EncodeNumber(Signed(-1)), []byte{0x7f, 0xff, 0xff, 0xff}) {
		t.Error("defined int32 must retain the four-byte signed encoding")
	}
	if !bytes.Equal(EncodeNumber(Sample(1)), []byte{0xbf, 0x80, 0, 0}) {
		t.Error("defined float32 must retain the four-byte float encoding")
	}
	if ToComparableUint64(Signed(-1)) != ToComparableUint64(int64(-1)) {
		t.Error("signed integer widths must agree on the uint64 key")
	}
	if ToComparableUint64(Sample(1.5)) != ToComparableUint64(float64(1.5)) {
		t.Error("float32 widening must preserve the uint64 key")
	}
}

func TestNumericKeyTypes(t *testing.T) {
	type ID uint64
	cases := []struct {
		name string
		a, b uint64
	}{
		{"int8", ToComparableUint64(int8(1)), ToComparableUint64(int8(2))},
		{"int16", ToComparableUint64(int16(1)), ToComparableUint64(int16(2))},
		{"int32", ToComparableUint64(int32(1)), ToComparableUint64(int32(2))},
		{"uint8", ToComparableUint64(uint8(1)), ToComparableUint64(uint8(2))},
		{"uint16", ToComparableUint64(uint16(1)), ToComparableUint64(uint16(2))},
		{"uint32", ToComparableUint64(uint32(1)), ToComparableUint64(uint32(2))},
		{"uintptr", ToComparableUint64(uintptr(1)), ToComparableUint64(uintptr(2))},
		{"float32", ToComparableUint64(float32(1)), ToComparableUint64(float32(2))},
		{"defined_uint64", ToComparableUint64(ID(1)), ToComparableUint64(ID(2))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.a >= tc.b {
				t.Fatalf("distinct ordered keys became %d and %d", tc.a, tc.b)
			}
		})
	}
}

func BenchmarkEncodeNumber(b *testing.B) {

	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		_ = EncodeNumber(int64(i))
	}
}

func BenchmarkEncodeNumberTo(b *testing.B) {
	buf := make([]byte, 8)

	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		_ = EncodeNumberTo(int64(i), buf)
	}
}

func BenchmarkGetEncoder(b *testing.B) {
	encoder := GetEncoder[int64]()
	buf := make([]byte, 8)

	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		_ = encoder(int64(i), buf)
	}
}

func BenchmarkToComparableUint64(b *testing.B) {

	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		_ = ToComparableUint64(i)
	}
}
