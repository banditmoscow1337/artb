package artb

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/banditmoscow1337/arena"
)

func TestHEBR_StallDetection(t *testing.T) {
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatalf("arena.New failed: %v", err)
	}
	defer a.Close()

	tree, err := New[uint64](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	reader := tree.NewSession()
	defer reader.Close()
	writer := tree.NewSession()
	defer writer.Close()

	const threshold = 10 * time.Millisecond
	tree.SetStallThreshold(threshold)

	var (
		cbCalls atomic.Int64
		cbEpoch atomic.Uint64
		cbDur   atomic.Int64
	)
	tree.SetStallCallback(func(epoch uint64, dur time.Duration) {
		cbCalls.Add(1)
		cbEpoch.Store(epoch)
		cbDur.Store(int64(dur))
		// Verify callback runs without holding reclaimMu.
		_ = tree.StallCount()
	})

	e := &tree.hebr
	pinnedEpoch := e.pin(reader.handle)

	var offsets []uint64
	for i := 0; i < 256; i++ {
		off := writer.allocNode4()
		n := (*node4)(tree.arena.GetPtr(off))
		n.children[0] = 0xdeadbeef
		offsets = append(offsets, off)
	}
	e.retireNodeBatch(type4, offsets)

	// 1. Advance globalEpoch 0 -> 1 while reader remains pinned at epoch 0.
	e.tryReclaim(tree)
	if tree.StallCount() != 0 || cbCalls.Load() != 0 {
		t.Fatalf("unexpected stall on initial epoch advance: count=%d calls=%d", tree.StallCount(), cbCalls.Load())
	}

	// 2. First blocked reclaim records stallEpoch & stallSince without firing yet.
	e.tryReclaim(tree)
	if reader.handle.stallEpoch.Load() != int64(pinnedEpoch) {
		t.Fatalf("expected stallEpoch=%d, got %d", pinnedEpoch, reader.handle.stallEpoch.Load())
	}
	if tree.StallCount() != 0 || cbCalls.Load() != 0 {
		t.Fatalf("stall fired before threshold elapsed: count=%d calls=%d", tree.StallCount(), cbCalls.Load())
	}

	// 3. Wait past threshold and trigger reclaim again: stall detection must fire.
	time.Sleep(threshold + 5*time.Millisecond)
	e.tryReclaim(tree)

	if tree.StallCount() != 1 {
		t.Fatalf("expected StallCount() == 1, got %d", tree.StallCount())
	}
	if cbCalls.Load() != 1 {
		t.Fatalf("expected 1 stall callback invocation, got %d", cbCalls.Load())
	}
	if cbEpoch.Load() != pinnedEpoch {
		t.Fatalf("callback epoch = %d, want %d", cbEpoch.Load(), pinnedEpoch)
	}
	if time.Duration(cbDur.Load()) <= threshold {
		t.Fatalf("callback duration = %v, want > %v", time.Duration(cbDur.Load()), threshold)
	}

	// Pinned memory must still be protected even after stall detection fires.
	if got := (*node4)(tree.arena.GetPtr(offsets[0])).children[0]; got != 0xdeadbeef {
		t.Fatalf("pinned node was reclaimed despite active reader: got %#x", got)
	}

	// 4. Unpin reader and verify stallEpoch clears and reclamation resumes cleanly.
	e.unpin(reader.handle)
	e.tryReclaim(tree)
	if reader.handle.stallEpoch.Load() != handleUnpinned {
		t.Fatalf("expected stallEpoch to reset to handleUnpinned, got %d", reader.handle.stallEpoch.Load())
	}
	if tree.StallCount() != 1 || cbCalls.Load() != 1 {
		t.Fatalf("unexpected extra stall after unpin: count=%d calls=%d", tree.StallCount(), cbCalls.Load())
	}
}

// TestHEBR_ConcurrentReadWriteSafety ensures readers pinned via s.Begin()
// can safely read nodes while a writer deletes them and passes them to HEBR.
func TestHEBR_ConcurrentReadWriteSafety(t *testing.T) {
	a, err := arena.New(testArenaSize)
	if err != nil {
		t.Fatalf("failed to init arena: %v", err)
	}
	defer a.Close()

	tree, err := New[int](a)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	writerSession := tree.NewSession()
	defer writerSession.Close()

	// Insert initial data
	for i := 0; i < 1000; i++ {
		writerSession.ReplaceOrInsert(uint64(i), i)
	}

	readerSession := tree.NewSession()
	defer readerSession.Close()

	// Reader pins epoch
	readerSession.tree.hebr.pin(readerSession.handle)

	// Writer deletes all keys
	for i := 0; i < 1000; i++ {
		writerSession.Delete(uint64(i))
	}

	// Force HEBR garbage accumulation counter
	tree.hebr.garbageCount.Store(300)
	tree.hebr.tryReclaim(tree)

	// Reader should safely perform lookups without crashing or reading corrupted memory
	for i := 0; i < 1000; i++ {
		_, _ = readerSession.getPinned(uint64(i))
	}

	readerSession.tree.hebr.unpin(readerSession.handle)
}

func TestReclaimDoesNotFreePinnedNode(t *testing.T) {
	tree, s := reviewTree[uint64](t)
	e := &tree.hebr
	e.pin(s.handle)
	defer e.unpin(s.handle)
	var offsets []uint64
	for i := 0; i < 256; i++ {
		off := s.allocNode4()
		n := (*node4)(tree.arena.GetPtr(off))
		n.children[0] = 123456
		offsets = append(offsets, off)
	}
	e.retireNodeBatch(type4, offsets)
	e.tryReclaim(tree) // epoch 0 -> 1; reader remains pinned in 0.
	// Simulate elapsed wall time, without sleeping or changing production code.
	s.handle.stallEpoch.Store(0)
	s.handle.stallSince = time.Now().Add(-e.stallThreshold - time.Second).UnixNano()
	e.tryReclaim(tree)
	n := (*node4)(tree.arena.GetPtr(offsets[0]))
	if n.children[0] != 123456 {
		t.Fatalf("pinned node reclaimed: child=%d, activeEpoch=%d", n.children[0], s.handle.activeEpoch.Load())
	}
}

func TestOverlappingReclaimersPreserveNewEpoch(t *testing.T) {
	tree, s := reviewTree[uint64](t)
	e := &tree.hebr
	var old []uint64
	for i := 0; i < 256; i++ {
		old = append(old, s.allocNode4())
	}
	e.retireNodeBatch(type4, old)
	var target uint64
	for {
		target = s.allocNode4()
		if getShardIdx(uint64(target)) != 0 {
			break
		}
	}
	n := (*node4)(tree.arena.GetPtr(target))
	n.children[0] = 123456
	// Block only bucket extraction. Production tryReclaim releases reclaimMu
	// before attempting this shard lock, so a second reclaimer can advance.
	e.shards[0].mu.Lock()
	locked := true
	defer func() {
		if locked {
			e.shards[0].mu.Unlock()
		}
	}()
	done := make(chan struct{}, 2)
	run := func() { e.tryReclaim(tree); done <- struct{}{} }
	waitEpoch := func(want uint64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for e.globalEpoch.Load() != want {
			if time.Now().After(deadline) {
				t.Fatalf("epoch did not reach %d", want)
			}
			runtime.Gosched()
		}
	}
	go run()
	waitEpoch(1)
	go run()
	deadline := time.Now().Add(2 * time.Second)
	for e.globalEpoch.Load() != 2 {
		select {
		case <-done:
			// A fix that retains reclaimMu through extraction makes the
			// second TryLock fail. No new generation can be reclaimed early.
			e.shards[0].mu.Unlock()
			locked = false
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("first reclaimer did not finish")
			}
			return
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("second reclaimer neither advanced nor declined")
		}
		runtime.Gosched()
	}
	e.pin(s.handle)
	defer e.unpin(s.handle)
	e.retireNodeBatch(type4, []uint64{target})
	e.shards[0].mu.Unlock()
	locked = false
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("reclaimer did not finish")
		}
	}
	if n.children[0] != 123456 {
		t.Fatalf("new epoch-2 node reclaimed while reader pinned in %d: child=%d", s.handle.activeEpoch.Load(), n.children[0])
	}
}

func TestHEBR_HandleReuseAcrossGC(t *testing.T) {
	tree, s := reviewTree[uint64](t)
	s.Close() // Release initial session handle

	for cycle := 0; cycle < 10; cycle++ {
		for i := 0; i < 32; i++ {
			sess := tree.NewSession()
			sess.ReplaceOrInsert(uint64(i), uint64(i))
			sess.Close()
		}
		runtime.GC()
	}

	count := 0
	for h := tree.hebr.headHandle.Load(); h != nil; h = h.next {
		count++
	}
	if count != 1 {
		t.Fatalf("expected 1 allocated hebrHandle after sequential reuse across GCs, got %d", count)
	}
}
