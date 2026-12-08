package launch

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestShellLaunchRequestWireFormat(t *testing.T) {
	req := shellLaunchRequest{File: `C:\Program Files\App.exe`, Args: "-k v", Show: 4}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(wire) != 3 {
		t.Fatalf("wire keys = %v, want exactly file/args/show", wire)
	}
	if wire["file"] != `C:\Program Files\App.exe` || wire["args"] != "-k v" || wire["show"] != float64(4) {
		t.Fatalf("wire values = %v", wire)
	}
	// The helper reads exactly one stdin line, so the payload may never
	// carry a raw newline — even in the strings.
	nl := shellLaunchRequest{File: "we\nird.exe", Args: "a\nb", Show: -2}
	nb, err := json.Marshal(nl)
	if err != nil {
		t.Fatalf("marshal newline request: %v", err)
	}
	if strings.Contains(string(nb), "\n") {
		t.Fatalf("request JSON contains a raw newline: %s", nb)
	}
	var back shellLaunchRequest
	if err := json.Unmarshal(nb, &back); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if back != nl {
		t.Fatalf("round trip = %+v, want %+v", back, nl)
	}
}

func TestParseHelperOutputPID(t *testing.T) {
	pid, errMsg, err := parseHelperOutput("PID 4242\n", 0)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if errMsg != "" {
		t.Fatalf("errMsg = %q, want empty", errMsg)
	}
	if pid != 4242 {
		t.Fatalf("pid = %d, want 4242", pid)
	}
	// "PID 0" is a success line whose shell gave no pid (document
	// activation) — it must not degrade into the no-result error.
	pid, errMsg, err = parseHelperOutput("PID 0\r\n", 0)
	if err != nil || errMsg != "" || pid != 0 {
		t.Fatalf("pid-0 line: pid=%d errMsg=%q err=%v, want pid 0 and no error", pid, errMsg, err)
	}
}

func TestParseHelperOutputErr(t *testing.T) {
	pid, errMsg, err := parseHelperOutput("ERR The system cannot find the file specified.\r\n", 0)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if pid != 0 {
		t.Fatalf("pid = %d, want 0", pid)
	}
	if errMsg != "The system cannot find the file specified." {
		t.Fatalf("errMsg = %q", errMsg)
	}
}

func TestParseHelperOutputNoResult(t *testing.T) {
	// Both an empty stdout (crashed helper) and foreign stdout (a test
	// binary rejecting the unknown flag) must produce the same exact
	// no-result error carrying the exit code.
	for _, out := range []string{
		"",
		"flag provided but not defined: -cua-shell-launch\nUsage of gbot:\n",
	} {
		pid, errMsg, err := parseHelperOutput(out, 2)
		if errMsg != "" {
			t.Fatalf("errMsg = %q, want empty", errMsg)
		}
		if pid != 0 {
			t.Fatalf("pid = %d, want 0", pid)
		}
		if err == nil || err.Error() != "the shell launch helper exited with code 0x2 without a result" {
			t.Fatalf("err = %v, want exact no-result text with code 0x2", err)
		}
	}
}

func TestParseHelperOutputMalformedPID(t *testing.T) {
	_, _, err := parseHelperOutput("PID twelve\n", 0)
	if err == nil || err.Error() != `the shell launch helper reported "PID twelve"` {
		t.Fatalf("err = %v, want exact malformed-line error", err)
	}
}

func TestFormatHelperResult(t *testing.T) {
	if got := formatHelperResult(4242, ""); got != "PID 4242" {
		t.Fatalf("formatHelperResult(4242, \"\") = %q, want %q", got, "PID 4242")
	}
	if got := formatHelperResult(0, "Access is denied."); got != "ERR Access is denied." {
		t.Fatalf("formatHelperResult(0, msg) = %q, want %q", got, "ERR Access is denied.")
	}
	// The helper never sets both, but if it did the error form must win —
	// a "PID" line on failure would read as a success.
	if got := formatHelperResult(9, "boom"); got != "ERR boom" {
		t.Fatalf("formatHelperResult(9, \"boom\") = %q, want %q", got, "ERR boom")
	}
}

func TestShellLaunchTimeoutErrorText(t *testing.T) {
	// %q quoting applies (a Windows path renders with doubled backslashes);
	// the pin below covers the wording, the 15s bound and the quoting.
	want := `Launch of "notepad" timed out after 15s — the target likely has no ` +
		`registered handler and a blocking shell dialog appeared on the ` +
		`session desktop; aborted to keep the daemon responsive.`
	if got := shellLaunchTimeoutError("notepad").Error(); got != want {
		t.Fatalf("timeout error = %q, want %q", got, want)
	}
}
