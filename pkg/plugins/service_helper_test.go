package plugins

import (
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
)

// The GOCACHE snapshot runs at package init, before TestMain pins HOME to a
// scratch dir: go build under the pinned HOME would rebuild the world in a
// cache that dies with the process.
var goBuildCache = func() string {
	out, err := exec.Command("go", "env", "GOCACHE").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}()

var (
	fakeSvcOnce sync.Once
	fakeSvcPath string
	fakeSvcErr  error
)

// buildFakeSvc compiles the fakesvc test double (testdata/fakesvc) once per
// process and returns its path. A real separate binary — never the test
// binary re-executed — so a Manager spawn without test markers can not end
// up running the whole suite recursively.
func buildFakeSvc(t *testing.T) string {
	t.Helper()
	fakeSvcOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fakesvc-build-*")
		if err != nil {
			fakeSvcErr = err
			return
		}
		path := filepath.Join(dir, exeName("fake-svc", runtime.GOOS))
		cmd := exec.Command("go", "build", "-o", path, "./testdata/fakesvc")
		cmd.Env = os.Environ()
		if goBuildCache != "" {
			cmd.Env = append(cmd.Env, "GOCACHE="+goBuildCache)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeSvcErr = fmt.Errorf("go build fakesvc: %v\n%s", err, out)
			_ = os.RemoveAll(dir)
			return
		}
		fakeSvcPath = path
	})
	if fakeSvcErr != nil {
		t.Fatalf("build fakesvc: %v", fakeSvcErr)
	}
	return fakeSvcPath
}

// stageFakeSvcAt stages the built fakesvc at an explicit path (lifecycle
// tests that need the binary back after a "missing" stretch).
func stageFakeSvcAt(t *testing.T, binPath string) {
	t.Helper()
	src := buildFakeSvc(t)
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(binPath), err)
	}
	if err := os.Link(src, binPath); err == nil {
		return
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read the fakesvc binary %s: %v", src, err)
	}
	if err := os.WriteFile(binPath, data, 0o755); err != nil {
		t.Fatalf("stage fakesvc at %s: %v", binPath, err)
	}
}

// stageFakeSvc stages the built fakesvc into dir and returns the binary path
// plus where fakesvc writes its state file: beside itself, where the staging
// test already knows to look.
func stageFakeSvc(t *testing.T, dir string) (binPath, statePath string) {
	t.Helper()
	binPath = filepath.Join(dir, exeName("fake-svc", runtime.GOOS))
	stageFakeSvcAt(t, binPath)
	return binPath, filepath.Join(dir, "state.json")
}

// reservePort takes a free loopback port the way the Manager takes one —
// listen on :0, read, close.
func reservePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a loopback port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("release the reserved port: %v", err)
	}
	return port
}

// spawnFakeService stages fakesvc and spawns it through the real
// startServiceProc with the given mode; the process is stopped at cleanup.
// Callers that need it listening use startFakeService. extraArgs carry
// per-test switches such as -gate.
func spawnFakeService(t *testing.T, mode string, extraArgs ...string) (*serviceProc, *cappedLog, string) {
	t.Helper()
	dir := t.TempDir()
	bin, statePath := stageFakeSvc(t, dir)
	args := append([]string{"-mode", mode}, extraArgs...)
	env := []string{"PORT=" + strconv.Itoa(reservePort(t))}
	log, err := openCappedLog(filepath.Join(dir, "service.log"))
	if err != nil {
		t.Fatalf("openCappedLog: %v", err)
	}
	p, err := startServiceProc(bin, args, env, dir, log, true)
	if err != nil {
		t.Fatalf("startServiceProc: %v", err)
	}
	t.Cleanup(func() { stopProc(p, serviceStopGrace) })
	return p, log, statePath
}

// startFakeService is spawnFakeService plus the wait for fakesvc's state
// file, which it writes once its listener is bound.
func startFakeService(t *testing.T, mode string, extraArgs ...string) (*serviceProc, *cappedLog, string) {
	t.Helper()
	p, log, statePath := spawnFakeService(t, mode, extraArgs...)
	waitFor(t, "the fakesvc state file", func() bool {
		_, err := os.Stat(statePath)
		return err == nil
	})
	return p, log, statePath
}
