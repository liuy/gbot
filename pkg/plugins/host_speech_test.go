//go:build !windows && !darwin

// The real plugins/speech/protocol.js and the real service Manager through
// the full chain: the Manager spawns the fake `speech` binary (compiled from
// testdata/fakespeech: real HTTP /health for the probe, the real 0.20.0 log
// shapes for the Monitor parser) from the args file the config route would
// have written, the module mirrors host.serviceState into serveState frames
// and parses host.serviceLogTail into request rows, and the daemon's
// teardown kills the serve's whole group. A fake `speech` shell script (the
// pre-Manager design) cannot serve HTTP, which is why this is a compiled
// helper. The goja faces of host.dataDir / host.bin / host.procRSS are
// asserted here rather than in host_paths_test.go because this file already
// carries the build tag that loadWith needs.

package plugins

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// speechFixtureManifest is the shipped plugins/speech/plugin.json shape.
const speechFixtureManifest = `{
  "name":"speech","version":"0.1.0",
  "services":{
    "speech":{
      "binary":{"name":"speech","version":"0.20.0"},
      "argsFile":true,
      "health":"/health",
      "keepData":true,
      "env":{"SPEECH_MODEL_DIR":"${GBOT_PLUGIN_DATA}/models"}
    }
  }
}`

var (
	fakeSpeechOnce sync.Once
	fakeSpeechPath string
	fakeSpeechErr  error
)

// buildFakeSpeech compiles the fakespeech test double once per process. A
// real separate binary — never the test binary re-executed — so a
// misconfigured spawn can never end up running the whole suite recursively.
func buildFakeSpeech(t *testing.T) string {
	t.Helper()
	fakeSpeechOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fakespeech-build-*")
		if err != nil {
			fakeSpeechErr = err
			return
		}
		path := filepath.Join(dir, exeName("fake-speech", runtime.GOOS))
		cmd := exec.Command("go", "build", "-o", path, "./testdata/fakespeech")
		cmd.Env = os.Environ()
		if goBuildCache != "" {
			cmd.Env = append(cmd.Env, "GOCACHE="+goBuildCache)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeSpeechErr = fmt.Errorf("go build fakespeech: %v\n%s", err, out)
			_ = os.RemoveAll(dir)
			return
		}
		fakeSpeechPath = path
	})
	if fakeSpeechErr != nil {
		t.Fatalf("build fakespeech: %v", fakeSpeechErr)
	}
	return fakeSpeechPath
}

// setupSpeechManager stages the fake binary at ~/.gbot/bin/speech, loads the
// speech manifest as pieces and builds the Manager over a HOME-pinned data
// root. HOME stays pinned: host.bin and the binary lookup both resolve
// inside the test.
func setupSpeechManager(t *testing.T) (*Manager, *PluginPieces, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setTimer(t, &serviceHealthPoll, 50*time.Millisecond)
	setTimer(t, &serviceStopGrace, time.Second)
	setTimer(t, &serviceStartTimeout, 30*time.Second)

	binDir := filepath.Join(home, ".gbot", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(binDir, "speech")
	src := buildFakeSpeech(t)
	if err := os.Link(src, bin); err != nil {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	writePluginFixture(t, pluginsDir, "speech", map[string]string{
		"plugin.json": speechFixtureManifest,
	})
	pieces, err := LoadPluginPieces(pluginsDir)
	if err != nil {
		t.Fatalf("LoadPluginPieces: %v", err)
	}
	if len(pieces) != 1 || pieces[0].Name != "speech" {
		t.Fatalf("pieces = %v, want exactly [speech]", pieceNames(pieces))
	}

	mgr := NewServiceManager(newFakeRunner(), ManagerOpts{DataDir: filepath.Join(home, ".gbot", "plugins", "data")})
	t.Cleanup(mgr.Close)
	// The fake writes its pid/port/argv witness beside its staged binary.
	return mgr, pieces[0], filepath.Join(binDir, "state.json")
}

// writeSpeechArgs writes the args file the way the wui config route does:
// one arg per line in the plugin data dir.
func writeSpeechArgs(t *testing.T, mgr *Manager, args ...string) {
	t.Helper()
	dir := mgr.dataDir("speech")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ServiceArgsFileName), []byte(strings.Join(args, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// speechState reads the fake serve's {pid, port, argv} witness file.
func speechState(t *testing.T, statePath string) (pid, port int, argv []string) {
	t.Helper()
	data, err := os.ReadFile(statePath)
	if err != nil {
		return 0, 0, nil
	}
	var st struct {
		Pid  int      `json:"pid"`
		Port int      `json:"port"`
		Argv []string `json:"argv"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("parse %s: %v", statePath, err)
	}
	return st.Pid, st.Port, st.Argv
}

func speechMod(cfg map[string]any) ProtocolModule {
	root := filepath.Join("..", "..", "plugins", "speech")
	return ProtocolModule{Plugin: "speech", RootPath: root, Path: filepath.Join(root, "protocol.js"), Config: cfg}
}

// loadSpeechModule boots the real protocol.js wired to the Manager: the
// host.serviceState / host.serviceLogTail lookups go to mgr, and every
// Manager state change reaches the module as the daemon's service frame.
func loadSpeechModule(t *testing.T, mgr *Manager, cfg map[string]any) *hostEnv {
	t.Helper()
	e := loadMod(t, speechMod(cfg))
	e.runner.SetServiceStateFn(mgr.State)
	e.runner.SetServiceLogTailFn(mgr.ServiceLogTail)
	mgr.OnState(func(plugin string, st ServiceState) {
		st.Env = nil
		frame, err := json.Marshal(map[string]any{"type": "service", "service": st})
		if err != nil {
			t.Errorf("service frame encode: %v", err)
			return
		}
		e.runner.Notify(string(frame))
	})
	return e
}

// waitFrame polls the sink until a frame parses as a JSON object matching
// pred; every frame the module emits carries a type, so unknown types are
// just skipped, not fatal (the serveState/status/state frames interleave
// freely and their timestamps are never pinned).
func waitFrame(t *testing.T, e *hostEnv, pred func(map[string]any) bool, what string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second) // REAL-TIME: real script startup behind a spawn
	for time.Now().Before(deadline) {           // REAL-TIME
		for _, p := range e.payloads() {
			var m map[string]any
			if err := json.Unmarshal([]byte(p), &m); err != nil {
				continue
			}
			if pred(m) {
				return m
			}
		}
		time.Sleep(10 * time.Millisecond) // REAL-TIME
	}
	t.Fatalf("no frame %s, frames = %q", what, e.payloads())
	return nil
}

func isFrame(typ string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["type"] == typ }
}

func serveOf(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	s, ok := m["serve"].(map[string]any)
	if !ok {
		t.Fatalf("frame %v carries no serve object", m)
	}
	return s
}

// The goja faces the host API adds — asserted through a tiny module because
// these are host-level behaviors, not speech's.
func TestSpeechHostAPIFaces(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".gbot", "bin", "speech")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ key, js, want string }{
		{"dataDir", `host.dataDir`, "ok:" + PluginDataDir("plug")},
		{"bin", `host.bin('speech')`, "ok:" + bin},
		{"bin-missing", `host.bin('nosuch-bin-xyz')`, "ok:null"},
		{"bin-sep", `host.bin('a/b')`, `throw:bin: name must be a single path segment, got "a/b"`},
		{"bin-empty", `host.bin('')`, `throw:bin: name must be a single path segment, got ""`},
		{"bin-dot", `host.bin('.')`, `throw:bin: name must be a single path segment, got "."`},
		{"bin-dotdot", `host.bin('..')`, `throw:bin: name must be a single path segment, got ".."`},
		{"bin-number", `host.bin(42)`, "throw:bin: name must be a string, got number"},
		// A kernel thread (kthreadd, pid 2): status readable, no VmRSS line.
		{"rss-kthread", `host.procRSS(2)`, "ok:null"},
		{"rss-dead", `host.procRSS(99999999)`, "ok:null"},
		// The int32 ceiling itself is a pid the kernel never assigns: it
		// passes validation and reads as dead, one past it throws.
		{"rss-maxint", `host.procRSS(2147483647)`, "ok:null"},
		{"rss-zero", `host.procRSS(0)`, "throw:procRSS: pid must be a positive integer, got 0"},
		{"rss-negative", `host.procRSS(-3)`, "throw:procRSS: pid must be a positive integer, got -3"},
		{"rss-fractional", `host.procRSS(1.5)`, "throw:procRSS: pid must be a positive integer, got 1.5"},
		{"rss-string", `host.procRSS('1')`, "throw:procRSS: pid must be a positive integer, got string"},
		{"rss-huge", `host.procRSS(1e12)`, "throw:procRSS: pid must be a positive integer, got 1e+12"},
		// One past the int32 ceiling: %g formats it, so the want is built by
		// the same formatting the panic uses.
		{"rss-over-max", `host.procRSS(2147483648)`, "throw:procRSS: pid must be a positive integer, got " + fmt.Sprintf("%g", 2147483648.0)},
		// serviceLogTail's own face: unwired reads null, and the offset type
		// is the module's contract.
		{"tail-unwired", `host.serviceLogTail('speech', 0)`, "ok:null"},
		{"tail-frac", `host.serviceLogTail('speech', 1.5)`, "throw:serviceLogTail: offset must be a non-negative integer, got 1.5"},
		{"tail-neg", `host.serviceLogTail('speech', -1)`, "throw:serviceLogTail: offset must be a non-negative integer, got -1"},
		{"tail-string", `host.serviceLogTail('speech', '0')`, "throw:serviceLogTail: offset must be a non-negative integer, got string"},
		// setenv's face: both arguments required, an empty name rejected,
		// a value kept, an empty value unsetting. The probe variable is
		// checked against os.Getenv right after its case below, so the
		// assertions cover the daemon's real environment, not the VM's.
		{"setenv-noargs", `host.setenv()`, "throw:setenv: (name, value) are both required"},
		{"setenv-onearg", `host.setenv('GBOT_SETENV_PROBE')`, "throw:setenv: (name, value) are both required"},
		{"setenv-undef-name", `host.setenv(undefined, 'v')`, "throw:setenv: (name, value) are both required"},
		// The trailing value makes a shifted argument index visible: a
		// variant that reads past the undefined argument would run on.
		{"setenv-undef-value", `host.setenv('GBOT_SETENV_PROBE', undefined, 'tail')`, "throw:setenv: (name, value) are both required"},
		{"setenv-empty-name", `host.setenv('', 'v')`, `throw:setenv: name must be non-empty`},
		{"setenv-set", `host.setenv('GBOT_SETENV_PROBE', 'kept')`, "ok:undefined"},
		{"setenv-unset", `host.setenv('GBOT_SETENV_PROBE', '')`, "ok:undefined"},
		// A third argument is ignored: the guard reads exactly the first
		// two, so a variant that shifts its index turns this into a throw.
		{"setenv-three-args", `host.setenv('GBOT_SETENV_PROBE', 'kept', 'extra')`, "ok:undefined"},
	}
	var sb strings.Builder
	sb.WriteString(`
var ch = host.channel()
var EXPR = {}
ch.onMessage(function (m) {
  var fn = EXPR[m]
  if (!fn) return
  try { ch.send('ok:' + String(fn())) } catch (e) { ch.send('throw:' + e.message) }
})
`)
	for _, tc := range cases {
		fmt.Fprintf(&sb, "EXPR[%q] = function () { return %s }\n", tc.key, tc.js)
	}
	// The self rss and pid 1's are live numbers, so they are pinned as
	// numbers, not as strings.
	fmt.Fprintf(&sb, "EXPR[%q] = function () { return host.setenv('a=b', 'v') }\n", "setenv-eq-name")
	fmt.Fprintf(&sb, "EXPR[%q] = function () { return host.procRSS(%d) }\n", "rss-self", os.Getpid())
	fmt.Fprintf(&sb, "EXPR[%q] = function () { return host.procRSS(1) }\n", "rss-one")
	e := loadWith(t, sb.String())
	for i, tc := range cases {
		e.send(tc.key)
		e.wantNth(t, i+1, tc.want)
		if tc.key == "setenv-set" {
			if v := os.Getenv("GBOT_SETENV_PROBE"); v != "kept" {
				t.Fatalf("setenv left the daemon env at %q, want kept", v)
			}
		}
		if tc.key == "setenv-unset" {
			if v := os.Getenv("GBOT_SETENV_PROBE"); v != "" {
				t.Fatalf("the empty value left %q behind: it must unset", v)
			}
		}
	}
	e.send("rss-self")
	e.send("rss-one")
	frames := e.sink.waitFrames(len(cases)+2, 3*time.Second)
	if len(frames) != len(cases)+2 {
		t.Fatalf("frames = %q, want %d", frames, len(cases)+2)
	}
	for i, name := range []string{"rss-self", "rss-one"} {
		last := frames[len(cases)+i]
		if len(last) < 1 || last[0] != e.id || !strings.HasPrefix(last[1:], "ok:") {
			t.Fatalf("%s reply = %q, want the ok envelope", name, last)
		}
		rss, err := strconv.Atoi(strings.TrimPrefix(last[1:], "ok:"))
		if err != nil || rss <= 0 {
			t.Fatalf("%s = %q, want a positive byte count", name, last)
		}
	}
	// A name the OS rejects throws with the system's own words, which are
	// platform-specific; only the prefix is the pin.
	e.send("setenv-eq-name")
	errFrames := e.sink.waitFrames(len(cases)+3, 3*time.Second)
	errLast := errFrames[len(errFrames)-1]
	if len(errLast) < 2 || !strings.HasPrefix(errLast[1:], "throw:setenv: ") {
		t.Fatalf("setenv('a=b', ...) reply = %q, want a throw:setenv: prefix", errLast)
	}
}

// A HOME that cannot be resolved answers null, not a throw: "no home" is a
// state the module can branch on, not a module bug. The test also lays a
// CWD-relative .gbot/bin/speech, so an implementation that fell through to
// a relative path would answer that path instead of null.
func TestSpeechHostBinWithoutHome(t *testing.T) {
	_, _, _ = setupSpeechManager(t)
	e := loadWith(t, `
var ch = host.channel()
ch.onMessage(function(m) { ch.send('ok:' + String(host.bin('speech'))) })
`)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.MkdirAll(filepath.Join(".gbot", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(".gbot", "bin", "speech"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "")
	e.send("x")
	e.want(t, "ok:null")
}

// Cold start: no args file, so the Manager starts nothing and the module's
// init answer carries the stopped serve and the query results.
func TestSpeechColdStart(t *testing.T) {
	mgr, piece, witnessPath := setupSpeechManager(t)
	e := loadSpeechModule(t, mgr, nil)
	if err := mgr.Reconcile(t.Context(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if st, _ := mgr.State("speech", "speech"); st.State != stateStopped {
		t.Fatalf("cold state = %q, want stopped", st.State)
	}
	// No spawn means no witness: the fake writes it only when it runs.
	if _, err := os.Stat(witnessPath); !os.IsNotExist(err) {
		t.Fatalf("a model-less cold start spawned a serve (witness stat err = %v)", err)
	}

	e.send(`{"type":"init"}`)
	st := waitFrame(t, e, isFrame("state"), "state")
	if st["binMissing"] != false {
		t.Errorf("binMissing = %v, want false (setup laid the fake bin)", st["binMissing"])
	}
	cfg, ok := st["config"].(map[string]any)
	if !ok {
		t.Fatalf("state.config = %#v, want an object", st["config"])
	}
	if cfg["host"] != "127.0.0.1" || cfg["port"] != float64(8084) || cfg["backend"] != "auto" || cfg["model"] != nil {
		t.Errorf("default config = %v, want host 127.0.0.1 / port 8084 / backend auto / model null", cfg)
	}
	if got := serveOf(t, st)["phase"]; got != "off" {
		t.Errorf("serve.phase = %v, want off", got)
	}
	devices, _ := st["devices"].([]any)
	if len(devices) != 2 {
		t.Fatalf("devices = %v, want the two the fake reports", devices)
	}
	d0, _ := devices[0].(map[string]any)
	if d0["name"] != "CPU" || d0["kind"] != "cpu" {
		t.Errorf("devices[0] = %v, want the CPU row with its kind", d0)
	}
	models, _ := st["models"].([]any)
	if len(models) != 21 {
		t.Fatalf("models = %d rows, want the 21-row catalog (fake knows 2)", len(models))
	}
	m0, _ := models[0].(map[string]any)
	if m0["name"] != "qwen3-asr-0.6b" || m0["downloaded"] != true || m0["sizeBytes"] != float64(840000000) || m0["quant"] != "Q8_0" {
		t.Errorf("models[0] = %v, want the fetched 0.6b row with size and quant", m0)
	}
	// A catalog row the models JSON does not know stays listed, unknown.
	missing, _ := models[20].(map[string]any)
	if missing["name"] != "drama-3" || missing["downloaded"] != false || missing["sizeBytes"] != nil {
		t.Errorf("models[20] = %v, want drama-3 unfetched with no size", missing)
	}
}

// The fresh-boot incident path: the args file a previous daemon's config
// PUT left behind, and the new daemon's Reconcile must pick it up and spawn
// on its own — no Restart call involved.
func TestSpeechFreshBootWithArgs(t *testing.T) {
	mgr, piece, speechStatePath := setupSpeechManager(t)
	port := reservePort(t)
	writeSpeechArgs(t, mgr, "serve", "--host", "127.0.0.1", "--port", strconv.Itoa(port), "--device", "CPU", "qwen3-asr-0.6b", "silero-vad")
	loadSpeechModule(t, mgr, map[string]any{
		"model": "qwen3-asr-0.6b", "backend": "cpu", "host": "127.0.0.1", "port": float64(port),
	})
	if err := mgr.Reconcile(t.Context(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	waitFor(t, "the fresh boot spawns from the pre-existing args", func() bool {
		st, ok := mgr.State("speech", "speech")
		return ok && st.State == stateReady && st.HostPort == port
	})
	pid, gotPort, argv := speechState(t, speechStatePath)
	if pid <= 0 || gotPort != port {
		t.Fatalf("serve state pid/port = %d/%d, want a live process on %d", pid, gotPort, port)
	}
	if len(argv) != 10 || argv[1] != "serve" || argv[6] != "--device" || argv[8] != "qwen3-asr-0.6b" || argv[9] != "silero-vad" {
		t.Fatalf("argv = %q, want the exact serve invocation", argv)
	}
}

// The hot path: the args file the config route writes is what spawns, the
// Manager's health wait ends ready with the fixed port, the module mirrors
// it into serveState (live rss, unix-sec start), the service log's request
// rows reach the Monitor through the incremental tail reads, a rewritten
// args file plus Restart swaps the process, and a stop leaves nothing
// running.
func TestSpeechHotPath(t *testing.T) {
	mgr, piece, speechStatePath := setupSpeechManager(t)
	port := reservePort(t)
	// The stored config the daemon would load the module with: the card PUT
	// it before the args file existed, so module copy and args file agree.
	e := loadSpeechModule(t, mgr, map[string]any{
		"model": "qwen3-asr-0.6b", "backend": "cpu", "host": "127.0.0.1", "port": float64(port),
	})
	ctx := t.Context()
	if err := mgr.Reconcile(ctx, piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	writeSpeechArgs(t, mgr, "serve", "--host", "127.0.0.1", "--port", strconv.Itoa(port), "--device", "CPU", "qwen3-asr-0.6b", "silero-vad")
	if err := mgr.Restart("speech", "speech"); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	waitFor(t, "the ready state on the args' fixed port", func() bool {
		st, ok := mgr.State("speech", "speech")
		return ok && st.State == stateReady && st.HostPort == port
	})
	pid1, gotPort, argv := speechState(t, speechStatePath)
	if pid1 <= 0 || gotPort != port {
		t.Fatalf("serve state pid/port = %d/%d, want a live process on %d", pid1, gotPort, port)
	}
	if len(argv) != 10 || argv[1] != "serve" || argv[6] != "--device" || argv[8] != "qwen3-asr-0.6b" || argv[9] != "silero-vad" {
		t.Fatalf("argv = %q, want the exact serve invocation", argv)
	}

	// The service frame pushed the ready serveState: the model/device come
	// from the module's config copy. The pushed frame carries no live facts
	// (the Manager's canonical state only) — those are the query path's, and
	// the status poll below is where the card reads them.
	ready := waitFrame(t, e, func(m map[string]any) bool {
		return m["type"] == "serveState" && serveOf(t, m)["phase"] == "ready"
	}, "serveState ready")
	serve := serveOf(t, ready)
	if serve["model"] != "qwen3-asr-0.6b" || serve["device"] != "cpu" {
		t.Errorf("ready serve model/device = %v/%v, want qwen3-asr-0.6b/cpu", serve["model"], serve["device"])
	}

	// The Monitor's first status: the two startup rows are requests, the
	// health GETs are not, and the live rss rides on the status serve view.
	e.send(`{"type":"status"}`)
	st := waitFrame(t, e, isFrame("status"), "status")
	reqs, _ := st["requests"].([]any)
	if len(reqs) < 2 {
		t.Fatalf("requests = %v, want at least the two startup rows", reqs)
	}
	r0, _ := reqs[0].(map[string]any)
	if r0["time"] != "17:01:13" || r0["audioSec"] != 1.09 || r0["tookSec"] != 0.183 || r0["rtf"] != 0.168 {
		t.Errorf("requests[0] = %v, want the regions row (17:01:13 / 1.09 / 0.183 / rtf 0.168)", r0)
	}
	r1, _ := reqs[1].(map[string]any)
	if r1["time"] != "18:49:49" || r1["audioSec"] != 1.0 || r1["tookSec"] != 0.424 || r1["rtf"] != 0.424 {
		t.Errorf("requests[1] = %v, want 18:49:49 / 1.00 / 0.424 / rtf 0.424", r1)
	}
	// The memory metric is gone (GPU-backed weights never showed in RSS).
	if sat := serveOf(t, st)["startedAt"]; sat == nil || sat.(float64) <= 0 || sat.(float64) > float64(time.Now().Unix()) { // REAL-TIME: the unix stamp is only sane against the wall clock
		t.Errorf("status startedAt = %v, want a fresh unix-seconds stamp", sat)
	}
	before := len(reqs)

	// Increment: a fresh row lands per health probe, and the hot-path
	// reconcile probes exactly once — so one reconcile between two status
	// polls must yield exactly one new row (no double-parsing) and keep the
	// same process.
	pidBefore, _, _ := speechState(t, speechStatePath)
	if err := mgr.Reconcile(ctx, piece); err != nil {
		t.Fatalf("hot-path Reconcile: %v", err)
	}
	pidAfter, _, _ := speechState(t, speechStatePath)
	if pidAfter != pidBefore {
		t.Fatalf("hot-path reconcile respawned: %d -> %d", pidBefore, pidAfter)
	}
	e.send(`{"type":"status"}`)
	st2 := waitFrame(t, e, func(m map[string]any) bool {
		return m["type"] == "status" && len(m["requests"].([]any)) == before+1
	}, "the second status")
	if got := len(st2["requests"].([]any)); got != before+1 {
		t.Errorf("requests grew %d -> %d, want exactly one new row (no double-parsing)", before, got)
	}

	// A rewritten args file and a Restart swap the process for one with the
	// new model; the port stays the config's. The config frame is the card's
	// PUT mirror — it is what keeps the module's copy (and so the serveState
	// model/device) in step with the args file.
	writeSpeechArgs(t, mgr, "serve", "--host", "127.0.0.1", "--port", strconv.Itoa(port), "--device", "CPU", "qwen3-asr-1.7b")
	e.send(`{"type":"config","config":{"model":"qwen3-asr-1.7b","backend":"cpu","host":"127.0.0.1","port":` + strconv.Itoa(port) + `}}`)
	if err := mgr.Restart("speech", "speech"); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	waitFor(t, "the replacement serve", func() bool {
		pid2, _, _ := speechState(t, speechStatePath)
		return pid2 > 0 && pid2 != pid1
	})
	waitFor(t, "the old serve to die", func() bool { return !pidAlive(pid1) })
	if _, _, argv2 := speechState(t, speechStatePath); argv2[8] != "qwen3-asr-1.7b" {
		t.Fatalf("replacement argv = %q, want the 1.7b model", argv2)
	}
	waitFrame(t, e, func(m map[string]any) bool {
		return m["type"] == "serveState" && serveOf(t, m)["phase"] == "ready" && serveOf(t, m)["model"] == "qwen3-asr-1.7b"
	}, "the restarted serveState")

	// model null: the config route empties the file and stops the service;
	// nothing runs and the module's view goes off with the Manager's state.
	writeSpeechArgs(t, mgr)
	if err := mgr.StopService("speech", "speech"); err != nil {
		t.Fatalf("StopService: %v", err)
	}
	waitFor(t, "the stop", func() bool { return !pidAlive(pidFrom(t, speechStatePath)) })
	off := waitFrame(t, e, func(m map[string]any) bool {
		return m["type"] == "serveState" && serveOf(t, m)["phase"] == "off"
	}, "the stopped serveState")
	if s := serveOf(t, off); s["model"] != nil || s["device"] != nil || s["rssBytes"] != nil {
		t.Errorf("stopped serve view = %v, want model/device/rss cleared", s)
	}
}

// pidFrom reads the fake serve's latest pid, 0 when none.
func pidFrom(t *testing.T, statePath string) int {
	t.Helper()
	pid, _, _ := speechState(t, statePath)
	return pid
}

// Recovery: a serve that cannot take its port dies with the real error, the
// card sees the exited state with that error (the Manager's log tail), and a
// config change to a free port heals it without a daemon restart.
func TestSpeechRecovery(t *testing.T) {
	mgr, piece, speechStatePath := setupSpeechManager(t)
	e := loadSpeechModule(t, mgr, nil)
	if err := mgr.Reconcile(t.Context(), piece); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// Occupy the port like an unrelated process would.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	busy := ln.Addr().(*net.TCPAddr).Port

	writeSpeechArgs(t, mgr, "serve", "--host", "127.0.0.1", "--port", strconv.Itoa(busy), "--device", "CPU", "qwen3-asr-0.6b")
	if err := mgr.Restart("speech", "speech"); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	exitFrame := waitFrame(t, e, func(m map[string]any) bool {
		return m["type"] == "serveState" && serveOf(t, m)["phase"] == "exited"
	}, "the crashed serveState")
	if errText, _ := serveOf(t, exitFrame)["error"].(string); !strings.Contains(errText, "cannot listen") {
		t.Fatalf("serve.error = %q, want the real port-taken line", errText)
	}

	// The reopened card's init answer carries the same exited serve.
	e.send(`{"type":"init"}`)
	st := waitFrame(t, e, isFrame("state"), "state")
	if got := serveOf(t, st)["phase"]; got != "exited" {
		t.Errorf("state serve.phase = %v, want exited", got)
	}

	// A config to a free port restarts the serve.
	_ = ln.Close()
	free := reservePort(t)
	writeSpeechArgs(t, mgr, "serve", "--host", "127.0.0.1", "--port", strconv.Itoa(free), "--device", "CPU", "qwen3-asr-0.6b")
	if err := mgr.Restart("speech", "speech"); err != nil {
		t.Fatalf("Restart after the recovery: %v", err)
	}
	waitFrame(t, e, func(m map[string]any) bool {
		return m["type"] == "serveState" && serveOf(t, m)["phase"] == "ready"
	}, "serveState ready after the recovery")

	// Daemon teardown kills the serve group: the SIGTERM path's svcMgr.Close.
	pid := pidFrom(t, speechStatePath)
	if pid <= 0 {
		t.Fatal("no serve pid recorded")
	}
	mgr.Close()
	pollESRCH(t, pid)
}

// Adoption: a fresh Manager (the new daemon) finds the live serve through
// state.json's pid, keeps it (same pid, same port, ready) instead of
// spawning a second one against the taken port, and its Close retires it.
