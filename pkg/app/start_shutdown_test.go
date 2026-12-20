package app

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/project"
)

// Full-path integration: `gbot stop`'s endpoint against a real boot. The
// POST must answer 202 + ack FIRST, then drive the same SIGTERM exit chain
// a signal would — pidCleanup included, so the PID file the CLI polls is
// gone by the time the exit seam fires.
func TestAdminShutdownEndpoint_TriggersGracefulExit(t *testing.T) {
	t.Setenv("HOME", pinHome(t, pinSettings))
	t.Setenv("GBOT_PPROF_ADDR", "off")
	t.Setenv("GBOT_SUPERVISED", "")
	t.Setenv("GBOT_RESTART_WAIT", "")
	port := freeTCPPort(t)
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:"+port)
	startInTempProject(t)

	handedOver.Store(false)
	steppedDown.Store(false)
	var exits, exitCode atomic.Int32
	onExit(t, func(code int) {
		exitCode.Store(int32(code))
		exits.Add(1)
	})

	inst, err := Start(Options{NoTUI: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	base := "http://127.0.0.1:" + port
	resp, err := http.Post(base+"/api/admin/shutdown", "application/json", nil)
	if err != nil {
		t.Fatalf("POST shutdown: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", resp.StatusCode)
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if body.Status != "shutting_down" {
		t.Errorf("ack status = %q, want shutting_down", body.Status)
	}

	deadline := time.Now().Add(5 * time.Second) // REAL-TIME: bounded poll — the exit has no channel to select on
	for exits.Load() == 0 {                     // REAL-TIME: bounded wait for the exit seam
		if time.Now().After(deadline) { // REAL-TIME
			t.Fatal("the shutdown endpoint never reached the exit seam")
		}
		time.Sleep(5 * time.Millisecond) // REAL-TIME
	}
	if code := exitCode.Load(); code != 0 {
		t.Errorf("exit code = %d, want 0 (the graceful exit chain, not a crash)", code)
	}
	// pidCleanup must have run: the PID file is the observable `gbot stop`
	// polls to declare the daemon released.
	if _, err := os.Stat(project.PIDFile(inst.ProjectDir)); !os.IsNotExist(err) {
		t.Errorf("PID file still present after the exit — pidCleanup skipped, `gbot stop` would report the daemon wedged")
	}
	shutdownInstance(t, inst)
}

// The restart-wait successor wiring at the Start level: a predecessor that
// NEVER lets go must (a) skip the preflight probe — a probe bind would fail
// instantly against the mid-teardown holder — and (b) take the retrying
// listen branch, failing only after the full restartWaitTotal window with
// the wrapped bind error. An early failure proves either wiring regressed.
// The gates read Start's entry capture of this seam, not a fresh env read:
// the capture lands before acquirePID clears the marker, which is exactly
// the platform state the real Windows successor runs in (marker set at
// capture time). The Linux upgrader is always non-nil, so it is stubbed
// nil to keep the listen switch on the restart-wait branch.
func TestStart_RestartWaitRetriesBind(t *testing.T) {
	t.Setenv("HOME", minimalHome(t))
	t.Setenv("GBOT_PPROF_ADDR", "off")
	t.Setenv("GBOT_SUPERVISED", "")
	port := freeTCPPort(t)
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:"+port)
	startInTempProject(t)

	oldTotal, oldStep := restartWaitTotal, pidWaitStep
	restartWaitTotal, pidWaitStep = 3*time.Second, 20*time.Millisecond
	t.Cleanup(func() { restartWaitTotal, pidWaitStep = oldTotal, oldStep })
	prevMode := restartWaitModeFn
	restartWaitModeFn = func() bool { return true }
	t.Cleanup(func() { restartWaitModeFn = prevMode })
	prevUpg := newUpgraderFn
	newUpgraderFn = func() Upgrader { return nil }
	t.Cleanup(func() { newUpgraderFn = prevUpg })

	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatalf("hold port: %v", err)
	}
	defer ln.Close()

	begin := time.Now() // REAL-TIME: the retry window is wall-clock
	_, sErr := Start(Options{NoTUI: true})
	elapsed := time.Since(begin) // REAL-TIME: probe failures return before the window closes
	if sErr == nil {
		t.Fatal("Start succeeded while the predecessor held the port forever, want the bind error after the window")
	}
	if !strings.Contains(sErr.Error(), "ws server") {
		t.Errorf("err = %v, want the ws server wrap", sErr)
	}
	if elapsed < restartWaitTotal {
		t.Errorf("Start failed after %v, want the full %v window (an early failure means the preflight probe ran or the bind retry was skipped)", elapsed, restartWaitTotal)
	}
}

// The served admin state carries the boot wiring's process identity: the
// payload's pid must be THIS process (a cleared PID field in the
// RegisterAdminRoutes literal lands here). Upgradable is deliberately NOT
// asserted: it depends on the boot's tableflip upgrader, and repeated
// tableflip.New calls fail within one suite process
// (one-upgrader-per-process), so the flag is suite-order dependent.
func TestStart_AdminStateGETSurfacesWiring(t *testing.T) {
	t.Setenv("HOME", pinHome(t, pinSettings))
	t.Setenv("GBOT_PPROF_ADDR", "off")
	t.Setenv("GBOT_SUPERVISED", "")
	t.Setenv("GBOT_RESTART_WAIT", "")
	port := freeTCPPort(t)
	t.Setenv("GBOT_WS_ADDR", "127.0.0.1:"+port)
	startInTempProject(t)

	handedOver.Store(false)
	steppedDown.Store(false)
	t.Cleanup(func() { handedOver.Store(false); steppedDown.Store(false) })

	inst, err := Start(Options{NoTUI: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer shutdownInstance(t, inst)

	resp, err := http.Get("http://127.0.0.1:" + port + "/api/admin/restart")
	if err != nil {
		t.Fatalf("GET admin state: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body struct {
		Pid   int    `json:"pid"`
		Phase string `json:"phase"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Pid != os.Getpid() {
		t.Errorf("pid = %d, want %d (the payload must name the serving process)", body.Pid, os.Getpid())
	}
}
