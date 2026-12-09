package router

// desktop.go holds the desktop identity that survived the config-store
// retirement: the in-process sentinel and the default list are consumed by
// the router's dispatch, so they live beside their only user.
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

// DefaultDesktops is the desktop list: the machine's own desktop.
func DefaultDesktops() []Desktop {
	return []Desktop{{Name: "local", Host: LocalHost}}
}
