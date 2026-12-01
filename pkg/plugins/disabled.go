package plugins

import (
	"log/slog"
	"os"
	"path/filepath"
)

// DisabledMarkerPath is the file whose presence means the plugin is disabled:
// <root>/.disabled/<name>, where root is the plugins directory the plugin
// was discovered in. The dot prefix keeps discovery (which skips dotted
// entries) from ever treating the marker dir as a plugin. This marker is the
// only representation of "disabled" — settings.json carries nothing.
func DisabledMarkerPath(root, name string) string {
	return filepath.Join(root, ".disabled", name)
}

// IsDisabled reports whether the plugin's marker exists. A missing marker is
// the default enabled state; any other stat error also reads as enabled —
// fail-open, because an unreadable marker dir must not silently hide every
// plugin (the warning is the visible half of that contract).
func IsDisabled(root, name string) bool {
	_, err := os.Stat(DisabledMarkerPath(root, name))
	if err == nil {
		return true
	}
	if !os.IsNotExist(err) {
		slog.Warn("plugins: disabled marker unreadable, treating as enabled", "path", DisabledMarkerPath(root, name), "error", err)
	}
	return false
}

// skipDisabled is the gate every loader shares: a disabled plugin is dropped
// before any of its files are read. The marker is looked up beside the
// plugin, in the directory discovery found it in, so an explicit-dir scan
// (reload deps, tests) reads its own markers rather than the default dir's.
func skipDisabled(plugin *ResolvedPlugin) bool {
	if !IsDisabled(filepath.Dir(plugin.RootPath), plugin.Name) {
		return false
	}
	slog.Info("plugins: skip disabled", "name", plugin.Name)
	return true
}
