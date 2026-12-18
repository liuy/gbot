//go:build darwin

package capture

import "testing"

func TestCoreAudioCaptureSmoke(t *testing.T) {
	runCaptureSmoke(t, "coreaudio")
}
