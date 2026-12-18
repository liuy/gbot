package capture

import (
	"fmt"
	"sync/atomic"
)

// EventSink receives the capture package's event lines (open cold/parked,
// per-hold stop summary, stream failures). The desktop shell wires it into
// its app-log ring; the package-level slog calls stay as they were.
type EventSink func(event string)

// eventSink is a pointer to the sink so emit can load it once and call
// through that copy: a SetEventSink racing an emit never splits a call, and
// a nil store disables. It is package-level because the Capture is
// process-level.
var eventSink atomic.Pointer[EventSink]

// SetEventSink routes every event line to fn; nil disables.
//
// The sink must not call back into Capture: emit runs under devMu on the
// open/stop paths (a OpenSession or Stop from inside would deadlock) and on
// the audio thread on the failure path (it must not block).
func SetEventSink(fn EventSink) {
	eventSink.Store(&fn)
}

func emit(format string, args ...any) {
	if fn := eventSink.Load(); fn != nil && *fn != nil {
		(*fn)(fmt.Sprintf(format, args...))
	}
}
