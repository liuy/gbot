package capture

import (
	"sync"
	"sync/atomic"
	"testing"
)

// TestEventSinkRoutesEmit: the installed sink receives the formatted line;
// a sink installed later replaces the first.
func TestEventSinkRoutesEmit(t *testing.T) {
	var first, second atomic.Int32
	SetEventSink(func(line string) {
		first.Add(1)
		if line != "capture: stop frames=1 silent=0 peak=0.500 dropped=0" {
			t.Errorf("first sink got %q", line)
		}
	})
	t.Cleanup(func() { SetEventSink(nil) })
	emit("capture: stop frames=%d silent=%d peak=%.3f dropped=%d", 1, 0, 0.5, 0)
	SetEventSink(func(line string) { second.Add(1) })
	emit("capture: stop frames=%d silent=%d peak=%.3f dropped=%d", 1, 0, 0.5, 0)
	if first.Load() != 1 || second.Load() != 1 {
		t.Fatalf("emits: first=%d second=%d, want 1 and 1", first.Load(), second.Load())
	}
}

// TestEmitConcurrentWithSetEventSink: eight goroutines emit while the main
// goroutine flips the sink on and off. The storm's count is nondeterministic
// by design (only an upper bound is asserted); what is deterministic is that
// the final store took effect and three further emits reach the counter. A
// plain package var instead of atomic.Pointer is a data race that -race
// reports.
func TestEmitConcurrentWithSetEventSink(t *testing.T) {
	t.Cleanup(func() { SetEventSink(nil) })
	var count atomic.Int32
	counting := EventSink(func(string) { count.Add(1) })
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 200 {
				emit("capture: stop frames=%d", i)
			}
		})
	}
	for range 50 {
		SetEventSink(counting)
		SetEventSink(nil)
	}
	wg.Wait()
	if got := count.Load(); got > 1600 {
		t.Fatalf("counter received %d emits, more than the 1600 sent", got)
	}
	SetEventSink(counting)
	before := count.Load()
	for i := range 3 {
		emit("capture: stop frames=%d", i)
	}
	if got := count.Load() - before; got != 3 {
		t.Fatalf("three emits after the storm raised the counter by %d, want 3", got)
	}
}

// TestEmitWithoutStoredSink covers the state no exported API reaches: the
// sink slot never stored at all. emit must neither call nor panic, which is
// what separates the two nil checks.
func TestEmitWithoutStoredSink(t *testing.T) {
	var n atomic.Int32
	SetEventSink(EventSink(func(string) { n.Add(1) }))
	t.Cleanup(func() { SetEventSink(nil) })
	eventSink.Store(nil)
	emit("capture: stop frames=%d", 1)
	if emits := n.Load(); emits != 0 {
		t.Fatalf("emit with a never-stored sink reached the previous sink %d times", emits)
	}
}
