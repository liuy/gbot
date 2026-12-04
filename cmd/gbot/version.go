package main

import (
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"slices"
	"time"
)

// isVersionRequest reports whether args carry the exact `--version` token.
// Only that spelling: `-v` is --verbose here, and a bare `version` word would
// collide with the restart/wechat token scan in main.
func isVersionRequest(args []string) bool {
	return slices.Contains(args, "--version")
}

// versionLine renders the one-line build identity. loc is injected so the
// local-time rendering is deterministic under test (production passes
// time.Local). A missing or malformed revision/time downgrades to the no-vcs
// form: a half identity reads as a real one, so none is the honest output.
func versionLine(rev, vcsTime string, modified bool, goos, goarch, goVer string, loc *time.Location) string {
	platform := goVer + " " + goos + "/" + goarch
	noVCS := "gbot (no vcs) " + platform
	if rev == "" {
		return noVCS
	}
	t, err := time.Parse(time.RFC3339, vcsTime)
	if err != nil {
		return noVCS
	}
	state := "clean"
	if modified {
		state = "dirty"
	}
	return fmt.Sprintf("gbot %s (%s, %s) %s", rev[:min(8, len(rev))], t.In(loc).Format("2006-01-02 15:04 -07"), state, platform)
}

// writeVersion prints versionLine for the vcs.* build settings, in loc.
func writeVersion(out io.Writer, settings []debug.BuildSetting, loc *time.Location) {
	var rev, vcsTime string
	var modified bool
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.time":
			vcsTime = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	_, _ = fmt.Fprintln(out, versionLine(rev, vcsTime, modified, runtime.GOOS, runtime.GOARCH, runtime.Version(), loc))
}

// readBuildInfo is a var so tests can feed stamped settings: a go test
// binary is compiled from a _testmain.go outside the VCS root and carries
// no vcs.* keys, so the real function only ever reaches the no-vcs path.
var readBuildInfo = debug.ReadBuildInfo

// printVersion handles `gbot --version`: writes the line and reports whether
// main must exit 0 right there, before anything else boots.
//
// The windowsgui build has no console: a bare `gbot --version` in cmd prints
// nothing visible, while redirection and pipes receive the text because those
// handles come from the caller. Accepted edge, no AttachConsole.
func printVersion(args []string, out io.Writer) bool {
	if !isVersionRequest(args) {
		return false
	}
	var settings []debug.BuildSetting
	if bi, ok := readBuildInfo(); ok {
		settings = bi.Settings
	}
	writeVersion(out, settings, time.Local)
	return true
}
