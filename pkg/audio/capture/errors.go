package capture

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinels the backends map their native failures to (errors.Is works
// through HResult.Unwrap and the fmt.Errorf wraps). They replace audiogo's
// result table with the eight a capture stream can actually hit.
var (
	ErrNoDevice                   = errors.New("capture: no device")
	ErrBusy                       = errors.New("capture: device busy")
	ErrAccessDenied               = errors.New("capture: access denied")
	ErrFormatNotSupported         = errors.New("capture: format not supported")
	ErrDeviceNotInitialized       = errors.New("capture: device not initialized")
	ErrFailedToOpenBackendDevice  = errors.New("capture: failed to open backend device")
	ErrFailedToStartBackendDevice = errors.New("capture: failed to start backend device")
	ErrFailedToStopBackendDevice  = errors.New("capture: failed to stop backend device")
)

// HResult is a failed COM call: Op names the method, HR the raw code so the
// shell log can name it, Kind the sentinel the failure maps to (errors.Is
// works). audiogo collapsed every HRESULT into one of two sentinels, which
// is how the cpal #1200 investigation lost the actual code.
type HResult struct {
	Op   string
	HR   uint32
	Kind error
}

func (e *HResult) Error() string {
	var b strings.Builder
	if e.Kind != nil {
		b.WriteString(e.Kind.Error())
		b.WriteString(": ")
	}
	fmt.Fprintf(&b, "wasapi: %s failed hr=0x%08X", e.Op, e.HR)
	if name := hrName(e.HR); name != "" {
		fmt.Fprintf(&b, " (%s)", name)
	}
	return b.String()
}

func (e *HResult) Unwrap() error { return e.Kind }

// hrName names the HRESULTs a WASAPI capture can return (miniaudio.h
// 19823-19854, plus the two Win32 codes the enumerator and Initialize hand
// out); "" for anything else.
func hrName(hr uint32) string {
	switch hr {
	case 0x88890001:
		return "AUDCLNT_E_NOT_INITIALIZED"
	case 0x88890002:
		return "AUDCLNT_E_ALREADY_INITIALIZED"
	case 0x88890003:
		return "AUDCLNT_E_WRONG_ENDPOINT_TYPE"
	case 0x88890004:
		return "AUDCLNT_E_DEVICE_INVALIDATED"
	case 0x88890005:
		return "AUDCLNT_E_NOT_STOPPED"
	case 0x88890006:
		return "AUDCLNT_E_BUFFER_TOO_LARGE"
	case 0x88890007:
		return "AUDCLNT_E_OUT_OF_ORDER"
	case 0x88890008:
		return "AUDCLNT_E_UNSUPPORTED_FORMAT"
	case 0x88890009:
		return "AUDCLNT_E_INVALID_SIZE"
	case 0x8889000A:
		return "AUDCLNT_E_DEVICE_IN_USE"
	case 0x8889000B:
		return "AUDCLNT_E_BUFFER_OPERATION_PENDING"
	case 0x8889000C:
		return "AUDCLNT_E_THREAD_NOT_REGISTERED"
	case 0x8889000D:
		return "AUDCLNT_E_NO_SINGLE_PROCESS"
	case 0x8889000E:
		return "AUDCLNT_E_EXCLUSIVE_MODE_NOT_ALLOWED"
	case 0x8889000F:
		return "AUDCLNT_E_ENDPOINT_CREATE_FAILED"
	case 0x88890010:
		return "AUDCLNT_E_SERVICE_NOT_RUNNING"
	case 0x88890011:
		return "AUDCLNT_E_EVENTHANDLE_NOT_EXPECTED"
	case 0x88890012:
		return "AUDCLNT_E_EXCLUSIVE_MODE_ONLY"
	case 0x88890013:
		return "AUDCLNT_E_BUFDURATION_PERIOD_NOT_EQUAL"
	case 0x88890014:
		return "AUDCLNT_E_EVENTHANDLE_NOT_SET"
	case 0x88890015:
		return "AUDCLNT_E_INCORRECT_BUFFER_SIZE"
	case 0x88890016:
		return "AUDCLNT_E_BUFFER_SIZE_ERROR"
	case 0x88890017:
		return "AUDCLNT_E_CPUUSAGE_EXCEEDED"
	case 0x88890018:
		return "AUDCLNT_E_BUFFER_ERROR"
	case 0x88890019:
		return "AUDCLNT_E_BUFFER_SIZE_NOT_ALIGNED"
	case 0x88890020:
		return "AUDCLNT_E_INVALID_DEVICE_PERIOD"
	case 0x88890021:
		return "AUDCLNT_E_INVALID_STREAM_FLAG"
	case 0x88890022:
		return "AUDCLNT_E_ENDPOINT_OFFLOAD_NOT_CAPABLE"
	case 0x88890023:
		return "AUDCLNT_E_OUT_OF_OFFLOAD_RESOURCES"
	case 0x88890024:
		return "AUDCLNT_E_OFFLOAD_MODE_ONLY"
	case 0x88890025:
		return "AUDCLNT_E_NONOFFLOAD_MODE_ONLY"
	case 0x88890026:
		return "AUDCLNT_E_RESOURCES_INVALIDATED"
	case 0x80070490:
		return "ERROR_NOT_FOUND"
	case 0x80070005:
		return "E_ACCESSDENIED"
	}
	return ""
}
