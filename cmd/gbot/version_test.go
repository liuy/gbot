package main

import (
	"bytes"
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

var plus8 = time.FixedZone("CST", 8*3600)

func TestVersionLine(t *testing.T) {
	const full = "55c0b2109f6e4c3b7a1d2e3f4a5b6c7d8e9f0a1b"
	const noVCS = "gbot (no vcs) go1.27.4 linux/amd64"
	tests := []struct {
		name     string
		rev      string
		vcsTime  string
		modified bool
		goos     string
		goarch   string
		goVer    string
		loc      *time.Location
		want     string
	}{
		{"clean, +08", full, "2026-12-04T04:13:12Z", false, "linux", "amd64", "go1.27.4", plus8,
			"gbot 55c0b210 (2026-12-04 12:13 +08, clean) go1.27.4 linux/amd64"},
		{"dirty, +08", full, "2026-12-04T04:13:12Z", true, "linux", "amd64", "go1.27.4", plus8,
			"gbot 55c0b210 (2026-12-04 12:13 +08, dirty) go1.27.4 linux/amd64"},
		{"eight-char revision kept whole", "55c0b210", "2026-12-04T04:13:12Z", false, "linux", "amd64", "go1.27.4", plus8,
			"gbot 55c0b210 (2026-12-04 12:13 +08, clean) go1.27.4 linux/amd64"},
		{"negative offset rolls the date back", "55c0b210", "2026-12-04T04:13:12Z", false, "linux", "amd64", "go1.27.4",
			time.FixedZone("EST", -5*3600),
			"gbot 55c0b210 (2026-12-03 23:13 -05, clean) go1.27.4 linux/amd64"},
		{"UTC prints a numeric offset, not Z", "55c0b210", "2026-12-04T04:13:12Z", false, "linux", "amd64", "go1.27.4", time.UTC,
			"gbot 55c0b210 (2026-12-04 04:13 +00, clean) go1.27.4 linux/amd64"},
		{"other platform passes through", "55c0b210", "2026-12-04T04:13:12Z", false, "windows", "arm64", "go1.26.0", plus8,
			"gbot 55c0b210 (2026-12-04 12:13 +08, clean) go1.26.0 windows/arm64"},
		{"no revision", "", "2026-12-04T04:13:12Z", false, "linux", "amd64", "go1.27.4", plus8, noVCS},
		{"malformed time", "55c0b210", "Dec 4 2026", false, "linux", "amd64", "go1.27.4", plus8, noVCS},
		{"missing time", "55c0b210", "", false, "linux", "amd64", "go1.27.4", plus8, noVCS},
		{"dirty without revision is still no vcs", "", "2026-12-04T04:13:12Z", true, "linux", "amd64", "go1.27.4", plus8, noVCS},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := versionLine(tt.rev, tt.vcsTime, tt.modified, tt.goos, tt.goarch, tt.goVer, tt.loc)
			if got != tt.want {
				t.Errorf("versionLine() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestIsVersionRequest(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{[]string{"--version"}, true},
		{[]string{"-d", "--version"}, true},
		{[]string{"--version", "wechat", "login"}, true},
		{nil, false},
		{[]string{}, false},
		{[]string{"-version"}, false},
		{[]string{"version"}, false},
		{[]string{"--verbose"}, false},
		{[]string{"-v"}, false},
		{[]string{"--version=1"}, false},
	}
	for _, tt := range tests {
		if got := isVersionRequest(tt.args); got != tt.want {
			t.Errorf("isVersionRequest(%q) = %v, want %v", tt.args, got, tt.want)
		}
	}
}

func TestWriteVersion(t *testing.T) {
	platform := runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH
	// Order and foreign keys mirror a real BuildInfo.Settings slice.
	clean := []debug.BuildSetting{
		{Key: "-buildmode", Value: "exe"},
		{Key: "vcs", Value: "git"},
		{Key: "vcs.revision", Value: "55c0b2109f6e4c3b7a1d2e3f4a5b6c7d8e9f0a1b"},
		{Key: "vcs.modified", Value: "false"},
		{Key: "vcs.time", Value: "2026-12-04T04:13:12Z"},
		{Key: "GOARCH", Value: "amd64"},
	}
	dirty := []debug.BuildSetting{
		{Key: "vcs.revision", Value: "55c0b2109f6e4c3b7a1d2e3f4a5b6c7d8e9f0a1b"},
		{Key: "vcs.time", Value: "2026-12-04T04:13:12Z"},
		{Key: "vcs.modified", Value: "true"},
	}
	tests := []struct {
		name     string
		settings []debug.BuildSetting
		want     string
	}{
		{"clean", clean, "gbot 55c0b210 (2026-12-04 12:13 +08, clean) " + platform + "\n"},
		{"dirty", dirty, "gbot 55c0b210 (2026-12-04 12:13 +08, dirty) " + platform + "\n"},
		{"tarball build (no vcs keys)", clean[:2], "gbot (no vcs) " + platform + "\n"},
		{"nil settings", nil, "gbot (no vcs) " + platform + "\n"},
		{"revision without time", []debug.BuildSetting{
			{Key: "vcs.revision", Value: "55c0b2109f6e4c3b7a1d2e3f4a5b6c7d8e9f0a1b"},
			{Key: "vcs.modified", Value: "false"},
		}, "gbot (no vcs) " + platform + "\n"},
		{"time without revision", []debug.BuildSetting{
			{Key: "vcs.time", Value: "2026-12-04T04:13:12Z"},
			{Key: "vcs.modified", Value: "false"},
		}, "gbot (no vcs) " + platform + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			writeVersion(&buf, tt.settings, plus8)
			if got := buf.String(); got != tt.want {
				t.Errorf("writeVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPrintVersion(t *testing.T) {
	var buf bytes.Buffer
	if printVersion([]string{"-v"}, &buf) {
		t.Errorf("printVersion(-v) = true, want false: -v is --verbose here")
	}
	if buf.String() != "" {
		t.Errorf("printVersion(-v) wrote %q, want nothing", buf.String())
	}

	buf.Reset()
	if !printVersion([]string{"-d", "--version"}, &buf) {
		t.Fatal("printVersion(-d --version) = false, want true")
	}
	// A go test binary carries no vcs.* settings (its _testmain.go lives
	// outside the VCS root), so this pins the glue to the no-vcs line over
	// the process's real platform identity; the stamped path is TestWriteVersion.
	want := "gbot (no vcs) " + runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH + "\n"
	if got := buf.String(); got != want {
		t.Errorf("printVersion(--version) = %q, want %q", got, want)
	}
}

// The stamped path needs injected settings (see readBuildInfo); the expected
// line is built from the pure formatter pinned by TestVersionLine, so this
// asserts the wiring: BuildInfo settings -> rev/time/modified -> time.Local.
func TestPrintVersion_StampedBinary(t *testing.T) {
	orig := readBuildInfo
	t.Cleanup(func() { readBuildInfo = orig })
	const rev = "55c0b2109f6e4c3b7a1d2e3f4a5b6c7d8e9f0a1b"
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{
			{Key: "vcs", Value: "git"},
			{Key: "vcs.revision", Value: rev},
			{Key: "vcs.time", Value: "2026-12-04T04:13:12Z"},
			{Key: "vcs.modified", Value: "true"},
		}}, true
	}
	var buf bytes.Buffer
	if !printVersion([]string{"--version"}, &buf) {
		t.Fatal("printVersion(--version) = false, want true")
	}
	want := versionLine(rev, "2026-12-04T04:13:12Z", true, runtime.GOOS, runtime.GOARCH, runtime.Version(), time.Local) + "\n"
	if got := buf.String(); got != want {
		t.Errorf("printVersion(--version) = %q, want %q", got, want)
	}

	// A binary without module info reports !ok and nil: no-vcs, no panic.
	readBuildInfo = func() (*debug.BuildInfo, bool) { return nil, false }
	buf.Reset()
	if !printVersion([]string{"--version"}, &buf) {
		t.Fatal("printVersion(--version) = false without build info, want true")
	}
	want = versionLine("", "", false, runtime.GOOS, runtime.GOARCH, runtime.Version(), time.Local) + "\n"
	if got := buf.String(); got != want {
		t.Errorf("printVersion(--version) without build info = %q, want %q", got, want)
	}
}
