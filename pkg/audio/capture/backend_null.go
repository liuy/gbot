package capture

import (
	"sync"
	"time"
)

// The null backend is a device-less stream driven by a timer (audiogo
// backend_null.go): it delivers OS-style silent 16 kHz mono s16 packets at
// real-time pace, so a machine with no audio hardware still exercises the
// whole pool and the shell's frame path.

type nullStream struct {
	sink   *sink
	frames uint32
	period time.Duration
	buf    []byte
	quit   chan struct{}
	wg     sync.WaitGroup
}

func openNull(c *Capture, s *sink) (stream, error) {
	frames := framesPerPeriod(outRate)
	return &nullStream{
		sink:   s,
		frames: frames,
		period: time.Duration(frames) * time.Second / time.Duration(outRate),
		buf:    make([]byte, int(frames)*SampleSizeInBytes(FormatS16)),
	}, nil
}

func (n *nullStream) start(uint64) error {
	n.quit = make(chan struct{})
	n.wg.Add(1)
	go n.run(n.quit)
	return nil
}

func (n *nullStream) run(quit chan struct{}) {
	defer n.wg.Done()
	ticker := time.NewTicker(n.period)
	defer ticker.Stop()
	for {
		select {
		case <-quit:
			return
		case <-ticker.C:
			clear(n.buf)
			n.sink.process(n.buf, outFrames(n.buf), true)
		}
	}
}

func (n *nullStream) stop() error {
	if n.quit != nil {
		close(n.quit)
		n.wg.Wait()
		n.quit = nil
	}
	return nil
}

func (n *nullStream) close() {}

func (n *nullStream) describe() (string, string) {
	return "null device", "16000Hz 1ch s16 -> passthrough"
}
