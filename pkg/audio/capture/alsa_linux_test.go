//go:build linux && (amd64 || arm64 || riscv64 || loong64 || 386 || arm)

package capture

import (
	"errors"
	"testing"
)

// TestALSAMissingDevice: the open path's errno mapping end to end. syscall.Open
// reports a bare errno, so the wrap names the path exactly once.
func TestALSAMissingDevice(t *testing.T) {
	_, err := openPCM(99, 99)
	if !errors.Is(err, ErrNoDevice) {
		t.Fatalf("openPCM(99, 99) error = %v, want ErrNoDevice", err)
	}
	if err.Error() != "capture: no device: alsa: open /dev/snd/pcmC99D99c: no such file or directory" {
		t.Fatalf("openPCM(99, 99) error = %q", err.Error())
	}
}

func TestAlsaCaptureSmoke(t *testing.T) {
	runCaptureSmoke(t, "alsa")
}
