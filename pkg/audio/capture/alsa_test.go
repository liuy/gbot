package capture

// ALSA pure-code tests (audiogo's backend_alsa_linux_test.go, the assertions
// that survive the capture-only port): ABI sizes and ioctl numbers from
// include/uapi/sound/asound.h, the /proc/asound/pcm parser, the hw-params
// helpers, the native geometry chooser, the boundary, the error map and the
// capture-device lookup. Runs on every OS: the ioctl half is alsa_linux.go.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func TestALSALayout(t *testing.T) {
	type want struct {
		hw, sw, xferi      uintptr
		refine, swp, readi uintptr
	}
	w := want{hw: 608, sw: 136, xferi: 24, refine: 0xc2604110, swp: 0xc0884113, readi: 0x80184151}
	if unsafe.Sizeof(uint(0)) == 4 {
		w = want{hw: 604, sw: 104, xferi: 12, refine: 0xc25c4110, swp: 0xc0684113, readi: 0x800c4151}
	}
	got := want{
		hw: unsafe.Sizeof(sndHwParams{}), sw: unsafe.Sizeof(sndSwParams{}), xferi: unsafe.Sizeof(sndXferi{}),
		refine: iocHwRefine, swp: iocSwParams, readi: iocReadIFrames,
	}
	if got != w {
		t.Fatalf("ALSA ABI mismatch:\n got %#v\nwant %#v", got, w)
	}
	if iocPrepare != 0x4140 || iocStart != 0x4142 || iocDrop != 0x4143 || iocHwParams != iocHwRefine+1 {
		t.Fatalf("control ioctl numbers: prepare=%#x start=%#x drop=%#x hwparams=%#x", iocPrepare, iocStart, iocDrop, iocHwParams)
	}
	if alsaFormats[FormatU8] != 1 || alsaFormats[FormatS16] != 2 || alsaFormats[FormatS32] != 10 || alsaFormats[FormatF32] != 14 || alsaFormats[FormatS24] != 32 {
		t.Fatalf("format numbers = %v", alsaFormats)
	}
	if strings.Join([]string{formatName(alsaFormatPreference[0]), formatName(alsaFormatPreference[1]), formatName(alsaFormatPreference[2]), formatName(alsaFormatPreference[3]), formatName(alsaFormatPreference[4])}, ",") != "s16,s32,f32,s24,u8" {
		t.Fatalf("format preference = %v", alsaFormatPreference)
	}
}

const procPCMSample = `00-00: ALC892 Analog : ALC892 Analog : playback 1 : capture 1
00-03: HDMI 0 : HDMI 0 : playback 1
01-00: USB Audio : USB Audio : capture 1
garbage line
`

func TestParseProcPCM(t *testing.T) {
	devs := parseProcPCM(strings.NewReader(procPCMSample))
	if len(devs) != 3 {
		t.Fatalf("devices = %+v", devs)
	}
	if d := devs[0]; d.card != 0 || d.dev != 0 || d.name != "ALC892 Analog" || !d.playback || !d.capture {
		t.Errorf("first = %+v", d)
	}
	if d := devs[1]; d.dev != 3 || !d.playback || d.capture {
		t.Errorf("hdmi = %+v", d)
	}
	if d := devs[2]; d.card != 1 || d.dev != 0 || d.name != "USB Audio" || d.playback || !d.capture {
		t.Errorf("usb = %+v", d)
	}
	// A card-device prefix that is not "N-M" is skipped like the garbage line.
	devs = parseProcPCM(strings.NewReader("xx-yy: Bad : Bad : capture 1\n01-02: Good : Good : capture 1\n"))
	if len(devs) != 1 || devs[0].card != 1 || devs[0].dev != 2 || devs[0].name != "Good" {
		t.Fatalf("devices = %+v, want only the Good line", devs)
	}
	if parseProcPCM(strings.NewReader("")) != nil {
		t.Fatal("an empty listing produced devices")
	}
}

func TestParseHwID(t *testing.T) {
	if c, d, ok := parseHwID("hw:2,1"); !ok || c != 2 || d != 1 {
		t.Fatalf("hw:2,1 -> %d %d %v", c, d, ok)
	}
	for _, s := range []string{"", "hw:", "hw:1", "plughw:1,0", "hw:a,0"} {
		if _, _, ok := parseHwID(s); ok {
			t.Errorf("%q must not parse", s)
		}
	}
}

func TestHwParamsHelpers(t *testing.T) {
	var hw sndHwParams
	hw.fillAny()
	if !hw.hasMask(paramFormat, 14) {
		t.Fatal("fillAny must allow every format")
	}
	hw.setMask(paramFormat, 2)
	if !hw.hasMask(paramFormat, 2) || hw.hasMask(paramFormat, 14) {
		t.Fatal("setMask")
	}
	if hw.rmask != ^uint32(0) || hw.info != ^uint32(0) {
		t.Fatal("fillAny must mark every refinement and info bit")
	}
	*hw.interval(paramRate) = sndInterval{min: 44099, max: 48001, flags: intervalOpenMin | intervalOpenMax}
	if lo, hi := hw.bounds(paramRate); lo != 44100 || hi != 48000 {
		t.Fatalf("open bounds = %d..%d", lo, hi)
	}
	*hw.interval(paramChannels) = sndInterval{min: 4, max: 2}
	if lo, hi := hw.bounds(paramChannels); lo != 4 || hi != 2 {
		t.Fatalf("inverted bounds = %d..%d, want 4..2", lo, hi)
	}
	hw.setRange(paramPeriodSize, 480, 480)
	if iv := hw.interval(paramPeriodSize); iv.min != 480 || iv.max != 480 || iv.flags != intervalInteger {
		t.Fatalf("setRange = %+v", iv)
	}
}

func TestChooseFormat(t *testing.T) {
	var caps sndHwParams
	caps.fillAny()
	caps.masks[paramFormat] = sndMask{}
	caps.masks[paramFormat].bits[0] = 1<<10 | 1<<14 // S32_LE, FLOAT_LE
	caps.setRange(paramChannels, 1, 8)
	caps.setRange(paramRate, 8000, 96000)

	if f, ch, r, err := chooseFormat(&caps); err != nil || f != FormatS32 || ch != 2 || r != 48000 {
		t.Fatalf("native: format=%d channels=%d rate=%d err=%v", f, ch, r, err)
	}

	every := sndHwParams{}
	every.fillAny()
	if f, ch, r, err := chooseFormat(&every); err != nil || f != FormatS16 || ch != 2 || r != 48000 {
		t.Fatalf("every format: format=%d channels=%d rate=%d err=%v", f, ch, r, err)
	}

	one := every
	one.setRange(paramChannels, 1, 1)
	if _, ch, _, err := chooseFormat(&one); err != nil || ch != 1 {
		t.Fatalf("one channel: channels=%d err=%v", ch, err)
	}

	slow := every
	slow.setRange(paramRate, 8000, 16000)
	if _, _, r, err := chooseFormat(&slow); err != nil || r != 16000 {
		t.Fatalf("rate 8000..16000: rate=%d err=%v", r, err)
	}

	fast := every
	fast.setRange(paramRate, 96000, 192000)
	if _, _, r, err := chooseFormat(&fast); err != nil || r != 96000 {
		t.Fatalf("rate 96000..192000: rate=%d err=%v", r, err)
	}

	none := every
	none.masks[paramFormat] = sndMask{}
	if _, _, _, err := chooseFormat(&none); !errors.Is(err, ErrFormatNotSupported) {
		t.Fatalf("no format must be rejected: %v", err)
	}

	inverted := every
	inverted.setRange(paramChannels, 4, 2)
	if _, _, _, err := chooseFormat(&inverted); !errors.Is(err, ErrFormatNotSupported) {
		t.Fatalf("inverted channels interval must be rejected: %v", err)
	}
}

func TestALSABoundary(t *testing.T) {
	b := alsaBoundary(1920)
	limit := uint(1) << (unsafe.Sizeof(uint(0))*8 - 4)
	// The largest power-of-two multiple of the buffer that stays below the
	// limit: one more doubling would leave it.
	if b%1920 != 0 || b < 1<<27 || alsaBoundary(0) != 0 || alsaBoundary(1) != limit || b > limit || b*2 <= limit {
		t.Fatalf("boundary = %d (limit %d)", b, limit)
	}
}

func TestAlsaPath(t *testing.T) {
	if alsaPath(0, 0) != "/dev/snd/pcmC0D0c" || alsaPath(3, 12) != "/dev/snd/pcmC3D12c" {
		t.Fatalf("alsaPath = %q %q", alsaPath(0, 0), alsaPath(3, 12))
	}
}

func TestAlsaError(t *testing.T) {
	cases := []struct {
		err  error
		want error
	}{
		{syscall.EBUSY, ErrBusy},
		{syscall.ENOENT, ErrNoDevice},
		{syscall.ENODEV, ErrNoDevice},
		{syscall.ENXIO, ErrNoDevice},
		{syscall.EACCES, ErrAccessDenied},
		{syscall.EPERM, ErrAccessDenied},
		{syscall.EINVAL, ErrFailedToOpenBackendDevice},
		{errors.New("not an errno"), ErrFailedToOpenBackendDevice},
	}
	for _, c := range cases {
		if got := alsaError(c.err); got != c.want {
			t.Errorf("alsaError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestFirstCapturePCMIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pcm")
	if err := os.WriteFile(path, []byte(procPCMSample), 0o644); err != nil {
		t.Fatal(err)
	}
	card, dev, name, err := firstCapturePCMIn(path)
	if err != nil || card != 0 || dev != 0 || name != "ALC892 Analog" {
		t.Fatalf("firstCapturePCMIn = (%d, %d, %q, %v), want (0, 0, \"ALC892 Analog\", nil)", card, dev, name, err)
	}

	playbackOnly := filepath.Join(t.TempDir(), "pcm")
	if err := os.WriteFile(playbackOnly, []byte("00-03: HDMI 0 : HDMI 0 : playback 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := firstCapturePCMIn(playbackOnly); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("playback-only listing error = %v, want ErrNoDevice", err)
	}

	if _, _, _, err := firstCapturePCMIn(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("missing listing error = %v, want ErrNoDevice", err)
	}
}

func TestALSAConstLiterals(t *testing.T) {
	if intervalOpenMin != 1 || intervalOpenMax != 2 || intervalInteger != 4 || intervalEmpty != 8 {
		t.Fatalf("interval flags: openMin=%d openMax=%d integer=%d empty=%d", intervalOpenMin, intervalOpenMax, intervalInteger, intervalEmpty)
	}
	if paramAccess != 0 || paramFormat != 1 || paramSubformat != 2 || paramChannels != 10 || paramRate != 11 || paramPeriodSize != 13 || paramPeriods != 15 || paramBufferSize != 17 || accessRWInterleaved != 3 {
		t.Fatalf("param indexes: %d %d %d %d %d %d %d %d access=%d",
			paramAccess, paramFormat, paramSubformat, paramChannels, paramRate, paramPeriodSize, paramPeriods, paramBufferSize, accessRWInterleaved)
	}
}

func TestFillAnySetsEveryBit(t *testing.T) {
	var hw sndHwParams
	hw.fillAny()
	full := sndMask{bits: [8]uint32{^uint32(0), ^uint32(0), ^uint32(0), ^uint32(0), ^uint32(0), ^uint32(0), ^uint32(0), ^uint32(0)}}
	for i := range hw.masks {
		if hw.masks[i] != full {
			t.Fatalf("fillAny mask %d = %+v, want all bits set", i, hw.masks[i])
		}
	}
	for i := range hw.intervals {
		if hw.intervals[i] != (sndInterval{max: ^uint32(0)}) {
			t.Fatalf("fillAny interval %d = %+v, want min 0 max ^0", i, hw.intervals[i])
		}
	}
	if hw.rmask != ^uint32(0) || hw.info != ^uint32(0) {
		t.Fatalf("fillAny rmask=%#x info=%#x, want all bits set", hw.rmask, hw.info)
	}
}

func TestSetMaskExactWords(t *testing.T) {
	var hw sndHwParams
	hw.setMask(paramFormat, 2)
	if hw.masks[paramFormat] != (sndMask{bits: [8]uint32{1 << 2, 0, 0, 0, 0, 0, 0, 0}}) {
		t.Fatalf("setMask(2) = %+v, want bit 2 of word 0 only", hw.masks[paramFormat])
	}
	hw.setMask(paramFormat, 31)
	if hw.masks[paramFormat].bits[0] != 1<<31 {
		t.Fatalf("setMask(31) word 0 = %#x, want the top bit", hw.masks[paramFormat].bits[0])
	}
	hw.setMask(paramFormat, 45)
	if hw.masks[paramFormat] != (sndMask{bits: [8]uint32{0, 1 << 13, 0, 0, 0, 0, 0, 0}}) {
		t.Fatalf("setMask(45) = %+v, want bit 13 of word 1 only", hw.masks[paramFormat])
	}
	if !hw.hasMask(paramFormat, 45) || hw.hasMask(paramFormat, 13) || hw.hasMask(paramFormat, 77) || hw.hasMask(paramFormat, 44) {
		t.Fatal("hasMask reads the wrong word or bit")
	}
}

func TestIntervalSlotMapping(t *testing.T) {
	var hw sndHwParams
	if hw.interval(paramRate) != &hw.intervals[paramRate-8] {
		t.Fatal("interval(paramRate) does not address the rate slot")
	}
	hw.interval(paramPeriodSize).max = 7
	if hw.intervals[5].max != 7 {
		t.Fatalf("interval(paramPeriodSize) wrote slot with max %d, want it in intervals[5]", hw.intervals[5].max)
	}
}

func TestBoundsFlagEdges(t *testing.T) {
	var hw sndHwParams
	*hw.interval(paramChannels) = sndInterval{min: 2, max: 3, flags: intervalOpenMin}
	if lo, hi := hw.bounds(paramChannels); lo != 3 || hi != 3 {
		t.Fatalf("openMin-only bounds = %d..%d, want 3..3", lo, hi)
	}
	*hw.interval(paramChannels) = sndInterval{min: 0, max: 0, flags: intervalOpenMax}
	if lo, hi := hw.bounds(paramChannels); lo != 0 || hi != 0 {
		t.Fatalf("empty openMax bounds = %d..%d, want 0..0", lo, hi)
	}
	*hw.interval(paramChannels) = sndInterval{min: 2, max: 1, flags: intervalOpenMax}
	if lo, hi := hw.bounds(paramChannels); lo != 2 || hi != 0 {
		t.Fatalf("openMax at hi=1 bounds = %d..%d, want 2..0", lo, hi)
	}
}

func TestChooseFormatRejectsAndZeros(t *testing.T) {
	every := sndHwParams{}
	every.fillAny()

	bit0 := every
	bit0.masks[paramFormat] = sndMask{}
	bit0.masks[paramFormat].bits[0] = 1
	f, ch, r, err := chooseFormat(&bit0)
	if !errors.Is(err, ErrFormatNotSupported) {
		t.Fatalf("a format word with only the invalid entry 0 = (%d, %d, %d, %v), want rejection", f, ch, r, err)
	}
	if f != 0 || ch != 0 || r != 0 {
		t.Fatalf("the rejected choice returned (%d, %d, %d), want zeros", f, ch, r)
	}

	invertedCh := every
	invertedCh.setRange(paramChannels, 4, 2)
	f, ch, r, err = chooseFormat(&invertedCh)
	if !errors.Is(err, ErrFormatNotSupported) || f != 0 || ch != 0 || r != 0 {
		t.Fatalf("inverted channels = (%d, %d, %d, %v), want rejection with zeros", f, ch, r, err)
	}

	invertedRate := every
	invertedRate.setRange(paramRate, 100000, 96000)
	f, ch, r, err = chooseFormat(&invertedRate)
	if !errors.Is(err, ErrFormatNotSupported) || f != 0 || ch != 0 || r != 0 {
		t.Fatalf("inverted rate = (%d, %d, %d, %v), want rejection with zeros", f, ch, r, err)
	}
}

func TestALSABoundaryIsAbsolute(t *testing.T) {
	if unsafe.Sizeof(uint(0)) == 8 && alsaBoundary(1) != 1<<60 {
		t.Fatalf("alsaBoundary(1) = %d, want 2^60 on 64-bit", alsaBoundary(1))
	}
}

// TestParseProcPCMDistinguishesColumns feeds lines where the colon fields
// differ, so parser indexes (2-field skip, name = field 1, flags from field 3
// on) are read, not skipped over.
func TestParseProcPCMDistinguishesColumns(t *testing.T) {
	listing := "03-01: Two Only\n" +
		"05-06: LeftName : playback 9 : capture 1\n" +
		"07-08: Three : Mid\n"
	devs := parseProcPCM(strings.NewReader(listing))
	if len(devs) != 2 {
		t.Fatalf("devices = %+v, want the 2-field line skipped and two parsed", devs)
	}
	if d := devs[0]; d.card != 5 || d.dev != 6 || d.name != "LeftName" || d.playback || !d.capture {
		t.Fatalf("first = %+v, want 5/6 LeftName, capture only", d)
	}
	if d := devs[1]; d.card != 7 || d.dev != 8 || d.name != "Three" || d.playback || d.capture {
		t.Fatalf("second = %+v, want 7/8 Three, no flags", d)
	}
}

func TestParseHwIDRejectsBareNumbers(t *testing.T) {
	if c, d, ok := parseHwID("1,2"); ok || c != 0 || d != 0 {
		t.Fatalf(`parseHwID("1,2") = (%d, %d, %v), want ok=false`, c, d, ok)
	}
}

func TestFirstCapturePCMInReportsZeroDevice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pcm")
	if err := os.WriteFile(path, []byte("00-03: HDMI 0 : HDMI 0 : playback 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	card, dev, name, err := firstCapturePCMIn(path)
	if !errors.Is(err, ErrNoDevice) || card != 0 || dev != 0 || name != "" {
		t.Fatalf("playback-only listing = (%d, %d, %q, %v), want zeros with ErrNoDevice", card, dev, name, err)
	}
	card, dev, name, err = firstCapturePCMIn(filepath.Join(t.TempDir(), "missing"))
	if !errors.Is(err, ErrNoDevice) || card != 0 || dev != 0 || name != "" {
		t.Fatalf("missing listing = (%d, %d, %q, %v), want zeros with ErrNoDevice", card, dev, name, err)
	}
}

// TestALSAAbiFieldWidths pins the mirror structs' field widths: the tail
// padding rounds a ±1 array literal back to the same Sizeof and ioctl size,
// so only the widths observe the asound.h literals.
func TestALSAAbiFieldWidths(t *testing.T) {
	var hw sndHwParams
	var sw sndSwParams
	if len(hw.sync) != 16 || len(hw.reserved) != 48 || len(sw.reserved) != 56 {
		t.Fatalf("ABI widths: hw.sync=%d hw.reserved=%d sw.reserved=%d, want 16/48/56", len(hw.sync), len(hw.reserved), len(sw.reserved))
	}
}

// TestParseProcPCMAccumulatesFlags feeds one device whose playback and
// capture markers sit in separate colon fields ahead of a field matching
// neither, so the || fold must carry the earlier hits across later fields.
func TestParseProcPCMAccumulatesFlags(t *testing.T) {
	devs := parseProcPCM(strings.NewReader("01-02: Combo : Combo : playback 1 : capture 1 : idle 0\n"))
	if len(devs) != 1 {
		t.Fatalf("devices = %+v, want one", devs)
	}
	if d := devs[0]; d.card != 1 || d.dev != 2 || !d.playback || !d.capture {
		t.Fatalf("flags = %+v, want 1/2 with playback and capture kept across fields", d)
	}
}

// TestFirstCapturePCMInNonZeroDevice pins the reported card, dev and name on
// a capture device whose numbers are non-zero: the 00-00 first devices of the
// other listings cannot see a zeroed return value.
func TestFirstCapturePCMInNonZeroDevice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pcm")
	listing := "07-00: HDMI 0 : HDMI 0 : playback 1\n" +
		"03-08: USB Mic : USB Mic : capture 1\n"
	if err := os.WriteFile(path, []byte(listing), 0o644); err != nil {
		t.Fatal(err)
	}
	card, dev, name, err := firstCapturePCMIn(path)
	if err != nil || card != 3 || dev != 8 || name != "USB Mic" {
		t.Fatalf("firstCapturePCMIn = (%d, %d, %q, %v), want (3, 8, \"USB Mic\", nil)", card, dev, name, err)
	}
}
