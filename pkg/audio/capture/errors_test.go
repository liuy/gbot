package capture

import (
	"errors"
	"fmt"
	"testing"
)

func TestHResultError(t *testing.T) {
	cases := []struct {
		err  *HResult
		want string
	}{
		{&HResult{Op: "IAudioClient::Initialize", HR: 0x88890008, Kind: ErrFormatNotSupported},
			"capture: format not supported: wasapi: IAudioClient::Initialize failed hr=0x88890008 (AUDCLNT_E_UNSUPPORTED_FORMAT)"},
		{&HResult{Op: "IMMDeviceEnumerator::GetDefaultAudioEndpoint", HR: 0x80070490, Kind: ErrNoDevice},
			"capture: no device: wasapi: IMMDeviceEnumerator::GetDefaultAudioEndpoint failed hr=0x80070490 (ERROR_NOT_FOUND)"},
		{&HResult{Op: "IAudioClient::Start", HR: 0x88890004},
			"wasapi: IAudioClient::Start failed hr=0x88890004 (AUDCLNT_E_DEVICE_INVALIDATED)"},
		{&HResult{Op: "IAudioClient::Start", HR: 0x12345678, Kind: ErrFailedToStartBackendDevice},
			"capture: failed to start backend device: wasapi: IAudioClient::Start failed hr=0x12345678"},
	}
	for _, tc := range cases {
		if got := tc.err.Error(); got != tc.want {
			t.Fatalf("Error() = %q, want %q", got, tc.want)
		}
	}
}

func TestHResultUnwrap(t *testing.T) {
	for _, kind := range []error{ErrNoDevice, ErrBusy, ErrAccessDenied, ErrFormatNotSupported, ErrFailedToOpenBackendDevice, ErrFailedToStartBackendDevice, ErrFailedToStopBackendDevice} {
		err := error(&HResult{Op: "x", HR: 1, Kind: kind})
		if !errors.Is(err, kind) {
			t.Fatalf("errors.Is(%v, %v) = false", err, kind)
		}
		if errors.Is(err, ErrDeviceNotInitialized) {
			t.Fatalf("errors.Is(%v, ErrDeviceNotInitialized) = true for kind %v", err, kind)
		}
	}
	if err := error(&HResult{Op: "x", HR: 1}); errors.Is(err, ErrNoDevice) {
		t.Fatal("a nil-Kind HResult matched a sentinel")
	}
	// Through an outer wrap, as a caller adding context would do.
	wrapped := fmt.Errorf("open hold: %w", &HResult{Op: "x", HR: 1, Kind: ErrNoDevice})
	if !errors.Is(wrapped, ErrNoDevice) {
		t.Fatalf("errors.Is through a wrap = false for %v", wrapped)
	}
	if wrapped.Error() != "open hold: capture: no device: wasapi: x failed hr=0x00000001" {
		t.Fatalf("wrapped text = %q", wrapped.Error())
	}
}

func TestHrName(t *testing.T) {
	// Every entry of the table (miniaudio.h 19823-19854 plus the two Win32
	// codes), and the unknown gaps on both sides of the AUDCLNT range.
	cases := []struct {
		hr   uint32
		want string
	}{
		{0x88890001, "AUDCLNT_E_NOT_INITIALIZED"},
		{0x88890002, "AUDCLNT_E_ALREADY_INITIALIZED"},
		{0x88890003, "AUDCLNT_E_WRONG_ENDPOINT_TYPE"},
		{0x88890004, "AUDCLNT_E_DEVICE_INVALIDATED"},
		{0x88890005, "AUDCLNT_E_NOT_STOPPED"},
		{0x88890006, "AUDCLNT_E_BUFFER_TOO_LARGE"},
		{0x88890007, "AUDCLNT_E_OUT_OF_ORDER"},
		{0x88890008, "AUDCLNT_E_UNSUPPORTED_FORMAT"},
		{0x88890009, "AUDCLNT_E_INVALID_SIZE"},
		{0x8889000A, "AUDCLNT_E_DEVICE_IN_USE"},
		{0x8889000B, "AUDCLNT_E_BUFFER_OPERATION_PENDING"},
		{0x8889000C, "AUDCLNT_E_THREAD_NOT_REGISTERED"},
		{0x8889000D, "AUDCLNT_E_NO_SINGLE_PROCESS"},
		{0x8889000E, "AUDCLNT_E_EXCLUSIVE_MODE_NOT_ALLOWED"},
		{0x8889000F, "AUDCLNT_E_ENDPOINT_CREATE_FAILED"},
		{0x88890010, "AUDCLNT_E_SERVICE_NOT_RUNNING"},
		{0x88890011, "AUDCLNT_E_EVENTHANDLE_NOT_EXPECTED"},
		{0x88890012, "AUDCLNT_E_EXCLUSIVE_MODE_ONLY"},
		{0x88890013, "AUDCLNT_E_BUFDURATION_PERIOD_NOT_EQUAL"},
		{0x88890014, "AUDCLNT_E_EVENTHANDLE_NOT_SET"},
		{0x88890015, "AUDCLNT_E_INCORRECT_BUFFER_SIZE"},
		{0x88890016, "AUDCLNT_E_BUFFER_SIZE_ERROR"},
		{0x88890017, "AUDCLNT_E_CPUUSAGE_EXCEEDED"},
		{0x88890018, "AUDCLNT_E_BUFFER_ERROR"},
		{0x88890019, "AUDCLNT_E_BUFFER_SIZE_NOT_ALIGNED"},
		{0x8889001A, ""},
		{0x88890020, "AUDCLNT_E_INVALID_DEVICE_PERIOD"},
		{0x88890021, "AUDCLNT_E_INVALID_STREAM_FLAG"},
		{0x88890022, "AUDCLNT_E_ENDPOINT_OFFLOAD_NOT_CAPABLE"},
		{0x88890023, "AUDCLNT_E_OUT_OF_OFFLOAD_RESOURCES"},
		{0x88890024, "AUDCLNT_E_OFFLOAD_MODE_ONLY"},
		{0x88890025, "AUDCLNT_E_NONOFFLOAD_MODE_ONLY"},
		{0x88890026, "AUDCLNT_E_RESOURCES_INVALIDATED"},
		{0x88890027, ""},
		{0x88890000, ""},
		{0x80070490, "ERROR_NOT_FOUND"},
		{0x80070005, "E_ACCESSDENIED"},
		{0x80004005, ""},
		{0x12345678, ""},
		{0, ""},
	}
	for _, c := range cases {
		if got := hrName(c.hr); got != c.want {
			t.Errorf("hrName(0x%08X) = %q, want %q", c.hr, got, c.want)
		}
	}
}

func TestInitializeKindMapping(t *testing.T) {
	specifics := []error{ErrFormatNotSupported, ErrAccessDenied, ErrBusy, ErrNoDevice}
	cases := map[uint32]error{
		0x88890008: ErrFormatNotSupported,
		0x80070005: ErrAccessDenied,
		0x8889000A: ErrBusy,
		0x88890004: ErrNoDevice,
		0x88890018: ErrFailedToOpenBackendDevice,
	}
	for hr, want := range cases {
		err := error(initError(hr))
		if !errors.Is(err, want) {
			t.Errorf("initError(0x%08X) = %v, want %v", hr, err, want)
		}
		// Exactly one of the five sentinels matches.
		for _, other := range append(specifics, ErrFailedToOpenBackendDevice) {
			if other != want && errors.Is(err, other) {
				t.Errorf("initError(0x%08X) = %v, also matches %v", hr, err, other)
			}
		}
	}
	if got := initError(0x88890008).Error(); got != "capture: format not supported: wasapi: IAudioClient::Initialize failed hr=0x88890008 (AUDCLNT_E_UNSUPPORTED_FORMAT)" {
		t.Fatalf("initError text = %q", got)
	}
}

func TestStartErrorMapping(t *testing.T) {
	// Always a start failure, plus the hr-specific sentinel when there is one.
	for hr, specific := range map[uint32]error{0x88890004: ErrNoDevice, 0x80070005: ErrAccessDenied} {
		err := error(startError(hr))
		if !errors.Is(err, ErrFailedToStartBackendDevice) || !errors.Is(err, specific) {
			t.Errorf("startError(0x%08X) = %v, want both the start failure and %v", hr, err, specific)
		}
	}
	err := error(startError(0x88890018))
	if !errors.Is(err, ErrFailedToStartBackendDevice) {
		t.Errorf("startError(unmapped) = %v, want the start failure", err)
	}
	if errors.Is(err, ErrNoDevice) || errors.Is(err, ErrAccessDenied) || errors.Is(err, ErrBusy) || errors.Is(err, ErrFormatNotSupported) {
		t.Errorf("startError(unmapped) = %v matched a specific sentinel", err)
	}
	if got := err.Error(); got != "capture: failed to start backend device: wasapi: IAudioClient::Start failed hr=0x88890018 (AUDCLNT_E_BUFFER_ERROR)" {
		t.Fatalf("startError text = %q", got)
	}
}

// TestBufErrorMapping: a failed IAudioCaptureClient call carries its own
// method name (the GetBuffer site used to report IAudioClient::Start) and the
// start mapping, so the shell log names the call that actually failed and
// errors.Is still reaches both sentinels.
func TestBufErrorMapping(t *testing.T) {
	err := bufError("GetBuffer", 0x88890004)
	if !errors.Is(err, ErrFailedToStartBackendDevice) || !errors.Is(err, ErrNoDevice) {
		t.Fatalf("bufError(0x88890004) = %v, want both the start failure and ErrNoDevice", err)
	}
	var hr *HResult
	if !errors.As(err, &hr) || hr.Op != "IAudioCaptureClient::GetBuffer" || hr.HR != 0x88890004 {
		t.Fatalf("bufError = %#v, want Op IAudioCaptureClient::GetBuffer HR 0x88890004", err)
	}
	if got := err.Error(); got != "capture: failed to start backend device: capture: no device: wasapi: IAudioCaptureClient::GetBuffer failed hr=0x88890004 (AUDCLNT_E_DEVICE_INVALIDATED)" {
		t.Fatalf("bufError text = %q", got)
	}
	err = bufError("GetBuffer", 0x88890018)
	if !errors.Is(err, ErrFailedToStartBackendDevice) || errors.Is(err, ErrNoDevice) || errors.Is(err, ErrAccessDenied) || errors.Is(err, ErrBusy) || errors.Is(err, ErrFormatNotSupported) {
		t.Fatalf("bufError(unmapped) = %v, want the start failure only", err)
	}
	if got := err.Error(); got != "capture: failed to start backend device: wasapi: IAudioCaptureClient::GetBuffer failed hr=0x88890018 (AUDCLNT_E_BUFFER_ERROR)" {
		t.Fatalf("bufError(unmapped) text = %q", got)
	}
}
