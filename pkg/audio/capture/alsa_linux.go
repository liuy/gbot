//go:build linux && (amd64 || arm64 || riscv64 || loong64 || 386 || arm)

package capture

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// The ALSA backend (audiogo backend_alsa_linux.go, capture half): the first
// capture-capable PCM under /dev/snd is opened, its native format, channel
// count and rate are negotiated, and the codec converts them to 16 kHz mono
// s16. Under audiogo this backend received the 16 kHz mono request and failed
// ErrFormatNotSupported on hardware that lacks it; with native negotiation
// it captures for real.

func init() {
	if _, err := os.Stat(alsaProcPCM); err == nil {
		backendOpen, backendName = openAlsa, "alsa"
	}
}

type alsaPCM struct {
	fd int
}

func alsaIoctl(fd int, req uintptr, arg unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

// openPCM opens a PCM without waiting for a busy device, then switches the
// descriptor to blocking transfers (applied by the next PREPARE).
func openPCM(card, dev int) (*alsaPCM, error) {
	// syscall.Open, not os.OpenFile: the PathError would repeat the path
	// the wrap below already names.
	fd, err := syscall.Open(alsaPath(card, dev), syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: alsa: open %s: %v", alsaError(err), alsaPath(card, dev), err)
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("%w: alsa: open %s: %v", alsaError(err), alsaPath(card, dev), err)
	}
	return &alsaPCM{fd: fd}, nil
}

func (p *alsaPCM) refine(hw *sndHwParams) error {
	hw.rmask = ^uint32(0)
	return alsaIoctl(p.fd, iocHwRefine, unsafe.Pointer(hw))
}

func (p *alsaPCM) close() { _ = syscall.Close(p.fd) }

// capabilities returns the open configuration space of the device.
func (p *alsaPCM) capabilities() (sndHwParams, error) {
	var hw sndHwParams
	hw.fillAny()
	hw.setMask(paramAccess, accessRWInterleaved)
	err := p.refine(&hw)
	return hw, err
}

// configure commits format, channels and rate exactly and a period geometry
// close to the request. It returns the period and buffer size in frames.
func (p *alsaPCM) configure(format FormatType, channels, rate, periodFrames, periods uint32) (period, buffer uint32, err error) {
	var hw sndHwParams
	hw.fillAny()
	hw.setMask(paramAccess, accessRWInterleaved)
	hw.setMask(paramFormat, alsaFormats[format])
	hw.setMask(paramSubformat, 0)
	hw.setRange(paramChannels, channels, channels)
	hw.setRange(paramRate, rate, rate)
	if err := p.refine(&hw); err != nil {
		return 0, 0, fmt.Errorf("%w: alsa: HW_REFINE: %v", ErrFormatNotSupported, err)
	}
	// HW_PARAMS picks the smallest remaining value, so asking for at least the
	// requested period size and count selects the nearest supported geometry
	// above it.
	geo := hw
	_, phi := geo.bounds(paramPeriodSize)
	geo.setRange(paramPeriodSize, min(periodFrames, phi), phi)
	_, nhi := geo.bounds(paramPeriods)
	geo.setRange(paramPeriods, min(periods, nhi), nhi)
	if p.refine(&geo) == nil {
		hw = geo
	}
	if err := alsaIoctl(p.fd, iocHwParams, unsafe.Pointer(&hw)); err != nil {
		return 0, 0, fmt.Errorf("%w: alsa: HW_PARAMS: %v", ErrFailedToOpenBackendDevice, err)
	}
	period, _ = hw.bounds(paramPeriodSize)
	buffer, _ = hw.bounds(paramBufferSize)

	sw := sndSwParams{
		availMin:      uint(period),
		stopThreshold: uint(buffer),
		boundary:      alsaBoundary(uint(buffer)),
		// Capture starts on an explicit START, never on a fill level.
		startThreshold: uint(buffer) + 1,
	}
	if err := alsaIoctl(p.fd, iocSwParams, unsafe.Pointer(&sw)); err != nil {
		return 0, 0, fmt.Errorf("%w: alsa: SW_PARAMS: %v", ErrFailedToOpenBackendDevice, err)
	}
	if err := alsaIoctl(p.fd, iocPrepare, nil); err != nil {
		return 0, 0, fmt.Errorf("%w: alsa: PREPARE: %v", ErrFailedToOpenBackendDevice, err)
	}
	return period, buffer, nil
}

// transfer reads all frames, continuing after partial transfers and
// interrupted calls and recovering from xruns and suspends. It returns early
// once stopping is set.
func (p *alsaPCM) transfer(req uintptr, buf []byte, frames uint32, frameBytes int, stopping *atomic.Bool) error {
	for done := uint32(0); done < frames; {
		if stopping.Load() {
			return nil
		}
		x := sndXferi{buf: unsafe.Pointer(&buf[int(done)*frameBytes]), frames: uint(frames - done)}
		err := alsaIoctl(p.fd, req, unsafe.Pointer(&x))
		runtime.KeepAlive(buf)
		switch {
		case err == nil:
			done += uint32(x.result)
		case errors.Is(err, syscall.EINTR), errors.Is(err, syscall.EAGAIN):
		case errors.Is(err, syscall.EPIPE), errors.Is(err, syscall.ESTRPIPE):
			if err := alsaIoctl(p.fd, iocPrepare, nil); err != nil {
				return err
			}
			if req == iocReadIFrames {
				if err := alsaIoctl(p.fd, iocStart, nil); err != nil {
					return err
				}
			}
		default:
			return err
		}
	}
	return nil
}

func openAlsa(c *Capture, s *sink) (stream, error) {
	card, dev, name, err := firstCapturePCM()
	if err != nil {
		return nil, err
	}
	pcm, err := openPCM(card, dev)
	if err != nil {
		return nil, err
	}
	caps, err := pcm.capabilities()
	if err != nil {
		pcm.close()
		return nil, fmt.Errorf("%w: alsa: HW_REFINE: %v", ErrFailedToOpenBackendDevice, err)
	}
	format, channels, rate, err := chooseFormat(&caps)
	if err != nil {
		pcm.close()
		return nil, err
	}
	codec, err := newCodec(format, channels, rate)
	if err != nil {
		pcm.close()
		return nil, err
	}
	period, _, err := pcm.configure(format, channels, rate, framesPerPeriod(rate), periods)
	if err != nil {
		pcm.close()
		return nil, err
	}
	frameBytes := SampleSizeInBytes(format) * int(channels)
	return &alsaStream{
		sink: s, pcm: pcm, name: name, codec: codec, frames: period, frameBytes: frameBytes,
		inBuf: make([]byte, int(period)*frameBytes),
	}, nil
}

type alsaStream struct {
	sink       *sink
	pcm        *alsaPCM
	name       string
	codec      *codec
	frames     uint32
	frameBytes int
	inBuf      []byte
	outBuf     []byte
	stopping   atomic.Bool
	wg         sync.WaitGroup
}

func (st *alsaStream) start(run uint64) error {
	st.stopping.Store(false)
	if err := alsaIoctl(st.pcm.fd, iocStart, nil); err != nil {
		return fmt.Errorf("%w: alsa: START: %v", ErrFailedToStartBackendDevice, err)
	}
	st.wg.Add(1)
	go st.run(run)
	return nil
}

// run moves one period per iteration; the blocking read paces it.
func (st *alsaStream) run(run uint64) {
	var failure error
	defer func() {
		if !st.stopping.Load() {
			if failure != nil {
				emit("capture: stream failed: %v", failure)
			}
			go st.sink.fail(run) // device error: report the stop
		}
	}()
	defer st.wg.Done()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for !st.stopping.Load() {
		if err := st.pcm.transfer(iocReadIFrames, st.inBuf, st.frames, st.frameBytes, &st.stopping); err != nil {
			failure = fmt.Errorf("%w: alsa: read: %v", ErrFailedToStartBackendDevice, err)
			break
		}
		out := st.codec.convert(st.outBuf[:0], st.inBuf)
		if st.stopping.Load() {
			break
		}
		st.outBuf = out
		st.sink.process(out, outFrames(out), false)
	}
}

func (st *alsaStream) stop() error {
	st.stopping.Store(true)
	// DROP wakes a transfer blocked in the kernel.
	_ = alsaIoctl(st.pcm.fd, iocDrop, nil) // wake-up only; the DROP below is checked
	st.wg.Wait()
	var err error
	if e := alsaIoctl(st.pcm.fd, iocDrop, nil); e != nil && !errors.Is(e, syscall.EBADFD) {
		err = fmt.Errorf("%w: alsa: DROP: %v", ErrFailedToStopBackendDevice, e)
	}
	if e := alsaIoctl(st.pcm.fd, iocPrepare, nil); e != nil {
		err = fmt.Errorf("%w: alsa: PREPARE: %v", ErrFailedToStopBackendDevice, e)
	}
	return err
}

func (st *alsaStream) close() {
	st.pcm.close()
}

func (st *alsaStream) describe() (string, string) {
	return st.name, st.codec.describe()
}
