package tool

import (
	"context"
	"errors"
	"testing"
)

type sinkSpy struct{ images int }

func (s *sinkSpy) AddImage(string, string) { s.images++ }

// A sink put into the context comes back out of it — and only out of it:
// the ctx-less call paths (direct model calls, js hooks) see nil.
func TestImageSink_RoundTrip(t *testing.T) {
	t.Parallel()
	spy := &sinkSpy{}
	ctx := WithImageSink(context.Background(), spy)
	got := ImageSinkFrom(ctx)
	if got != spy {
		t.Fatalf("ImageSinkFrom = %v, want the sink that was put in", got)
	}
	got.AddImage("image/png", "")
	if spy.images != 1 {
		t.Fatalf("AddImage through the fetched sink reached the spy %d times, want 1", spy.images)
	}
	if got := ImageSinkFrom(context.Background()); got != nil {
		t.Fatalf("ImageSinkFrom(ctx without sink) = %v, want nil", got)
	}
	if got := ImageSinkFrom(context.WithValue(context.Background(), imageSinkKey{}, "not a sink")); got != nil {
		t.Fatalf("ImageSinkFrom(ctx with a non-sink value) = %v, want nil", got)
	}
}

// The wrapped context must stay attached to its parent: tools read
// cancellation and deadlines from the ctx the sink rode in on.
func TestImageSink_KeepsParentCancellation(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	wrapped := WithImageSink(parent, &sinkSpy{})
	if wrapped.Err() != nil {
		t.Fatalf("wrapped ctx already done before cancel: %v", wrapped.Err())
	}
	cancel()
	if !errors.Is(wrapped.Err(), context.Canceled) {
		t.Fatalf("wrapped ctx Err() after parent cancel = %v, want context.Canceled", wrapped.Err())
	}
}
