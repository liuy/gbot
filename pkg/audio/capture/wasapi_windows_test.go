//go:build windows && (amd64 || arm64)

package capture

import "testing"

func TestWasapiCaptureSmoke(t *testing.T) {
	runCaptureSmoke(t, "wasapi")
}
