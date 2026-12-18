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
// pinned URL stays the single source of the asset identity across its
// consumers: the runtime installer fetches it, the packaging script and
// make install expand the same template.
func expandAssetURL(tpl, goos, goarch string) string {
	return strings.NewReplacer("${OS}", goos, "${ARCH}", assetArch(goarch), "${EXE}", exeSuffix(goos)).Replace(tpl)
}

func exeName(name, goos string) string {
	return name + exeSuffix(goos)
}

// binDir is where managed service binaries live: ~/.gbot/bin on every
// platform, filled by the Windows installer, make install or the runtime
// installer's daemon-side download.
func binDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gbot", "bin")
}

// Path is where the managed binary for b is looked up on goos: the same path
// the Windows installer, make install and the runtime installer put the
// binary in. A miss is a user-actionable "missing" state until the connector
// install (the card's button) downloads it.
func (b *ServiceBinary) Path(goos string) string {
	return filepath.Join(binDir(), exeName(b.Name, goos))
}
