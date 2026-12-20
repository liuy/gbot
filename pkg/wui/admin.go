package wui

import (
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// AdminVersion is the build identity reported by the admin restart endpoint:
// one "version · commit" string — nothing downstream (tableflip re-execs
// whatever binary is on disk) consumes the parts separately, so the wire
// stays as single-field as the display.
type AdminVersion struct {
	Build string `json:"build"`
}

// BusyItem is one unit of activity a restart would interrupt.
type BusyItem struct {
	Kind     string `json:"kind"`   // "query" | "job"
	Engine   string `json:"engine"` // display name
	EngineID string `json:"engineId"`
	Session  string `json:"session,omitempty"` // active session title
	Detail   string `json:"detail,omitempty"`  // in-flight prompt excerpt or job command
}

// BusyReport is the restart gate's answer: what is running right now.
type BusyReport struct {
	Busy  bool       `json:"busy"`
	Items []BusyItem `json:"items"`
}

// RestartOutcome is what RequestRestart decided for a restart trigger.
type RestartOutcome int

const (
	RestartStarted     RestartOutcome = iota // upgrade kicked off
	RestartBusy                              // refused: activity in flight
	RestartUnsupported                       // no upgrader (Windows)
)

// RequestRestart is the single busy-gated entry for triggering a binary
// upgrade, shared by POST /api/admin/restart and the daemon's SIGUSR2
// handler — the signal must not be an ungated bypass around the busy
// check. Busy → the report is returned for the caller to surface (409
// body / log line) and no upgrade starts; idle → upgrade() is launched
// in a goroutine (tableflip's Upgrade blocks until the child is ready
// or fails, so callers must not wait on it; its error is logged here);
// upgrade == nil → RestartUnsupported.
func RequestRestart(busy func() BusyReport, upgrade func() error) (RestartOutcome, BusyReport) {
	return RequestRestartNotify(busy, upgrade, nil)
}

// RequestRestartNotify is RequestRestart with an outcome callback: onDone
// receives the upgrade's result (nil = the handover started and this process
// is stepping down). The admin route records it so a failed attempt — which
// leaves this process serving, with no 1012 for the page to learn from — is
// still observable through GET /api/admin/restart.
func RequestRestartNotify(busy func() BusyReport, upgrade func() error, onDone func(error)) (RestartOutcome, BusyReport) {
	report := busy()
	if report.Busy {
		return RestartBusy, report
	}
	if upgrade == nil {
		return RestartUnsupported, report
	}
	go func() {
		err := upgrade()
		if err != nil {
			slog.Warn("upgrade: failed", "error", err)
		}
		if onDone != nil {
			onDone(err)
		}
	}()
	return RestartStarted, report
}

// AdminDeps wires the admin restart endpoints without importing pkg/app.
type AdminDeps struct {
	Probe   func() BusyReport // never nil; GET display
	Upgrade func() error      // raw tableflip trigger; nil = unsupported
	// UnsupportedCode is a stable CODE naming why Upgrade is nil;
	// UnsupportedMessage is the human sentence for CLI consumers. The GET
	// payload and 501 body carry the code for frontend i18n mapping.
	// Empty code = plain platform gap.
	UnsupportedCode    string
	UnsupportedMessage string
	Version            AdminVersion
	// PID identifies THIS process in the GET payload: the supervising app
	// polls the endpoint during a restart overlap and treats a pid change
	// as "the replacement is serving" (SO_REUSEPORT routes accepts to
	// either process during the handover).
	PID int
	// Stepdown, when non-nil, releases the single-instance PID lock for an
	// imminent app-spawned replacement while this process keeps serving
	// until TERM. Returns busy=true → the endpoint answers 409 and the
	// lock stays held. Nil → 501 (nothing supervises this daemon).
	Stepdown func() (busy bool, report BusyReport)
	// Shutdown, when non-nil, triggers the daemon's SIGTERM exit chain
	// (POST /api/admin/shutdown — `gbot stop`). Nil → 501 (this daemon has
	// no shutdown trigger — TUI mode).
	Shutdown func()
}

// Refusal codes for AdminDeps.UnsupportedCode — contract with the wui
// frontend's i18n mapping (web/ui/src/upgrade_mode.ts).
const RefusalTUIMode = "tui_mode"

// adminStatePayload is the GET /api/admin/restart body: busy state +
// activity list + whether this platform can upgrade + build identity +
// the serving process's PID (restart-overlap probe). AdminVersion stays
// embedded so "build" remains a top-level field (WUI + app parse it).
type adminStatePayload struct {
	BusyReport
	Upgradable bool   `json:"upgradable"`
	Reason     string `json:"reason,omitempty"`
	Pid        int    `json:"pid"`
	// Phase is this process's latest restart attempt: "" none, "upgrading"
	// in flight, "failed" with LastError. A failed handover leaves this
	// process serving — no 1012 ever reaches the page — so the poll is the
	// only way the wui learns the outcome.
	Phase     string `json:"phase"`
	LastError string `json:"lastError,omitempty"`
	AdminVersion
}

// upgradePhase is the in-memory record behind the GET payload's Phase /
// LastError. The process that fails is the process that keeps serving, so
// the record always describes the right attempt; check-and-set runs under
// one lock so two near-simultaneous triggers cannot both launch.
type upgradePhase struct {
	mu     sync.Mutex
	phase  string
	lastEr string
}

// restartRecord is process-wide: the admin route and the SIGUSR2 path drive
// the same attempt, and the GET payload reports whichever fired.
var restartRecord upgradePhase

// begin marks an attempt in flight unless one already is. It returns the
// record to restore when the gate then refuses to start anything.
func (u *upgradePhase) begin() (started bool, prevPhase, prevErr string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.phase == "upgrading" {
		return false, "", ""
	}
	prevPhase, prevErr = u.phase, u.lastEr
	u.phase, u.lastEr = "upgrading", ""
	return true, prevPhase, prevErr
}

func (u *upgradePhase) set(phase, lastErr string) {
	u.mu.Lock()
	u.phase, u.lastEr = phase, lastErr
	u.mu.Unlock()
}

// outcome records how the launched attempt ended: a failure keeps this
// process serving and is what the wui poll reports; success means the
// replacement takes over and this process exits.
func (u *upgradePhase) outcome(err error) {
	if err != nil {
		u.set("failed", err.Error())
		return
	}
	u.set("", "")
}

func (u *upgradePhase) get() (string, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.phase, u.lastEr
}

// LaunchRestart is the single launch path behind POST /api/admin/restart
// and SIGUSR2. joined reports that an attempt was already in flight and
// nothing was launched — launching again would only draw tableflip's
// "upgrade in progress" and mislabel the LIVE attempt as failed.
func LaunchRestart(busy func() BusyReport, upgrade func() error) (outcome RestartOutcome, report BusyReport, joined bool) {
	started, prevPhase, prevErr := restartRecord.begin()
	if !started {
		return RestartStarted, BusyReport{}, true
	}
	outcome, report = RequestRestartNotify(busy, upgrade, restartRecord.outcome)
	if outcome != RestartStarted {
		restartRecord.set(prevPhase, prevErr)
	}
	return outcome, report, false
}

// shutdownAckDelay separates the flushed 202 from the shutdown call: lets
// the response reach the loopback client before os.Exit tears the socket
// down. Var (not const) so tests can widen it.
var shutdownAckDelay = 100 * time.Millisecond

// shutdownAck is the POST /api/admin/shutdown body: the stop acknowledgement
// plus the busy report — busy jobs are reported, never block (stop means
// stop). BusyReport stays embedded so busy/items surface at top level.
type shutdownAck struct {
	Status string `json:"status"`
	BusyReport
}

// RegisterAdminRoutes mounts:
//
//	GET  /api/admin/restart — current busy state + activity list + build identity
//	POST /api/admin/restart — maps RequestRestart outcomes: Busy → 409 +
//	     BusyReport, Unsupported → 501, Started → 202
//	POST /api/admin/stepdown — supervised lock release: Busy → 409 +
//	     BusyReport, Released → 200, no supervisor → 501
//	POST /api/admin/shutdown — triggers the SIGTERM exit chain: 202 +
//	     shutdownAck (busy jobs reported, never block), no trigger → 501
//
// The gating decision lives in RequestRestart alone — the handler (like
// the signal path) only maps outcomes to transport.
func RegisterAdminRoutes(mux *http.ServeMux, deps AdminDeps) {
	mux.HandleFunc("GET /api/admin/restart", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ph, lastErr := restartRecord.get()
		writeJSON(w, http.StatusOK, adminStatePayload{
			BusyReport:   deps.Probe(),
			Upgradable:   deps.Upgrade != nil,
			Reason:       deps.UnsupportedCode,
			Pid:          deps.PID,
			Phase:        ph,
			LastError:    lastErr,
			AdminVersion: deps.Version,
		})
	})
	mux.HandleFunc("POST /api/admin/stepdown", func(w http.ResponseWriter, r *http.Request) {
		if deps.Stepdown == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]string{
				"error": "stepdown not supported: no supervisor owns this daemon",
			})
			return
		}
		busy, report := deps.Stepdown()
		if busy {
			writeJSON(w, http.StatusConflict, report)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "stepped_down"})
	})
	mux.HandleFunc("POST /api/admin/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if deps.Shutdown == nil {
			errorJSON(w, http.StatusNotImplemented, "shutdown not supported: this daemon has no shutdown trigger")
			return
		}
		report := deps.Probe() // stop means stop: busy jobs are reported, never block (deliberate contrast to restart's 409)
		writeJSON(w, http.StatusAccepted, shutdownAck{Status: "shutting_down", BusyReport: report})
		// Small bodies sit in the server's 2KB buffer until the handler
		// returns — past os.Exit there is no return. The explicit flush puts
		// the 202 on the wire while this goroutine is still alive.
		_ = http.NewResponseController(w).Flush()
		time.Sleep(shutdownAckDelay)
		deps.Shutdown()
	})
	mux.HandleFunc("POST /api/admin/restart", func(w http.ResponseWriter, r *http.Request) {
		// A joined in-flight attempt reports RestartStarted like a fresh one —
		// the same 202 is the right answer for both.
		outcome, report, _ := LaunchRestart(deps.Probe, deps.Upgrade)
		switch outcome {
		case RestartBusy:
			writeJSON(w, http.StatusConflict, report)
		case RestartUnsupported:
			msg := deps.UnsupportedMessage
			if msg == "" {
				msg = "restart not supported on this platform"
			}
			// errorJSON's envelope is {"error": msg}; the code rides a
			// dedicated field so the wui can localize known refusals.
			writeJSON(w, http.StatusNotImplemented, map[string]string{
				"error":  msg,
				"reason": deps.UnsupportedCode,
			})
		case RestartStarted:
			writeJSON(w, http.StatusAccepted, map[string]string{"status": "upgrading"})
		}
	})
}
