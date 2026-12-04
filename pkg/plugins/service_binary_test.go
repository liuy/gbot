package plugins

import (
	"path/filepath"
	"testing"
)

func TestServiceBinary_ExpandAssetURL(t *testing.T) {
	tests := []struct {
		name   string
		tpl    string
		goos   string
		goarch string
		want   string
	}{
		{"linux/amd64", "https://x/open-connector-${OS}-${ARCH}${EXE}", "linux", "amd64", "https://x/open-connector-linux-x64"},
		{"windows/386", "https://x/open-connector-${OS}-${ARCH}${EXE}", "windows", "386", "https://x/open-connector-windows-x86.exe"},
		{"darwin/arm64", "https://x/open-connector-${OS}-${ARCH}${EXE}", "darwin", "arm64", "https://x/open-connector-darwin-arm64"},
		{"linux/arm64 passes through", "https://x/${OS}-${ARCH}", "linux", "arm64", "https://x/linux-arm64"},
		{"no exe off windows", "https://x/${OS}${EXE}", "windows", "amd64", "https://x/windows.exe"},
		{"unknown token left as-is", "https://x/${OS}/${FOO}", "linux", "amd64", "https://x/linux/${FOO}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := expandAssetURL(tt.tpl, tt.goos, tt.goarch); got != tt.want {
				t.Errorf("expandAssetURL = %q, want %q", got, tt.want)
			}
		})
	}
	if got := assetArch("riscv64"); got != "riscv64" {
		t.Errorf("assetArch(riscv64) = %q, want riscv64", got)
	}
}

func TestServiceBinary_ExeName(t *testing.T) {
	if got := exeName("open-connector", "windows"); got != "open-connector.exe" {
		t.Errorf("exeName(windows) = %q, want open-connector.exe", got)
	}
	if got := exeName("open-connector", "linux"); got != "open-connector" {
		t.Errorf("exeName(linux) = %q, want open-connector", got)
	}
}

// Path is <home>/.gbot/bin/<name>[.exe] on every platform — the one place the
// Windows installer pre-fills and make install fetches into. No version
// subdirectory: one binary per name, replaced by the installer or the install
// script.
func TestServiceBinary_Path(t *testing.T) {
	b := &ServiceBinary{Name: "open-connector", Version: "v1.11.0"}
	home := t.TempDir()
	setHome(t, home)
	if got, want := b.Path("windows"), filepath.Join(home, ".gbot", "bin", "open-connector.exe"); got != want {
		t.Errorf("Path(windows) = %q, want %q", got, want)
	}
	if got, want := b.Path("linux"), filepath.Join(home, ".gbot", "bin", "open-connector"); got != want {
		t.Errorf("Path(linux) = %q, want %q", got, want)
	}
}

// A machine upgraded from the machine-wide installer keeps GBOT_BIN_DIR in
// HKCU\Environment until the new installer's cleanup runs, and a daemon started
// before that must not look in the deleted Program Files dir.
func TestServiceBinary_PathIgnoresLegacyBinDirEnv(t *testing.T) {
	b := &ServiceBinary{Name: "open-connector", Version: "v1.11.0"}
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("GBOT_BIN_DIR", `C:\Program Files\GBot\bin`)
	if got, want := b.Path("windows"), filepath.Join(home, ".gbot", "bin", "open-connector.exe"); got != want {
		t.Errorf("Path(windows) = %q, want %q: GBOT_BIN_DIR is retired", got, want)
	}
}
