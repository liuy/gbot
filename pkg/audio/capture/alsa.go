package capture

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// ALSA ABI (audiogo backend_alsa_linux.go): the kernel PCM devices under
// /dev/snd are driven with ioctls the way alsa-lib's hw plugin does, so no
// libasound is needed. Layouts follow include/uapi/sound/asound.h for
// little-endian targets with the generic ioctl encoding; C unsigned long is
// Go uint on all of them. Everything here is pure; the ioctl half is
// alsa_linux.go.

const alsaProcPCM = "/proc/asound/pcm"

type sndMask struct{ bits [8]uint32 }

type sndInterval struct{ min, max, flags uint32 }

const (
	intervalOpenMin = 1 << 0
	intervalOpenMax = 1 << 1
	intervalInteger = 1 << 2
	intervalEmpty   = 1 << 3
)

// sndHwParams mirrors struct snd_pcm_hw_params.
type sndHwParams struct {
	flags     uint32
	masks     [3]sndMask
	mres      [5]sndMask
	intervals [12]sndInterval
	ires      [9]sndInterval
	rmask     uint32
	cmask     uint32
	info      uint32
	msbits    uint32
	rateNum   uint32
	rateDen   uint32
	fifoSize  uint
	sync      [16]byte
	reserved  [48]byte
}

// sndSwParams mirrors struct snd_pcm_sw_params.
type sndSwParams struct {
	tstampMode       int32
	periodStep       uint32
	sleepMin         uint32
	availMin         uint
	xferAlign        uint
	startThreshold   uint
	stopThreshold    uint
	silenceThreshold uint
	silenceSize      uint
	boundary         uint
	proto            uint32
	tstampType       uint32
	reserved         [56]byte
}

// sndXferi mirrors struct snd_xferi.
type sndXferi struct {
	result int
	buf    unsafe.Pointer
	frames uint
}

const (
	paramAccess     = 0
	paramFormat     = 1
	paramSubformat  = 2
	paramChannels   = 10
	paramRate       = 11
	paramPeriodSize = 13
	paramPeriods    = 15
	paramBufferSize = 17

	accessRWInterleaved = 3
)

// alsaFormats maps the formats to SNDRV_PCM_FORMAT_* numbers.
var alsaFormats = map[FormatType]uint32{
	FormatU8:  1,  // U8
	FormatS16: 2,  // S16_LE
	FormatS32: 10, // S32_LE
	FormatF32: 14, // FLOAT_LE
	FormatS24: 32, // S24_3LE
}

// alsaFormatPreference is the order in which a native format is chosen.
var alsaFormatPreference = []FormatType{FormatS16, FormatS32, FormatF32, FormatS24, FormatU8}

func ioc(dir, nr, size uintptr) uintptr { return dir<<30 | size<<16 | 'A'<<8 | nr }

var (
	iocHwRefine    = ioc(3, 0x10, unsafe.Sizeof(sndHwParams{}))
	iocHwParams    = ioc(3, 0x11, unsafe.Sizeof(sndHwParams{}))
	iocSwParams    = ioc(3, 0x13, unsafe.Sizeof(sndSwParams{}))
	iocPrepare     = ioc(0, 0x40, 0)
	iocStart       = ioc(0, 0x42, 0)
	iocDrop        = ioc(0, 0x43, 0)
	iocReadIFrames = ioc(2, 0x51, unsafe.Sizeof(sndXferi{}))
)

func (p *sndHwParams) fillAny() {
	for i := range p.masks {
		for j := range p.masks[i].bits {
			p.masks[i].bits[j] = ^uint32(0)
		}
	}
	for i := range p.intervals {
		p.intervals[i] = sndInterval{max: ^uint32(0)}
	}
	p.rmask = ^uint32(0)
	p.info = ^uint32(0)
}

func (p *sndHwParams) setMask(param int, v uint32) {
	m := &p.masks[param]
	*m = sndMask{}
	m.bits[v>>5] = 1 << (v & 31)
}

func (p *sndHwParams) hasMask(param int, v uint32) bool {
	return p.masks[param].bits[v>>5]&(1<<(v&31)) != 0
}

func (p *sndHwParams) interval(param int) *sndInterval { return &p.intervals[param-8] }

// bounds returns the closed range of an interval parameter.
func (p *sndHwParams) bounds(param int) (lo, hi uint32) {
	iv := p.interval(param)
	lo, hi = iv.min, iv.max
	if iv.flags&intervalOpenMin != 0 {
		lo++
	}
	if iv.flags&intervalOpenMax != 0 && hi > 0 {
		hi--
	}
	return lo, hi
}

func (p *sndHwParams) setRange(param int, lo, hi uint32) {
	*p.interval(param) = sndInterval{min: lo, max: hi, flags: intervalInteger}
}

func alsaPath(card, dev int) string {
	return fmt.Sprintf("/dev/snd/pcmC%dD%dc", card, dev)
}

// alsaError maps an errno to the sentinel a capture open fails with. The
// callers wrap it with the path and the errno text.
func alsaError(err error) error {
	switch {
	case errors.Is(err, syscall.EBUSY):
		return ErrBusy
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENODEV), errors.Is(err, syscall.ENXIO):
		return ErrNoDevice
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return ErrAccessDenied
	default:
		return ErrFailedToOpenBackendDevice
	}
}

// chooseFormat picks the device's native geometry: the first format of the
// preference list the device has, two channels clamped into [clo, chi], and
// 48 kHz clamped into [rlo, rhi]. audiogo's request branches are gone: the
// request is always zero, so every value comes from the device, and the
// codec converts whatever that is.
func chooseFormat(caps *sndHwParams) (format FormatType, channels, rate uint32, err error) {
	for _, f := range alsaFormatPreference {
		if caps.hasMask(paramFormat, alsaFormats[f]) {
			format = f
			break
		}
	}
	code, ok := alsaFormats[format]
	if !ok || !caps.hasMask(paramFormat, code) {
		return 0, 0, 0, ErrFormatNotSupported
	}
	clo, chi := caps.bounds(paramChannels)
	channels = min(max(2, clo), chi)
	rlo, rhi := caps.bounds(paramRate)
	rate = min(max(48000, rlo), rhi)
	if channels < clo || channels > chi || rate < rlo || rate > rhi {
		return 0, 0, 0, ErrFormatNotSupported
	}
	return format, channels, rate, nil
}

// alsaBoundary returns the largest power-of-two multiple of the buffer size
// that stays below the kernel's pointer limit, as alsa-lib does.
func alsaBoundary(buffer uint) uint {
	if buffer == 0 {
		return 0
	}
	limit := uint(1) << (unsafe.Sizeof(uint(0))*8 - 4) // 1<<60 on 64-bit, 1<<28 on 32-bit
	b := buffer
	for b <= limit/2 {
		b *= 2
	}
	return b
}

// alsaDevice is one line of /proc/asound/pcm.
type alsaDevice struct {
	card, dev         int
	name              string
	playback, capture bool
}

// parseProcPCM parses lines like
// "00-00: ALC892 Analog : ALC892 Analog : playback 1 : capture 1".
func parseProcPCM(r io.Reader) []alsaDevice {
	var devs []alsaDevice
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), ":")
		if len(fields) < 3 {
			continue
		}
		var d alsaDevice
		if _, err := fmt.Sscanf(strings.TrimSpace(fields[0]), "%d-%d", &d.card, &d.dev); err != nil {
			continue
		}
		d.name = strings.TrimSpace(fields[1])
		for _, f := range fields[3:] {
			f = strings.TrimSpace(f)
			d.playback = d.playback || strings.HasPrefix(f, "playback")
			d.capture = d.capture || strings.HasPrefix(f, "capture")
		}
		devs = append(devs, d)
	}
	return devs
}

// parseHwID parses "hw:CARD,DEV".
func parseHwID(s string) (card, dev int, ok bool) {
	rest, found := strings.CutPrefix(s, "hw:")
	if !found {
		return 0, 0, false
	}
	c, d, found := strings.Cut(rest, ",")
	if !found {
		return 0, 0, false
	}
	card, err1 := strconv.Atoi(c)
	dev, err2 := strconv.Atoi(d)
	return card, dev, err1 == nil && err2 == nil
}

// firstCapturePCMIn reads a /proc/asound/pcm listing and returns the first
// capture-capable device: the card, the device and its name. An unreadable
// file or a listing without a capture line means there is no device.
func firstCapturePCMIn(path string) (card, dev int, name string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, "", ErrNoDevice
	}
	defer f.Close()
	for _, d := range parseProcPCM(f) {
		if d.capture {
			return d.card, d.dev, d.name, nil
		}
	}
	return 0, 0, "", ErrNoDevice
}

// firstCapturePCM returns the first capture device the kernel lists. The
// proc file is world-readable, so no microphone permission is needed to look.
func firstCapturePCM() (card, dev int, name string, err error) {
	return firstCapturePCMIn(alsaProcPCM)
}
