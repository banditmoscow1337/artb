package artb

import (
	"runtime"
	"time"
)

// backoff implements a lightweight three-stage spin-yield-sleep backoff used
// by optimistic lock retries.
type backoff struct {
	attempt uint
}

// spin pauses the calling goroutine using CPU pause hints for the first 10
// attempts, runtime.Gosched for attempts 11–20, and a 1µs sleep thereafter.
func (b *backoff) spin() {
	b.attempt++

	if b.attempt <= 10 {
		cpuPause(30)
		return
	}

	if b.attempt <= 20 {
		runtime.Gosched()
		return
	}

	time.Sleep(time.Microsecond)
}

// reset clears the attempt counter so the next spin starts from the shortest
// pause stage.
func (b *backoff) reset() {
	b.attempt = 0
}
