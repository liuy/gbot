//go:build darwin

package capture

import (
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"
)

// The macOS backend: the device is found through the CoreAudio HAL and
// captured through an Audio Queue asked for the device's own stream format
// (float32, its channel count, its nominal rate). The codec does the 16 kHz
// mono s16 conversion, so the SILENT-analog diagnostics (frames/silent/peak)
// mean the same thing as on WASAPI and ALSA. audiogo asked the queue for the
// client format instead and let CoreAudio convert.

func init() {
	backendOpen, backendName = openCoreAudio, "coreaudio"
}

func getProperty(obj, sel, scope uint32, data unsafe.Pointer, size uint32) error {
	addr := propertyAddress{selector: sel, scope: scope}
	if st := audioObjectGetPropertyData(obj, &addr, 0, nil, &size, data); st != 0 {
		return fmt.Errorf("%w: coreaudio: get property %q: OSStatus %d", ErrFailedToOpenBackendDevice, binary.BigEndian.AppendUint32(nil, sel), st)
	}
	return nil
}

// getPropertyBytes reads a variable sized property.
func getPropertyBytes(obj, sel, scope uint32) ([]byte, error) {
	addr := propertyAddress{selector: sel, scope: scope}
	var size uint32
	if st := audioObjectGetPropertyDataSize(obj, &addr, &size); st != 0 {
		return nil, fmt.Errorf("%w: coreaudio: property size %q: OSStatus %d", ErrFailedToOpenBackendDevice, binary.BigEndian.AppendUint32(nil, sel), st)
	}
	if size == 0 {
		return nil, nil
	}
	buf := make([]uint64, (size+7)/8) // 8-byte aligned
	b := unsafe.Slice((*byte)(unsafe.Pointer(&buf[0])), size)
	if st := audioObjectGetPropertyData(obj, &addr, 0, nil, &size, unsafe.Pointer(&buf[0])); st != 0 {
		return nil, fmt.Errorf("%w: coreaudio: property %q: OSStatus %d", ErrFailedToOpenBackendDevice, binary.BigEndian.AppendUint32(nil, sel), st)
	}
	return b[:size], nil
}

func stringProperty(obj, sel uint32) (string, error) {
	var ref uintptr
	if err := getProperty(obj, sel, scopeGlobal, unsafe.Pointer(&ref), uint32(unsafe.Sizeof(ref))); err != nil {
		return "", err
	}
	defer cfRelease(ref)
	return goStringFromCF(ref), nil
}

// defaultInputDevice returns the default capture device; 0 means none.
func defaultInputDevice() (uint32, error) {
	var dev uint32
	if err := getProperty(systemObject, selDefaultInput, scopeGlobal, unsafe.Pointer(&dev), 4); err != nil {
		return 0, err
	}
	if dev == 0 {
		return 0, ErrNoDevice
	}
	return dev, nil
}

// channelCount sums the channels of the device's input streams; 0 when the
// property cannot be read.
func channelCount(dev uint32) uint32 {
	b, err := getPropertyBytes(dev, selStreamConfig, scopeInput)
	if err != nil {
		return 0
	}
	return parseBufferListChannels(b)
}

// nominalRate is the device's nominal sample rate; 0 when it cannot be read.
func nominalRate(dev uint32) uint32 {
	var rate float64
	if getProperty(dev, selNominalRate, scopeGlobal, unsafe.Pointer(&rate), 8) != nil {
		return 0
	}
	return uint32(rate)
}

// audioQueue is one Audio Queue with its buffers.
type audioQueue struct {
	aq         uintptr
	ring       *queueRing
	buffers    []uintptr
	tail       uint32
	frames     uint32
	frameBytes int
}

// ready calls fn for every buffer the queue handed back since the last call.
// It stops at the first failing fn.
func (q *audioQueue) ready(fn func(buf uintptr) error) error {
	for head := atomic.LoadUint32(&q.ring.head); q.tail != head; q.tail++ {
		if err := fn(q.ring.bufs[q.tail%queueRingSize]); err != nil {
			return err
		}
	}
	return nil
}

func (q *audioQueue) dispose() {
	if q != nil && q.aq != 0 {
		audioQueueDispose(q.aq)
		q.aq = 0
	}
}

func bufferOf(buf uintptr) *audioQueueBuffer { return (*audioQueueBuffer)(cptr(buf)) }

type caStream struct {
	sink       *sink
	sem        uintptr
	in         *audioQueue
	name       string
	codec      *codec
	frameBytes int
	outBuf     []byte
	stopping   atomic.Bool
	wg         sync.WaitGroup
}

// newQueue creates the input queue in the device's native format and
// allocates its buffers, so configuration errors surface at open time.
func (st *caStream) newQueue(format FormatType, channels, rate uint32) (*audioQueue, error) {
	desc, err := streamFormat(format, channels, rate)
	if err != nil {
		return nil, err
	}
	q := &audioQueue{ring: &queueRing{sem: st.sem}, frameBytes: SampleSizeInBytes(format) * int(channels), frames: framesPerPeriod(rate)}
	if status := audioQueueNewInput(&desc, q.ring, &q.aq); status != 0 {
		if status == errUnsupportedFmt {
			return nil, fmt.Errorf("%w: coreaudio: AudioQueueNewInput OSStatus %d", ErrFormatNotSupported, status)
		}
		return nil, fmt.Errorf("%w: coreaudio: AudioQueueNewInput OSStatus %d", ErrFailedToOpenBackendDevice, status)
	}
	for range min(max(periods, 2), maxQueueBuffers) {
		var buf uintptr
		if status := audioQueueAllocateBuffer(q.aq, q.frames*uint32(q.frameBytes), &buf); status != 0 {
			q.dispose()
			return nil, fmt.Errorf("%w: coreaudio: AudioQueueAllocateBuffer OSStatus %d", ErrFailedToOpenBackendDevice, status)
		}
		q.buffers = append(q.buffers, buf)
	}
	return q, nil
}

func (st *caStream) build() error {
	q, err := st.newQueue(coreAudioFormat, st.codec.channels, st.codec.rate)
	if err != nil {
		return err
	}
	st.in = q
	return nil
}

func (st *caStream) start(run uint64) error {
	st.stopping.Store(false)
	for _, buf := range st.in.buffers {
		if status := audioQueueEnqueueBuffer(st.in.aq, buf); status != 0 {
			return st.failStart("enqueue capture buffer", status)
		}
	}
	if status := audioQueueStart(st.in.aq); status != 0 {
		return st.failStart("AudioQueueStart", status)
	}
	st.wg.Add(1)
	go st.run(run)
	return nil
}

func (st *caStream) failStart(what string, status int32) error {
	st.teardown()
	return fmt.Errorf("%w: coreaudio: %s failed: OSStatus %d", ErrFailedToStartBackendDevice, what, status)
}

// run handles buffers returned by the queue until stop or a queue error.
func (st *caStream) run(run uint64) {
	var failure error
	defer func() {
		if !st.stopping.Load() {
			if failure != nil {
				emit("capture: stream failed: %v", failure)
			}
			go st.sink.fail(run) // queue error: report the stop
		}
	}()
	defer st.wg.Done()
	for {
		dispatchSemaphoreWait(st.sem)
		if st.stopping.Load() {
			return
		}
		if failure = st.in.ready(st.handleCapture); failure != nil {
			return
		}
	}
}

// enqueue hands buf back to the queue.
func (st *caStream) enqueue(buf uintptr) error {
	if status := audioQueueEnqueueBuffer(st.in.aq, buf); status != 0 {
		return fmt.Errorf("%w: coreaudio: AudioQueueEnqueueBuffer failed: OSStatus %d", ErrFailedToStartBackendDevice, status)
	}
	return nil
}

func (st *caStream) handleCapture(buf uintptr) error {
	b := bufferOf(buf)
	data := unsafe.Slice((*byte)(b.data), b.size)
	st.outBuf = st.codec.convert(st.outBuf[:0], data)
	st.sink.process(st.outBuf, outFrames(st.outBuf), false)
	return st.enqueue(buf)
}

func (st *caStream) stop() error {
	if st.in == nil {
		return nil
	}
	st.stopping.Store(true)
	dispatchSemaphoreSignal(st.sem)
	st.wg.Wait()
	var err error
	if status := audioQueueStop(st.in.aq); status != 0 {
		err = fmt.Errorf("%w: coreaudio: AudioQueueStop OSStatus %d", ErrFailedToStopBackendDevice, status)
	}
	st.teardown()
	return err
}

// teardown disposes the queue; start builds a new one.
func (st *caStream) teardown() {
	st.in.dispose()
	st.in = nil
}

func (st *caStream) close() {
	st.teardown()
	if st.sem != 0 {
		dispatchRelease(st.sem)
		st.sem = 0
	}
}

func (st *caStream) describe() (string, string) {
	return st.name, st.codec.describe()
}

// openCoreAudio builds the input queue on the default capture device in the
// device's own stream format.
func openCoreAudio(c *Capture, s *sink) (stream, error) {
	dev, err := defaultInputDevice()
	if err != nil {
		return nil, err
	}
	channels := channelCount(dev)
	if channels == 0 {
		// audiogo's enumeration treated a device without channels in the
		// direction as absent; the same reading applies to the default one.
		return nil, ErrNoDevice
	}
	rate := nominalRate(dev)
	if rate == 0 {
		rate = 48000 // the queue converts from whatever the device runs
	}
	name, _ := stringProperty(dev, selName)
	codec, err := newCodec(coreAudioFormat, channels, rate)
	if err != nil {
		return nil, err
	}
	st := &caStream{sink: s, name: name, codec: codec, frameBytes: SampleSizeInBytes(coreAudioFormat) * int(channels)}
	st.sem = dispatchSemaphoreCreate()
	if st.sem == 0 {
		return nil, fmt.Errorf("%w: coreaudio: dispatch_semaphore_create failed", ErrFailedToOpenBackendDevice)
	}
	// Create the queue now so that configuration errors surface at open.
	if err := st.build(); err != nil {
		st.close()
		return nil, err
	}
	return st, nil
}
