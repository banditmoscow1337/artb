package artb

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/banditmoscow1337/arena"
)

// tornCheckVal is a 64-byte value whose words satisfy a cross-word invariant
// so any torn OLC read across cache-line words is detected immediately.
type tornCheckVal [8]uint64

const tornMixPrime uint64 = 0x9e3779b97f4a7c15

func makeTornCheckVal(key, seq uint64) tornCheckVal {
	base := (seq << 8) | (key & 0xff)
	var v tornCheckVal
	v[0] = base
	for i := 1; i < len(v); i++ {
		v[i] = base ^ (uint64(i) * tornMixPrime)
	}
	return v
}

func isValidTornCheckVal(v tornCheckVal) bool {
	base := v[0]
	for i := 1; i < len(v); i++ {
		if v[i] != base^(uint64(i)*tornMixPrime) {
			return false
		}
	}
	return true
}

func TestOLC_TornReadStress_ARM64(t *testing.T) {
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[tornCheckVal](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	const (
		numKeys    = 32
		numWriters = 4
		numReaders = 4
	)

	// Pre-populate 32 keys into a single borderNode (BorderCapacity == 64).
	initSess := tree.NewSession()
	for k := uint64(0); k < numKeys; k++ {
		initSess.ReplaceOrInsert(k, makeTornCheckVal(k, 1))
	}
	initSess.Close()

	iters := 40000
	if testing.Short() {
		iters = 5000
	}

	var (
		writersWG sync.WaitGroup
		readersWG sync.WaitGroup
		done      atomic.Bool
		errOnce   sync.Once
		firstErr  string
	)
	recordErr := func(msg string) {
		errOnce.Do(func() {
			firstErr = msg
			done.Store(true)
		})
	}

	writersWG.Add(numWriters)
	for w := 0; w < numWriters; w++ {
		writerID := uint64(w)
		go func() {
			defer writersWG.Done()
			s := tree.NewSession()
			defer s.Close()
			for i := 0; i < iters && !done.Load(); i++ {
				k := uint64((i + w*7) % numKeys)
				seq := (uint64(i+2) << 2) | writerID
				s.ReplaceOrInsert(k, makeTornCheckVal(k, seq))
			}
		}()
	}

	readersWG.Add(numReaders)
	for r := 0; r < numReaders; r++ {
		readerID := r
		go func() {
			defer readersWG.Done()
			s := tree.NewSession()
			defer s.Close()

			for iter := 0; !done.Load(); iter++ {
				k := uint64((iter + readerID*5) % numKeys)

				// 1. Unpinned Get
				val, ok := s.Get(k)
				if !ok || !isValidTornCheckVal(val) || (val[0]&0xff) != k {
					recordErr("torn or mismatched read in Get")
					return
				}

				// 2. Pinned GetPinned (exercises fast-path readCursor and getLeafPinned)
				s.Begin()
				for j := uint64(0); j < 4; j++ {
					pk := (k + j) % numKeys
					pval, pok := s.GetPinned(pk)
					if !pok || !isValidTornCheckVal(pval) || (pval[0]&0xff) != pk {
						s.End()
						recordErr("torn or mismatched read in GetPinned")
						return
					}
				}
				s.End()

				// 3. Range scan (exercises validateLeafRun)
				if iter&3 == 0 {
					s.Range(0, numKeys, func(vals []tornCheckVal) bool {
						for _, rv := range vals {
							if !isValidTornCheckVal(rv) {
								recordErr("torn read in Range")
								return false
							}
						}
						return true
					})
				}
			}
		}()
	}

	writersWG.Wait()
	done.Store(true)
	readersWG.Wait()

	if firstErr != "" {
		t.Fatal(firstErr)
	}
}
