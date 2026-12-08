//go:build windows

package cua

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// install_windows.go is the real exec side of `gbot cua install`: the
// one-time legacy cleanup lines, the PowerShell task/shortcut registration,
// schtasks /Run, a detached daemon start, and the connection probe against
// http://127.0.0.1:8765/cua (GBOT_WS_ADDR redirects it).
func platformInstallDeps() *InstallDeps {
	exe, exeErr := os.Executable()
	return &InstallDeps{
		Cleanup: legacyCleanup,
		RegisterTask: func() error {
			if exeErr != nil {
				return exeErr
			}
			return runPS(RenderTaskCommand(exe))
		},
		StartupShortcut: func() error {
			if exeErr != nil {
				return exeErr
			}
			return runPS(RenderStartupFallback(exe))
		},
		RunTask: func() error {
			return exec.Command("schtasks", "/Run", "/TN", TaskName).Run()
		},
		StartDetached: func() error {
			if exeErr != nil {
				return exeErr
			}
			// cmd start detaches: the installer process exits while the
			// daemon boots (the probe's 30s budget covers that boot).
			return exec.Command("cmd", "/c", "start", "", exe, "-d").Start()
		},
		Probe: func(ctx context.Context) ProbeResult {
			if ProbeDaemon == nil {
				return ProbeResult{Err: "probe not wired in this build"}
			}
			return ProbeDaemon(ctx, probeHost())
		},
	}
}

// runPS runs one rendered PowerShell command, failing on a non-zero exit.
func runPS(script string) error {
	out, err := exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", script).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v (%s)", err, string(out))
	}
	return nil
}

// legacyCleanup is the one-time, idempotent removal of everything the old
// bridge deployment put on the guest: the bridge/driver processes, the
// firewall rule (admin-only — the exit code is logged, never fatal), the
// .gbot-cua tree, and the old token/driver-bin files under the plugin data.
func legacyCleanup() []string {
	var lines []string
	run := func(line string, argv ...string) {
		if err := exec.Command(argv[0], argv[1:]...).Run(); err != nil {
			lines = append(lines, line+": "+err.Error())
			return
		}
		lines = append(lines, line+": ok")
	}
	run("cleanup: taskkill cua-bridge", "taskkill", "/IM", "cua-bridge.exe", "/F")
	run("cleanup: taskkill cua-driver", "taskkill", "/IM", "cua-driver.exe", "/F")
	run("cleanup: taskkill cua-driver-uia", "taskkill", "/IM", "cua-driver-uia.exe", "/F")
	// Needs admin; a refusal is expected on a non-elevated run and logged.
	run("cleanup: delete firewall rule gbot-cua-bridge",
		"netsh", "advfirewall", "firewall", "delete", "rule", "name=gbot-cua-bridge")
	run("cleanup: remove .gbot-cua", "cmd", "/c", "rmdir", "/s", "/q", "%USERPROFILE%\\.gbot-cua")
	home, err := os.UserHomeDir()
	if err != nil {
		lines = append(lines, "cleanup: plugin data files: "+err.Error())
		return lines
	}
	dataDir := filepath.Join(home, ".gbot", "plugins", "data", "cua")
	if err := os.Remove(filepath.Join(dataDir, "secrets", "bridge-token")); err != nil && !os.IsNotExist(err) {
		lines = append(lines, "cleanup: bridge-token: "+err.Error())
	} else {
		lines = append(lines, "cleanup: bridge-token: ok")
	}
	if err := os.RemoveAll(filepath.Join(dataDir, "bin")); err != nil {
		lines = append(lines, "cleanup: old driver bin: "+err.Error())
	} else {
		lines = append(lines, "cleanup: old driver bin: ok")
	}
	return lines
}
