package cua

import (
	"os"
	"path/filepath"
)

// desktops.go is the desktop identity types. The remote-desktop config store
// (ReadDesktops/SaveDesktops + the settings UI) was retired with the router
// plugin; desktops() exposes only the machine's own desktop until the remote
// config returns, so only the identity types remain.

// LocalHost is the sentinel host naming the machine's own desktop: it
// dispatches in-process through the go-sdk's in-memory transports. It beats a
// derived loopback URL because the daemon's port can change (-p /
// GBOT_WS_ADDR) — a URL entry would silently go stale.
const LocalHost = "in-process"

// Desktop is one desktop.
type Desktop struct {
	Name string `json:"name"`
	Host string `json:"host"`
}

// DesktopsPath is the plugin data dir's config path — the location the
// installer's install.log lives next to.
func DesktopsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gbot", "plugins", "data", "cua", "config.json")
}

// DefaultDesktops is the desktop list: the machine's own desktop.
func DefaultDesktops() []Desktop {
	return []Desktop{{Name: "local", Host: LocalHost}}
}
