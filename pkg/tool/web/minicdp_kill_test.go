package web

// Kill tests for minicdp.go mutation escapes. No-Chrome unit tests first;
// the Chrome-backed tests are guarded by chromeAvailable.

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/liuy/gbot/pkg/testproc"
)

func setNoChromeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CHROME_PATH", "")
	t.Setenv("PATH", "")
}

func TestCDKFindChromeBinPermBits(t *testing.T) {
	dir := t.TempDir()
	write := func(mode os.FileMode) string {
		p := filepath.Join(dir, "bin"+mode.String())
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		return p
	}

	// Exec-only bits are accepted; write-only bits are not. PATH is empty
	// so the fallback lookup cannot rescue a rejection.
	t.Setenv("PATH", "")
	t.Setenv("CHROME_PATH", write(0o002))
	if p, ok := findChromeBin(); ok {
		t.Errorf("findChromeBin() = %q, true for write-only binary; want not found", p)
	}

	t.Setenv("CHROME_PATH", write(0o001))
	if p, ok := findChromeBin(); !ok || p == "" {
		t.Errorf("findChromeBin() = %q, %v for exec-only binary; want found", p, ok)
	}
}

func TestCDKGetWithProxyFastPathReuse(t *testing.T) {
	// No-Chrome env so the fall-through paths fail loudly instead of
	// launching a real browser.
	setNoChromeEnv(t)
	pool := &ChromePool{ready: true, baseURL: "http://127.0.0.1:9", proxyURL: ""}
	for i := range 2 {
		h, err := pool.getWithProxy("")
		if err != nil {
			t.Fatalf("call %d: error %v", i+1, err)
		}
		if h == nil {
			t.Fatalf("call %d: handle is nil", i+1)
		}
		if h.baseURL != "http://127.0.0.1:9" {
			t.Fatalf("call %d: baseURL = %q, want the ready pool's endpoint", i+1, h.baseURL)
		}
	}
}

func TestCDKGetWithProxyNoChrome(t *testing.T) {
	setNoChromeEnv(t)
	pool := &ChromePool{}
	_, err := pool.getWithProxy("")
	if err == nil {
		t.Fatal("expected error without any Chrome binary")
	}
	if !strings.Contains(err.Error(), "no Chrome/Chromium binary found") {
		t.Errorf("error = %q, want 'no Chrome/Chromium binary found'", err.Error())
	}
}

func TestCDKGetWithProxyProxyChangeTearsDown(t *testing.T) {
	setNoChromeEnv(t)
	dataDir := t.TempDir()
	pool := &ChromePool{ready: true, baseURL: "http://old:1", dataDir: dataDir, proxyURL: "http://old:1"}
	// Absolute path: the env above empties PATH. The Wait goroutine captures
	// the local cmd — getWithProxy nils pool.cmd during the teardown.
	cmd := exec.Command("/bin/sleep", "30")
	if err := testproc.Start(cmd); err != nil {
		t.Fatalf("start placeholder process: %v", err)
	}
	pool.cmd = cmd
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	_, err := pool.getWithProxy("http://new:2")
	if err == nil || !strings.Contains(err.Error(), "no Chrome/Chromium binary found") {
		t.Fatalf("error = %v, want no-chrome error", err)
	}
	// The proxy change must have killed the old process: Wait returns
	// instead of blocking out the 30s sleep.
	select {
	case err := <-waitDone:
		if err == nil {
			t.Error("placeholder process exited cleanly; it must have been killed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old process survived the proxy change (Wait still blocked)")
	}
	if pool.ready {
		t.Error("pool must not stay ready after teardown")
	}
	if pool.cmd != nil || pool.dataDir != "" || pool.baseURL != "" {
		t.Errorf("pool state not cleared: %+v", pool)
	}

	// A recorded cmd whose Start never ran (nil Process) must not panic the
	// teardown path — the guard exists exactly for that state.
	pool2 := &ChromePool{ready: true, baseURL: "http://old:1", proxyURL: "http://old:1", cmd: exec.Command("/bin/sleep", "30")}
	if _, err := pool2.getWithProxy("http://new:2"); err == nil || !strings.Contains(err.Error(), "no Chrome/Chromium binary found") {
		t.Errorf("error = %v, want no-chrome error without a panic", err)
	}
	if pool2.ready || pool2.cmd != nil {
		t.Errorf("unstarted-cmd pool state not cleared: %+v", pool2)
	}

	// A ready pool with NO recorded cmd at all exercises the first guard
	// conjunct: the nil deref behind it must stay unreachable.
	pool3 := &ChromePool{ready: true, baseURL: "http://old:1", proxyURL: "http://old:1"}
	if _, err := pool3.getWithProxy("http://new:2"); err == nil || !strings.Contains(err.Error(), "no Chrome/Chromium binary found") {
		t.Errorf("error = %v, want no-chrome error without a panic", err)
	}
}

func TestCDKResetClearsState(t *testing.T) {
	dataDir := t.TempDir()
	pool := &ChromePool{ready: true, baseURL: "http://x:1", dataDir: dataDir, proxyURL: "http://x:1"}
	cmd := exec.Command("/bin/sleep", "30")
	if err := testproc.Start(cmd); err != nil {
		t.Fatalf("start placeholder process: %v", err)
	}
	pool.cmd = cmd
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	pool.reset()
	pool.reset()
	select {
	case err := <-waitDone:
		if err == nil {
			t.Error("placeholder process exited cleanly; reset must kill it")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("process survived reset (Wait still blocked)")
	}
	if pool.ready || pool.cmd != nil || pool.dataDir != "" || pool.baseURL != "" {
		t.Errorf("reset left state behind: %+v", pool)
	}

	// An unstarted cmd (nil Process) must not panic reset — the guard
	// exists exactly for that state.
	pool2 := &ChromePool{ready: true, cmd: exec.Command("/bin/sleep", "30")}
	pool2.reset()
	if pool2.ready || pool2.cmd != nil {
		t.Errorf("unstarted-cmd reset left state behind: %+v", pool2)
	}
}

func TestCDKRealFetchNoChrome(t *testing.T) {
	setNoChromeEnv(t)
	defaultPool.reset()
	_, err := realCDPFetch("http://example.com/", 5*time.Second, "")
	if err == nil {
		t.Fatal("expected error without Chrome")
	}
	if !strings.Contains(err.Error(), "chrome not available") {
		t.Errorf("error = %q, want 'chrome not available' prefix", err.Error())
	}
	inner := errors.Unwrap(err)
	if inner == nil || !strings.Contains(inner.Error(), "no Chrome/Chromium binary found") {
		t.Errorf("unwrap = %v, want the no-binary error (wrapped)", inner)
	}
}

func TestCDKRealFetchBadChrome(t *testing.T) {
	// A real executable that is not a browser: startup probing must fail
	// with a wrapped, unwrap-able error. The startup timeout is shortened so
	// a broken probe that misses the EOF verdict cannot hide behind the
	// 30s wall — the error must be the scan's, not the timer's.
	saved := chromeStartupTimeout
	chromeStartupTimeout = 300 * time.Millisecond
	t.Cleanup(func() { chromeStartupTimeout = saved })

	t.Setenv("CHROME_PATH", "/bin/true")
	t.Setenv("PATH", "")
	defaultPool.reset()
	t.Cleanup(func() { defaultPool.reset() })
	_, err := realCDPFetch("http://example.com/", 5*time.Second, "")
	if err == nil {
		t.Fatal("expected error for non-browser CHROME_PATH")
	}
	if !strings.Contains(err.Error(), "chrome not available") {
		t.Errorf("error = %q", err.Error())
	}
	inner := errors.Unwrap(err)
	if inner == nil || !strings.Contains(inner.Error(), "chrome startup failed") {
		t.Fatalf("unwrap = %v, want startup failure (wrapped)", inner)
	}
	if errors.Unwrap(inner) == nil {
		t.Error("startup failure must wrap the probe error (%w)")
	}
	inner2 := errors.Unwrap(inner)
	if inner2 == nil || !strings.Contains(inner2.Error(), "chrome failed to start") {
		t.Errorf("unwrap² = %v, want the scanner's EOF verdict (not the startup timer)", inner2)
	}
}

// --- Chrome-backed tests below; they need a real browser. ---

func cdkPage(t *testing.T, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestCDKFetchUAAndStealth(t *testing.T) {
	if !chromeAvailable {
		t.Skip("no Chrome/Chromium binary")
	}
	// The UA override turns HeadlessChrome/Linux into Chrome/Windows. The
	// hardwareConcurrency spoof rides the same payload but is NOT asserted
	// here — this host pins 4 natively, so the spoof is indistinguishable
	// (ledger RESIDUAL 165/166); only the three UA segments are pinned.
	url := cdkPage(t, `<html><body><h1 id="m"></h1><script>
document.getElementById('m').textContent = navigator.userAgent + '|' + navigator.hardwareConcurrency;
	</script></body></html>`)
	html, err := realCDPFetch(url, 20*time.Second, "")
	if err != nil {
		t.Fatalf("fetch error: %v", err)
	}
	if !strings.Contains(html, "Windows NT 10.0") {
		t.Errorf("user agent not overridden to Windows: %q", html)
	}
	if strings.Contains(html, "HeadlessChrome") {
		t.Errorf("HeadlessChrome leaked into the UA: %q", html)
	}
	if strings.Contains(html, "X11;") {
		t.Errorf("Linux platform leaked into the UA: %q", html)
	}
}

func TestCDKWaitForJSRenderDirect(t *testing.T) {
	if !chromeAvailable {
		t.Skip("no Chrome/Chromium binary")
	}
	// Load happens untimed; only the wait is measured so page-load latency
	// cannot mask the settle windows.
	run := func(body string, waitMax, runTimeout time.Duration) (time.Duration, string, error) {
		url := cdkPage(t, body)
		handle, err := defaultPool.getWithProxy("")
		if err != nil {
			t.Fatalf("pool: %v", err)
		}
		ctx, timeoutCancel := context.WithTimeout(context.Background(), runTimeout)
		defer timeoutCancel()
		conn, tabID, err := openTab(ctx, handle.baseURL)
		if err != nil {
			t.Fatalf("openTab: %v", err)
		}
		defer func() {
			closeTab(handle.baseURL, tabID)
			conn.close()
		}()
		if _, err := conn.call(ctx, "Page.navigate", map[string]any{"url": url}); err != nil {
			t.Fatalf("navigate: %v", err)
		}
		start := time.Now() // REAL-TIME: measuring the render-settle window
		err = waitForRender(ctx, conn, 50*time.Millisecond, waitMax)
		d := time.Since(start)
		if err != nil {
			return d, "", err
		}
		raw, err := evalValue(ctx, conn, "document.documentElement.outerHTML")
		if err != nil {
			return d, "", err
		}
		var html string
		if err := json.Unmarshal(raw, &html); err != nil {
			return d, "", err
		}
		return d, html, nil
	}

	t.Run("empty body waits the full window", func(t *testing.T) {
		d, _, err := run("<html><head></head><body></body></html>", 400*time.Millisecond, 5*time.Second)
		if err != nil {
			t.Fatalf("run error: %v", err)
		}
		if d < 350*time.Millisecond {
			t.Errorf("returned after %v on an empty body; want the ~400ms window", d)
		}
	})

	t.Run("stable body settles fast", func(t *testing.T) {
		d, _, err := run("<html><head></head><body><p>x</p></body></html>", 400*time.Millisecond, 5*time.Second)
		if err != nil {
			t.Fatalf("run error: %v", err)
		}
		if d >= 250*time.Millisecond {
			t.Errorf("returned after %v on a stable body; want a quick settle (<250ms)", d)
		}
	})

	t.Run("first child must appear before returning", func(t *testing.T) {
		d, html, err := run(`<html><head><script>
setTimeout(function(){ var p = document.createElement('p'); p.textContent = 'LATE'; document.body.appendChild(p); }, 100);
	</script></head><body></body></html>`, 2*time.Second, 5*time.Second)
		if err != nil {
			t.Fatalf("run error: %v", err)
		}
		// Floor is one full poll cycle (~50ms + eval latency), not the page's
		// 100ms timer: under load the navigation can outlive the timer, so
		// the child is already rendered when measurement starts and a correct
		// two-read settle legitimately returns at ~70ms. The count>0 term
		// itself is pinned by the empty-body subtest (full-window wait) and
		// by the LATE assertion below.
		if d < 45*time.Millisecond {
			t.Errorf("returned after %v; the count>0 term must hold until the first child renders", d)
		}
		if !strings.Contains(html, "LATE") {
			t.Errorf("html missing late child; settled before render:\n%s", html)
		}
	})

	t.Run("never-settling page bounded by window", func(t *testing.T) {
		d, _, err := run(`<html><head><script>
setInterval(function(){ document.body.appendChild(document.createElement('span')); }, 40);
	</script></head><body></body></html>`, 400*time.Millisecond, 3*time.Second)
		if err != nil {
			t.Fatalf("run error: %v (deadline return must be nil)", err)
		}
		if d < 360*time.Millisecond {
			t.Errorf("returned after %v; never-settling page must run the full window", d)
		}
		if d > time.Second {
			t.Errorf("returned after %v; window must bound the wait", d)
		}
	})
}

func TestCDKResetOnErrorAndKeepOnTimeout(t *testing.T) {
	if !chromeAvailable {
		t.Skip("no Chrome/Chromium binary")
	}
	warm := cdkPage(t, "<html><body><p>ok</p></body></html>")
	if _, err := realCDPFetch(warm, 20*time.Second, ""); err != nil {
		t.Fatalf("warm fetch: %v", err)
	}
	if !defaultPool.ready {
		t.Fatal("pool must be ready after a successful fetch")
	}
	if defaultPool.cmd == nil || defaultPool.baseURL == "" {
		t.Fatal("pool must record its process and endpoint after startup")
	}

	// A navigation-level failure with a live context resets the pool.
	_, err := realCDPFetch("http://[::1]:namedport/", 10*time.Second, "")
	if err == nil {
		t.Fatal("expected error for malformed URL")
	}
	if !strings.Contains(err.Error(), "cdp fetch") {
		t.Errorf("error = %q, want 'cdp fetch' prefix", err.Error())
	}
	if errors.Unwrap(err) == nil {
		t.Error("fetch error must wrap the CDP error")
	}
	if defaultPool.ready {
		t.Error("pool must reset after a non-timeout failure")
	}

	// A timeout must keep the pool (Chrome itself is healthy).
	if _, err := realCDPFetch(warm, 20*time.Second, ""); err != nil {
		t.Fatalf("rewarm fetch: %v", err)
	}
	// Children must grow on <body> itself: the render poll counts
	// body.children, so growing inside #d would settle the page and never
	// reach the timeout this test pins.
	neverSettles := cdkPage(t, `<html><body><div id="d"></div><script>
setInterval(function(){ document.body.appendChild(document.createElement('span')); }, 40);
	</script></body></html>`)
	// 1.5s fetch deadline against a 5s render maxWait: under -race full-suite
	// load a single Runtime.evaluate can outrun a 300ms budget, so the fetch
	// deadline (not a later stage) is what this test pins.
	_, err = realCDPFetch(neverSettles, 1500*time.Millisecond, "")
	if err == nil {
		t.Fatal("expected timeout error for never-settling page")
	}
	if defaultPool.ready != true {
		t.Error("pool must be kept after a timeout failure")
	}
	// The deadline must surface from the render wait itself — a "cdp
	// Runtime.evaluate" in the text means a later stage timed out first,
	// and "empty content" means the wait's error was dropped on the floor.
	if strings.Contains(err.Error(), "Runtime.evaluate") {
		t.Errorf("error = %v, want the render wait's deadline, not a later stage", err)
	}
	if !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("error = %v, want the wait's deadline error carried through", err)
	}
}

func TestCDKPoolLockedDuringStartup(t *testing.T) {
	if !chromeAvailable {
		t.Skip("no Chrome/Chromium binary")
	}
	// The startup path must hold p.mu for its whole body: concurrent pool
	// calls must serialize. Only meaningful under -race; the mutant that
	// drops the defer unlocks immediately and races these writes.
	p := &ChromePool{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = p.getWithProxy("")
	}()
	// reset and a second get must serialize against the in-flight startup;
	// reset repeatedly because startup duration varies with machine load.
	for range 5 {
		p.reset()
		time.Sleep(100 * time.Millisecond) // REAL-TIME: overlap with startup
	}
	if _, err := p.getWithProxy(""); err != nil {
		t.Errorf("second call: %v", err)
	}
	<-done
}

func TestCDKFetchWindowDuration(t *testing.T) {
	if !chromeAvailable {
		t.Skip("no Chrome/Chromium binary")
	}
	// A never-settling page makes the fetch run waitForRender's full
	// 5s window, pinning the default maxWait.
	neverSettles := cdkPage(t, `<html><head><script>
setInterval(function(){ document.body.appendChild(document.createElement('span')); }, 40);
	</script></head><body></body></html>`)
	start := time.Now() // REAL-TIME: measuring the fetch render window
	_, err := realCDPFetch(neverSettles, 20*time.Second, "")
	if err != nil {
		t.Fatalf("fetch error: %v", err)
	}
	// 8s upper bound, not 6.2s: under make-check's full load (race detector
	// + parallel packages all spawning Chrome) the 5s render window can
	// stretch past 6.2s of wall time. The band's resolution lives at the
	// bottom — a dropped or shortened window lands under 4.6s — while the
	// top only needs to catch a doubled window (~10s).
	if d := time.Since(start); d < 4600*time.Millisecond || d > 8*time.Second {
		t.Errorf("fetch took %v; want the ~5s render window (4.6s-8s)", d)
	}
}

func TestSetProcAttr(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Pdeathsig only exists on linux")
	}
	// The field set is the testable half of the parent-death contract; the
	// kernel-side effect itself cannot be observed in-process.
	cmd := exec.Command("/bin/true")
	setProcAttr(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("setProcAttr must install SysProcAttr")
	}
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Errorf("Pdeathsig = %v, want SIGKILL", cmd.SysProcAttr.Pdeathsig)
	}

	t.Setenv("LAMBDA_TASK_ROOT", "/task")
	cmd2 := exec.Command("/bin/true")
	setProcAttr(cmd2)
	if cmd2.SysProcAttr != nil {
		t.Errorf("SysProcAttr = %+v, want nil on AWS Lambda", cmd2.SysProcAttr)
	}
}

func TestChromePool_BadDevToolsURL(t *testing.T) {
	script := filepath.Join(t.TempDir(), "bad-url-chrome")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'DevTools listening on :::not-a-ws-url'\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHROME_PATH", script)

	pool := &ChromePool{}
	t.Cleanup(pool.reset)
	_, err := pool.getWithProxy("")
	if err == nil {
		t.Fatal("expected startup error for an unparseable DevTools URL")
	}
	if !strings.Contains(err.Error(), "chrome startup failed") {
		t.Errorf("error = %v, want a chrome startup failure", err)
	}
	if errors.Unwrap(err) == nil {
		t.Errorf("error %v must wrap the parse failure (%%w)", err)
	}
}

func TestChromePool_ScanErrorCarriesOutput(t *testing.T) {
	// A binary that prints noise and dies: the EOF error must carry the
	// accumulated lines — the only diagnostic a wedged browser leaves.
	script := filepath.Join(t.TempDir(), "noisy-chrome")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'some noise line'\necho 'more noise'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHROME_PATH", script)

	saved := chromeStartupTimeout
	chromeStartupTimeout = 2 * time.Second
	t.Cleanup(func() { chromeStartupTimeout = saved })

	pool := &ChromePool{}
	t.Cleanup(pool.reset)
	_, err := pool.getWithProxy("")
	if err == nil {
		t.Fatal("expected startup error from a dying browser")
	}
	if !strings.Contains(err.Error(), "some noise line") || !strings.Contains(err.Error(), "more noise") {
		t.Errorf("error = %v, want the accumulated startup output", err)
	}
}

func TestChromePool_MkdirTempFailure(t *testing.T) {
	t.Setenv("TMPDIR", "/nonexistent-gbot-mut-test")
	t.Setenv("CHROME_PATH", "/bin/true")
	defaultPool.reset()
	t.Cleanup(func() { defaultPool.reset() })
	_, err := realCDPFetch("http://example.com/", 5*time.Second, "")
	if err == nil {
		t.Fatal("expected an error when the profile dir cannot be created")
	}
	if !strings.Contains(err.Error(), "chrome startup failed") {
		t.Errorf("error = %v, want a chrome startup failure", err)
	}
	// The wrapped error must be the mkdir failure itself, not a later
	// startup stage that happened to fail too.
	if _, ok := errors.AsType[*fs.PathError](err); !ok {
		t.Errorf("error %v must wrap the mkdir failure (%%w)", err)
	}
}

func TestCDKRealFetchExecFormatBinary(t *testing.T) {
	// A regular executable file whose content is not a runnable format:
	// cmd.Start must fail and the failure must surface wrapped.
	bin := filepath.Join(t.TempDir(), "garbage-bin")
	if err := os.WriteFile(bin, []byte("\x00\x01\x02not an executable format\x03"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHROME_PATH", bin)
	t.Setenv("PATH", "")
	defaultPool.reset()
	t.Cleanup(func() { defaultPool.reset() })
	_, err := realCDPFetch("http://example.com/", 5*time.Second, "")
	if err == nil {
		t.Fatal("expected an error for a non-executable-format binary")
	}
	if !strings.Contains(err.Error(), "chrome startup failed") {
		t.Errorf("error = %v, want a chrome startup failure", err)
	}
	inner := errors.Unwrap(err)
	if inner == nil {
		t.Fatalf("error %v must wrap the startup failure (%%w)", err)
	}
	// The second level must carry the exec error itself, pinning the %w on
	// the "chrome startup failed" wrap.
	if errors.Unwrap(inner) == nil {
		t.Errorf("unwrap² of %v is nil; the startup wrap lost its %%w", err)
	}
}
