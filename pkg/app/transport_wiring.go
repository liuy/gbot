package app

import (
	"log/slog"

	"github.com/liuy/gbot/pkg/plugins"
	"github.com/liuy/gbot/pkg/transport"
)

// wireTransport loads every plugin's protocol module into the daemon's
// embedded JS host and registers it with the transport hub. The hub is cheap
// when no plugin declares a protocol, so it always exists. Failures degrade
// per-plugin (logged, skipped) — the daemon and its regular tools run on.
// The registry comes back rather than a runner slice so the reload path can
// close and reboot individual runners as plugins are disabled and re-enabled.
func wireTransport(loaded *plugins.LoadedPlugins) (*transport.Hub, *plugins.ProtocolRegistry) {
	hub := transport.New()
	reg := plugins.NewProtocolRegistry(hub)
	if loaded == nil {
		return hub, reg
	}
	for _, mod := range loaded.Protocols {
		if _, err := reg.Boot(mod); err != nil {
			slog.Warn("main: protocol module failed, plugin live view disabled", "error", err)
			continue
		}
	}
	return hub, reg
}
