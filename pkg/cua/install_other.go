//go:build !windows

package cua

// install_other.go: the engine rides the Windows daemon's interactive
// session (UIA/SendInput/GDI are session-scoped), so the install sequence —
// logon task, Startup fallback, schtasks run, desktop probe — has no
// meaning off Windows. RunInstall prints Windows-only and returns 2.
func platformInstallDeps() *InstallDeps {
	return nil
}
