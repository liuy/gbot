package wui

import (
	"errors"
	"net/http"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/liuy/gbot/pkg/plugins"
)

// The apps connector's on-demand install surface:
//
//	GET  /api/plugins/apps/runtimes         → {connector:{installed,version}, install:{running,phase,progress,error}}
//	POST /api/plugins/apps/runtimes/install → 202 {ok:true}; 409 running/installed; 404 no apps connector
//
// Progress is daemon-owned state the page polls (no push channel): a page
// reload mid-install re-attaches via GET, and the download keeps running
// whether or not any tab is watching.

// appsRuntime is the singleton installer once a flow starts; nil means
// "never started this daemon run", and GET then answers purely from disk —
// which also makes a daemon restart mid-install read as "not running".
var (
	appsRuntimeMu sync.Mutex
	appsRuntime   *plugins.RuntimeInstaller
)

// newAppsRuntimeInstaller is the seam route tests use to point the installer
// at fixture URLs and temp dirs.
var newAppsRuntimeInstaller = func(bin *plugins.ServiceBinary) (*plugins.RuntimeInstaller, error) {
	return plugins.NewRuntimeInstaller(
		plugins.InstallSpec{Goos: runtime.GOOS, Goarch: runtime.GOARCH, OC: bin},
		// Bin is derived from ServiceBinary.Path so the installer and the
		// reconcile lookup can never drift; Cache is the packaging script's
		// cache dir, so a connector fetched for packaging is reused.
		plugins.RuntimeDirs{
			Bin:   filepath.Dir(bin.Path(runtime.GOOS)),
			Cache: filepath.Join(plugins.CacheDir(), "package"),
		},
	), nil
}

// appsOCBinary resolves the apps manifest's connector declaration. Discovery
// includes hand-disabled plugins (only the loaders skip them), so the install
// button stays functional for a disabled apps plugin — installing is exactly
// what re-enabling it is for.
func appsOCBinary() *plugins.ServiceBinary {
	list, err := discoverPluginsFn()
	if err != nil {
		return nil
	}
	for _, p := range list {
		if p.Name != "apps" || p.Manifest == nil || p.Manifest.Services == nil {
			continue
		}
		if svc := p.Manifest.Services["oc"]; svc != nil && svc.Binary != nil {
			return svc.Binary
		}
	}
	return nil
}

func appsRuntimeSnapshot() plugins.RuntimeSnapshot {
	appsRuntimeMu.Lock()
	in := appsRuntime
	appsRuntimeMu.Unlock()
	if in != nil {
		return in.Status()
	}
	bin := appsOCBinary()
	if bin == nil {
		return plugins.RuntimeSnapshot{}
	}
	ephemeral, err := newAppsRuntimeInstaller(bin)
	if err != nil {
		return plugins.RuntimeSnapshot{}
	}
	return ephemeral.SnapshotFromDisk()
}

func serveAppsRuntime(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, appsRuntimeSnapshot())
}

func serveAppsRuntimeInstall(w http.ResponseWriter, r *http.Request) {
	bin := appsOCBinary()
	if bin == nil {
		errorJSON(w, http.StatusNotFound, "apps plugin not found")
		return
	}
	appsRuntimeMu.Lock()
	defer appsRuntimeMu.Unlock()
	in := appsRuntime
	if in == nil {
		created, err := newAppsRuntimeInstaller(bin)
		if err != nil {
			errorJSON(w, http.StatusInternalServerError, "installer: "+err.Error())
			return
		}
		in = created
	}
	if err := in.Start(); err != nil {
		switch {
		case errors.Is(err, plugins.ErrInstallRunning):
			errorJSON(w, http.StatusConflict, "install already running")
		case errors.Is(err, plugins.ErrConnectorInstalled):
			errorJSON(w, http.StatusConflict, "connector already installed")
		default:
			errorJSON(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	appsRuntime = in
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}
