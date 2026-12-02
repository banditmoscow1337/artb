package artb_test

import (
	"fmt"
	"log"

	"github.com/banditmoscow1337/arena"
	"github.com/banditmoscow1337/artb"
)

func Example() {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		log.Fatal(err)
	}
	defer a.Close()

	tree, err := artb.New[uint64](a)
	if err != nil {
		log.Fatal(err)
	}
	defer tree.Close()

	s := tree.NewSession()
	defer s.Close()

	s.ReplaceOrInsert(10, 100)
	s.ReplaceOrInsert(20, 200)
	s.ReplaceOrInsert(30, 300)

	if v, ok := s.Get(20); ok {
		fmt.Println("get 20:", v)
	}

	s.GreaterThan(10, func(vals []uint64) bool {
		fmt.Println("greater than 10:", vals)
		return true
	})

	// Output:
	// get 20: 200
	// greater than 10: [200 300]
}

func ExampleSession_GetPinned() {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		log.Fatal(err)
	}
	defer a.Close()

	tree, err := artb.New[uint64](a)
	if err != nil {
		log.Fatal(err)
	}
	defer tree.Close()

	s := tree.NewSession()
	defer s.Close()

	s.Begin()
	for k := uint64(1); k <= 4; k++ {
		s.ReplaceOrInsertPinned(k, k*10)
	}
	var sum uint64
	for k := uint64(1); k <= 4; k++ {
		if v, ok := s.GetPinned(k); ok {
			sum += v
		}
	}
	s.DeletePinned(2)
	s.End()

	fmt.Println("sum:", sum, "size:", tree.Size())

	// Output:
	// sum: 100 size: 3
}

func ExampleSession_RangeKV() {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		log.Fatal(err)
	}
	defer a.Close()

	tree, err := artb.New[uint64](a)
	if err != nil {
		log.Fatal(err)
	}
	defer tree.Close()

	s := tree.NewSession()
	defer s.Close()

	for _, k := range []uint64{5, 10, 15, 20, 25} {
		s.ReplaceOrInsert(k, k*2)
	}

	s.RangeKV(10, 25, func(keys, vals []uint64) bool {
		for i := range keys {
			fmt.Printf("%d=%d ", keys[i], vals[i])
		}
		return true
	})
	fmt.Println()

	// Output:
	// 10=20 15=30 20=40
}

func ExampleToComparableUint64() {
	negZero := -0.0
	posZero := 0.0
	fmt.Println("negZero == posZero:", artb.ToComparableUint64(negZero) == artb.ToComparableUint64(posZero))
	fmt.Println("-10 < 5:", artb.ToComparableUint64(int64(-10)) < artb.ToComparableUint64(int64(5)))

	// Output:
	// negZero == posZero: true
	// -10 < 5: true
}

func ExampleSession_RangeDesc() {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		log.Fatal(err)
	}
	defer a.Close()

	tree, err := artb.New[uint64](a)
	if err != nil {
		log.Fatal(err)
	}
	defer tree.Close()

	s := tree.NewSession()
	defer s.Close()

	for _, k := range []uint64{5, 10, 15, 20, 25} {
		s.ReplaceOrInsert(k, k*2)
	}

	s.RangeDescKV(10, 25, func(keys, vals []uint64) bool {
		for i := range keys {
			fmt.Printf("%d=%d ", keys[i], vals[i])
		}
		return true
	})
	fmt.Println()

	// Output:
	// 20=40 15=30 10=20
}

func ExampleSession_Min() {
	a, err := arena.New(16*1024*1024, arena.WithNonMoving())
	if err != nil {
		log.Fatal(err)
	}
	defer a.Close()

	tree, err := artb.New[uint64](a)
	if err != nil {
		log.Fatal(err)
	}
	defer tree.Close()

	s := tree.NewSession()
	defer s.Close()

	for _, k := range []uint64{30, 10, 50, 20} {
		s.ReplaceOrInsert(k, k*10)
	}

	minK, minV, _ := s.Min()
	maxK, maxV, _ := s.Max()
	fmt.Printf("min=%d:%d max=%d:%d\n", minK, minV, maxK, maxV)

	// Output:
	// min=10:100 max=50:500
}
