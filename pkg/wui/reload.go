package wui

import (
	"context"
	"net/http"
	"time"

	"github.com/liuy/gbot/pkg/reload"
)

// reloadRouteTimeout caps one reload request: the MCP reconcile may wait out
// the full drain window (10s per server group) plus reconnects.
const reloadRouteTimeout = 120 * time.Second

// RegisterReloadRoute mounts POST /api/settings/reload — triggers the
// daemon-side config reload and answers with the full per-file report.
// Always 200: the report's Applied flag carries the outcome (abort is a
// result, not a transport failure). 120s cap covers the MCP drain window.
func RegisterReloadRoute(mux *http.ServeMux, reloadFn func(ctx context.Context) *reload.Report) {
	mux.HandleFunc("POST /api/settings/reload", func(w http.ResponseWriter, r *http.Request) {
		if reloadFn == nil {
			// Defensive: never nil in practice (Start always wires the
			// orchestrator), but a nil fn would panic below.
			errorJSON(w, http.StatusServiceUnavailable, "reload not available")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), reloadRouteTimeout)
		defer cancel()
		report := reloadFn(ctx)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, report)
	})
}

// ReloadSources is the tracker seam the lazy status routes read.
type ReloadSources interface {
	Status() reload.Status
	Content(id string) (reload.SourceContent, bool)
}

// RegisterReloadStatusRoutes mounts the lazy reload-status surface:
//
//   - GET /api/reload/status          — per-source synced/stale/builtin/missing vs the load snapshot
//   - GET /api/reload/content?id=<id> — read-only content of ONE whitelisted source
//
// Both are cheap stat/read calls the wui fires on settings open, row expand
// and after a reload; no watcher exists behind them. Content never accepts a
// path: an id outside the enum is a 400 before any filesystem call.
func RegisterReloadStatusRoutes(mux *http.ServeMux, src ReloadSources) {
	mux.HandleFunc("GET /api/reload/status", func(w http.ResponseWriter, r *http.Request) {
		if src == nil {
			errorJSON(w, http.StatusServiceUnavailable, "reload status not available")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, src.Status())
	})
	mux.HandleFunc("GET /api/reload/content", func(w http.ResponseWriter, r *http.Request) {
		if src == nil {
			errorJSON(w, http.StatusServiceUnavailable, "reload status not available")
			return
		}
		c, ok := src.Content(r.URL.Query().Get("id"))
		if !ok {
			errorJSON(w, http.StatusBadRequest, "unknown source id")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, c)
	})
}
