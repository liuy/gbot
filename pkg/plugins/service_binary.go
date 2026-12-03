package plugins

import (
	"os"
	"path/filepath"
	"strings"
)

// assetArch maps GOARCH to the GitHub-release convention.
func assetArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x64"
	case "386":
		return "x86"
	default:
		return goarch
	}
}

func exeSuffix(goos string) string {
	if goos == "windows" {
		return ".exe"
	}
	return ""
}

// expandAssetURL renders the manifest's release URL for one platform. The
// daemon never fetches it: the packaging script and make install are the
// consumers, so the pinned URL stays the single source of the asset identity.
func expandAssetURL(tpl, goos, goarch string) string {
	return strings.NewReplacer("${OS}", goos, "${ARCH}", assetArch(goarch), "${EXE}", exeSuffix(goos)).Replace(tpl)
}

func exeName(name, goos string) string {
	return name + exeSuffix(goos)
}

// binDir is where managed service binaries live. The Windows installer points
// GBOT_BIN_DIR at $INSTDIR\bin (only its elevated setup ever writes there);
// elsewhere make install fetches the pinned release into ~/.gbot/bin.
func binDir() string {
	if dir := os.Getenv(EnvVarBinDir); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gbot", "bin")
}

// Path is where the managed binary for b is looked up on goos: the same path
// the Windows installer pre-fills and make install fetches into. A miss is a
// user-actionable "missing" state — the daemon never downloads.
func (b *ServiceBinary) Path(goos string) string {
	return filepath.Join(binDir(), exeName(b.Name, goos))
}
