package artb

import (
	"math"
	"testing"

	"github.com/banditmoscow1337/arena"
)

func TestRangeKV_GreaterThanKV_LessThanKV(t *testing.T) {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer tree.Close()

	s := tree.NewSession()
	defer s.Close()

	keys := []uint64{0, 1, 10, 64, 128, 1000, math.MaxUint64 - 1, math.MaxUint64}
	for _, k := range keys {
		s.ReplaceOrInsert(k, k^0x5555)
	}

	var gotK, gotV []uint64
	s.RangeKV(10, math.MaxUint64, func(ks, vs []uint64) bool {
		if len(ks) != len(vs) {
			t.Fatalf("mismatched batch lengths: %d vs %d", len(ks), len(vs))
		}
		gotK = append(gotK, ks...)
		gotV = append(gotV, vs...)
		return true
	})
	wantK := []uint64{10, 64, 128, 1000, math.MaxUint64 - 1}
	if len(gotK) != len(wantK) {
		t.Fatalf("RangeKV keys = %v, want %v", gotK, wantK)
	}
	for i, k := range wantK {
		if gotK[i] != k || gotV[i] != (k^0x5555) {
			t.Fatalf("RangeKV[%d] = (%d, %d), want (%d, %d)", i, gotK[i], gotV[i], k, k^0x5555)
		}
	}

	gotK, gotV = nil, nil
	s.GreaterThanKV(1000, func(ks, vs []uint64) bool {
		gotK = append(gotK, ks...)
		gotV = append(gotV, vs...)
		return true
	})
	if len(gotK) != 2 || gotK[0] != math.MaxUint64-1 || gotK[1] != math.MaxUint64 || gotV[1] != (math.MaxUint64^0x5555) {
		t.Fatalf("GreaterThanKV(1000) = (%v, %v)", gotK, gotV)
	}

	gotK, gotV = nil, nil
	s.LessThanKV(64, func(ks, vs []uint64) bool {
		gotK = append(gotK, ks...)
		gotV = append(gotV, vs...)
		return true
	})
	if len(gotK) != 3 || gotK[0] != 0 || gotK[1] != 1 || gotK[2] != 10 {
		t.Fatalf("LessThanKV(64) = %v, want [0 1 10]", gotK)
	}

	calls := 0
	s.RangeKV(0, math.MaxUint64, func(ks, vs []uint64) bool {
		calls++
		return false
	})
	if calls != 1 || s.pinDepth != 0 {
		t.Fatalf("early stop: calls=%d pinDepth=%d", calls, s.pinDepth)
	}
}

func TestTree_NewErrorAndClose(t *testing.T) {
	if _, err := New[uint64](nil); err == nil {
		t.Fatal("expected error from New(nil)")
	}

	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	s := tree.NewSession()
	for k := uint64(0); k < 512; k++ {
		s.ReplaceOrInsert(k, k)
	}
	s.Close()

	tree.Close()
	if tree.getRootOffset() != 0 || tree.leafHeadOffset != 0 || tree.Size() != 0 {
		t.Fatalf("expected zeroed state after Close: root=%d head=%d size=%d",
			tree.getRootOffset(), tree.leafHeadOffset, tree.Size())
	}
	tree.Close()
}

func TestNumericHelpers_GetInsertDelete(t *testing.T) {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[int64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer tree.Close()

	s := tree.NewSession()
	defer s.Close()

	ReplaceOrInsert(s, int64(-42), int64(420))
	ReplaceOrInsert(s, int64(7), int64(70))

	if v, ok := Get(s, int64(-42)); !ok || v != 420 {
		t.Fatalf("Get(-42) = (%d, %v), want (420, true)", v, ok)
	}
	if !Delete(s, int64(-42)) {
		t.Fatal("Delete(-42) returned false")
	}
	if Delete(s, int64(-42)) {
		t.Fatal("second Delete(-42) returned true")
	}
	if _, ok := Get(s, int64(-42)); ok {
		t.Fatal("deleted key -42 still present")
	}
	if tree.Size() != 1 {
		t.Fatalf("Size() = %d, want 1", tree.Size())
	}
}

func TestSession_BatchLifecyclePanics(t *testing.T) {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer tree.Close()

	expectPanic := func(name string, fn func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s did not panic", name)
				}
			}()
			fn()
		})
	}

	s := tree.NewSession()
	defer s.Close()

	expectPanic("ReplaceOrInsertPinned_without_Begin", func() {
		s.ReplaceOrInsertPinned(1, 1)
	})
	expectPanic("End_without_Begin", func() {
		s.End()
	})
	expectPanic("Close_during_Begin", func() {
		s.Begin()
		defer s.End()
		s.Close()
	})
}
