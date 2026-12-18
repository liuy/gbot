package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var edgTokenRe = regexp.MustCompile(` Edg/[\d.]+`)

// disguiseUA strips headless branding and re-platforms Linux to Windows;
// Edge brands twice (HeadlessEdg mid-string plus a trailing Edg token) and a
// bare Chrome UA must not carry either.
func disguiseUA(ua string) string {
	ua = strings.Replace(ua, "HeadlessEdg/", "Chrome/", 1)
	ua = strings.Replace(ua, "HeadlessChrome/", "Chrome/", 1)
	ua = edgTokenRe.ReplaceAllString(ua, "")
	if strings.Contains(ua, "Linux") && !strings.Contains(ua, "Android") {
		// Real Chrome UAs always carry the "X11; " prefix on Linux, so
		// one replace covers them; no bare-token fallback needed.
		ua = strings.Replace(ua, "X11; Linux x86_64", "Windows NT 10.0; Win64; x64", 1)
	}
	return ua
}

func chromePathNames(goos string) []string {
	return []string{"google-chrome", "google-chrome-stable", "chrome",
		"chromium", "chromium-browser", "msedge", "edge"}
}

func chromeFixedPaths(goos string) []string {
	switch goos {
	case "windows":
		return []string{filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft", "Edge", "Application", "msedge.exe")}
	case "darwin":
		return []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
	default:
		return nil
	}
}

// isExecutableFile accepts only a regular file with any exec bit set —
// write-only or directory entries must fall through to the next candidate.
func isExecutableFile(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	return isExecutableFileOn(runtime.GOOS, strings.ToLower(filepath.Ext(path)), fi.Mode().Perm(), fi.IsDir())
}

// isExecutableFileOn keeps the platform fork testable on a linux-only host:
// Go's Windows FileMode never carries exec bits (types_windows.go only adds
// 0111 to dirs), so there the verdict comes from a PATHEXT-style extension
// check, mirroring exec.LookPath semantics.
func isExecutableFileOn(goos, ext string, perm fs.FileMode, isDir bool) bool {
	if isDir {
		return false
	}
	if goos == "windows" {
		return ext == ".exe" || ext == ".bat" || ext == ".cmd"
	}
	return perm&0o111 != 0
}

// ---------------------------------------------------------------------------
// CDP protocol layer: page-endpoint WebSocket with JSON-RPC id pairing.
// Events are ignored (the reader only routes id replies), which is why no
// Page.enable/Runtime.enable are needed — the polling engine never consumes
// them.
// ---------------------------------------------------------------------------

var cdpMaxFrameBytes int64 = 32 << 20 // large OuterHTML frames; var so tests shrink it

const wsWriteTimeout = 10 * time.Second // a stalled tab must not wedge the writer

type browserHandle struct{ baseURL string } // http://127.0.0.1:<port>

type cdpError struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

type cdpResponse struct {
	ID     *int64          `json:"id"` // events carry no id; pointer distinguishes them
	Result json.RawMessage `json:"result"`
	Error  *cdpError       `json:"error"`
}

type cdpConn struct {
	ws        *websocket.Conn
	writeMu   sync.Mutex // gorilla allows one concurrent writer
	mu        sync.Mutex // guards nextID + pending
	nextID    int64
	pending   map[int64]chan cdpResponse
	closeOnce sync.Once
	done      chan struct{} // closed when the reader exits
}

func dialCDP(ctx context.Context, wsURL string) (*cdpConn, error) {
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	c := &cdpConn{ws: ws, pending: make(map[int64]chan cdpResponse), done: make(chan struct{})}
	ws.SetReadLimit(cdpMaxFrameBytes)
	go c.readPump()
	return c, nil
}

func (c *cdpConn) readPump() {
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			lost := cdpResponse{Error: &cdpError{Message: "cdp connection lost"}}
			c.mu.Lock()
			stranded := c.pending
			c.pending = make(map[int64]chan cdpResponse)
			c.mu.Unlock()
			for _, ch := range stranded {
				ch <- lost // cap 1, never blocks
			}
			close(c.done)
			return
		}
		var resp cdpResponse
		if json.Unmarshal(data, &resp) != nil {
			continue
		}
		if resp.ID == nil {
			continue // events carry no id; the poll engine never consumes them
		}
		c.mu.Lock()
		ch, ok := c.pending[*resp.ID]
		if ok {
			delete(c.pending, *resp.ID)
		}
		c.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

func (c *cdpConn) call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	c.mu.Lock()
	id := c.nextID
	c.nextID++
	ch := make(chan cdpResponse, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	c.writeMu.Lock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	err := c.ws.WriteJSON(map[string]any{"id": id, "method": method, "params": params})
	c.writeMu.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("cdp %s: %w", method, err)
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, resp.Error.Message)
		}
		return resp.Result, nil
	case <-c.done:
		return nil, fmt.Errorf("cdp %s: connection lost", method)
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("cdp %s: %w", method, ctx.Err())
	}
}

// close is best-effort ws.Close, never fails the fetch; the read pump's
// exit (which unblocks any stranded select) is driven by the socket close.
func (c *cdpConn) close() {
	c.closeOnce.Do(func() { _ = c.ws.Close() })
}

// evalValue runs one Runtime.evaluate with returnByValue and unwraps
// result.result.value; exceptionDetails surfaces as an error.
func evalValue(ctx context.Context, c *cdpConn, expression string) (json.RawMessage, error) {
	raw, err := c.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
	})
	if err != nil {
		return nil, err
	}
	var decoded struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		// exceptionDetails is a sibling of the inner result on the wire:
		// {"result":{"result":{...},"exceptionDetails":{...}}}.
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("eval decode: %w", err)
	}
	if decoded.ExceptionDetails != nil {
		return nil, fmt.Errorf("eval failed: %s", decoded.ExceptionDetails.Text)
	}
	return decoded.Result.Value, nil
}

// newTab PUTs /json/new?url=about:blank (Chrome 111 moved the endpoint to
// PUT; --headless=new implies >=112 so PUT is always safe here).
func newTab(ctx context.Context, baseURL string) (tabID, wsURL string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, baseURL+"/json/new?url=about:blank", nil)
	if err != nil {
		return "", "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", "", fmt.Errorf("tab create status %d", resp.StatusCode)
	}
	var target struct {
		ID                   string `json:"id"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&target); err != nil {
		return "", "", fmt.Errorf("tab create decode: %w", err)
	}
	if target.WebSocketDebuggerURL == "" {
		return "", "", fmt.Errorf("tab create: no webSocketDebuggerURL")
	}
	return target.ID, target.WebSocketDebuggerURL, nil
}

// closeTab GETs /json/close/{id} bounded by pageCloseTimeout and ignores
// every outcome — teardown failure must never fail the fetch (the
// cancelWithDeadline lesson, now satisfied by construction).
func closeTab(baseURL, tabID string) {
	ctx, cancel := context.WithTimeout(context.Background(), pageCloseTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/json/close/"+tabID, nil)
	if err != nil {
		return
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// openTab = newTab + dialCDP; shared by realCDPFetch and the render tests.
func openTab(ctx context.Context, baseURL string) (*cdpConn, string, error) {
	tabID, wsURL, err := newTab(ctx, baseURL)
	if err != nil {
		return nil, "", err
	}
	conn, err := dialCDP(ctx, wsURL)
	if err != nil {
		closeTab(baseURL, tabID)
		return nil, "", err
	}
	return conn, tabID, nil
}

// waitForRender polls until readyState leaves "loading" AND body children
// stabilize (count > 0 unchanged on two consecutive reads), every interval,
// returning nil at maxWait even if never stable — chromedp waitForJSRender's
// algorithm with WaitReady's body-existence term folded in.
func waitForRender(ctx context.Context, c *cdpConn, interval, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	var prev int64
	for {
		if time.Now().After(deadline) {
			return nil
		}
		raw, err := evalValue(ctx, c, `({rs: document.readyState, n: document.body && document.body.children ? document.body.children.length : 0})`)
		if err != nil {
			return err
		}
		var st struct {
			ReadyState string `json:"rs"`
			Children   int64  `json:"n"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			return fmt.Errorf("render poll decode: %w", err)
		}
		if st.ReadyState != "loading" && st.Children > 0 && st.Children == prev {
			return nil
		}
		prev = st.Children
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// ---------------------------------------------------------------------------
// Chrome pool + launch path. Ported from chromedp v0.15.1 allocate.go —
// proven in production; every branch below is mapped from it, not invented.
// ---------------------------------------------------------------------------

// pageCloseTimeout bounds tab teardown: a dead CDP session can leave
// chromedp's cancel pending forever (omp issue #8865 lesson — page.close
// needed its own deadline; .catch covers rejection, not hangs).
const pageCloseTimeout = 5 * time.Second

// chromeStartupTimeout bounds the startup probe; var so tests shorten it.
var chromeStartupTimeout = 30 * time.Second

type ChromePool struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	dataDir  string
	baseURL  string
	ready    bool
	proxyURL string
}

var defaultPool = &ChromePool{}

// getWithProxy returns the browser's HTTP endpoint, launching (or relaunching
// on proxy change) Chrome under p.mu.
func (p *ChromePool) getWithProxy(proxyURL string) (*browserHandle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.ready && p.proxyURL == proxyURL {
		return &browserHandle{p.baseURL}, nil
	}

	if p.ready {
		// Proxy change: tear the old process down (the reaper reaps it and
		// removes its data dir), then fall through to a fresh launch.
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		p.cmd = nil
		p.dataDir = ""
		p.baseURL = ""
		p.ready = false
	}

	return p.startChrome(proxyURL)
}

// reset kills the browser and clears state; the reaper reaps and removes the
// data dir. Double reset is a no-op.
func (p *ChromePool) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil && p.cmd.Process != nil {
		// Kill errors on an already-dead process are ignored; the reaper
		// owns Wait and the dir removal.
		_ = p.cmd.Process.Kill()
	}
	p.cmd = nil
	p.dataDir = ""
	p.baseURL = ""
	p.ready = false
}

// Ported from chromedp v0.15.1 DefaultExecAllocatorOptions + our overrides;
// the background throttling/occlusion flags are load-bearing — our tabs are
// background headless pages whose setInterval-driven pages must keep running.
// The second row is chromedp's Headless default (allocate.go sets headless +
// hide-scrollbars + mute-audio as one unit); the old code overrode only the
// headless value to "new" via Flag, hiding that the other two ride along.
var chromeArgsPrefix = []string{
	"--no-first-run", "--no-default-browser-check",
	"--headless=new", "--hide-scrollbars", "--mute-audio",
	"--disable-background-networking",
	"--enable-features=NetworkService,NetworkServiceInProcess",
	"--disable-background-timer-throttling",
	"--disable-backgrounding-occluded-windows",
	"--disable-breakpad", "--disable-client-side-phishing-detection",
	"--disable-default-apps", "--disable-dev-shm-usage", "--disable-extensions",
	"--disable-features=site-per-process,Translate,BlinkGenPropertyTrees",
	"--disable-hang-monitor", "--disable-ipc-flooding-protection",
	"--disable-popup-blocking", "--disable-prompt-on-repost",
	"--disable-renderer-backgrounding", "--disable-sync",
	"--force-color-profile=srgb", "--metrics-recording-only",
	"--safebrowsing-disable-auto-update", "--enable-automation",
	"--password-store=basic", "--use-mock-keychain",
	"--disable-gpu", "--no-sandbox",
	"--disable-blink-features=AutomationControlled",
	"--window-size=1280,800",
}

// startChrome launches one Chrome bound to this pool's lifecycle. Callers
// hold p.mu, so a wedged binary blocks every getWithProxy until
// chromeStartupTimeout bounds it.
func (p *ChromePool) startChrome(proxyURL string) (*browserHandle, error) {
	binPath, available := findChromeBin()
	if !available {
		return nil, errors.New("no Chrome/Chromium binary found")
	}
	dataDir, err := os.MkdirTemp("", "gbot-minicdp-*")
	if err != nil {
		return nil, fmt.Errorf("chrome startup failed: %w", err)
	}

	args := append([]string{}, chromeArgsPrefix...)
	args = append(args, "--user-data-dir="+dataDir, "--remote-debugging-port=0")
	if proxyURL != "" {
		args = append(args, "--proxy-server="+proxyURL)
	}
	// Force the first page to be blank, instead of the welcome page;
	// --no-first-run doesn't enforce that (chromedp).
	args = append(args, "about:blank")

	cmd := exec.Command(binPath, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = os.RemoveAll(dataDir)
		return nil, fmt.Errorf("chrome startup failed: %w", err)
	}
	// Merged before Start: a separate stderr pipe fd would leak on the
	// failure paths (chromedp's guard).
	cmd.Stderr = cmd.Stdout
	setProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dataDir)
		return nil, fmt.Errorf("chrome startup failed: %w", err)
	}

	// Started before the probe so the process is reaped on every exit path,
	// including probe failure. chromedp: profile files are still being
	// written at Wait's return; the 10ms pause is its
	// unexplained-but-proven workaround.
	reaped := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		time.Sleep(10 * time.Millisecond)
		_ = os.RemoveAll(dataDir)
		close(reaped)
	}()

	wsCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		ws, err := scanDevToolsURL(stdout)
		if err != nil {
			errCh <- err
			return
		}
		wsCh <- ws
	}()

	var wsURL string
	var scanErr error
	select {
	case wsURL = <-wsCh:
	case scanErr = <-errCh:
	case <-time.After(chromeStartupTimeout):
		scanErr = errors.New("websocket url timeout reached")
	}
	if scanErr != nil {
		// Kill errors on an already-dead process; waiting for the reaper
		// also waits for the pipe to close (Wait closes it).
		_ = cmd.Process.Kill()
		<-reaped
		_ = os.RemoveAll(dataDir)
		return nil, fmt.Errorf("chrome startup failed: %w", scanErr)
	}

	u, err := neturl.Parse(wsURL)
	if err != nil {
		_ = cmd.Process.Kill()
		<-reaped
		_ = os.RemoveAll(dataDir)
		return nil, fmt.Errorf("chrome startup failed: %w", err)
	}

	handle := &browserHandle{baseURL: "http://" + u.Host}
	p.cmd = cmd
	p.dataDir = dataDir
	p.baseURL = handle.baseURL
	p.ready = true
	p.proxyURL = proxyURL
	return handle, nil
}

// scanDevToolsURL grabs the websocket address from chrome's startup output,
// returning as soon as it is found — a line-for-line port of chromedp's
// readOutput, including the accumulated output in the EOF error (the only
// diagnostic a wedged binary leaves behind).
func scanDevToolsURL(rc io.ReadCloser) (string, error) {
	prefix := []byte("DevTools listening on")
	var accumulated bytes.Buffer
	bufr := bufio.NewReader(rc)
	for {
		line, err := bufr.ReadBytes('\n')
		if err != nil {
			return "", fmt.Errorf("chrome failed to start:\n%s", accumulated.Bytes())
		}
		if bytes.HasPrefix(line, prefix) {
			// use TrimSpace, to also remove \r on Windows
			return string(bytes.TrimSpace(line[len(prefix):])), nil
		}
		accumulated.Write(line)
	}
}

// findChromeBin probes for a usable browser binary on every call: a cached
// miss would hide a browser installed after the daemon started (the launch
// path re-runs the probe per start, so caching buys microseconds and costs a
// restart). CHROME_PATH (the chrome-launcher/Puppeteer convention) wins when
// it points at a regular executable; a stale value is ignored so PATH still
// gets a say.
func findChromeBin() (string, bool) {
	if p := os.Getenv("CHROME_PATH"); p != "" && isExecutableFile(p) {
		return p, true
	}
	for _, name := range chromePathNames(runtime.GOOS) {
		if p, err := exec.LookPath(name); err == nil {
			return p, true
		}
	}
	for _, p := range chromeFixedPaths(runtime.GOOS) {
		if isExecutableFile(p) {
			return p, true
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Fetch flow: one tab end-to-end per fetch.
// ---------------------------------------------------------------------------

// cdpFetch can be replaced in tests to avoid launching Chrome.
var cdpFetch = realCDPFetch

func realCDPFetch(url string, timeout time.Duration, proxyURL string) (string, error) {
	handle, err := defaultPool.getWithProxy(proxyURL)
	if err != nil {
		return "", fmt.Errorf("chrome not available: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	html, err := fetchViaTab(ctx, handle.baseURL, url)
	if err != nil {
		// Chrome process may have died; reset so next call creates a fresh
		// one — timeouts keep the pool (the browser itself is healthy).
		if ctx.Err() == nil {
			defaultPool.reset()
		}
		return "", fmt.Errorf("cdp fetch %s: %w", url, err)
	}
	if strings.TrimSpace(html) == "" {
		return "", fmt.Errorf("cdp fetch returned empty content for %s", url)
	}
	return html, nil
}

// fetchViaTab runs one tab end-to-end: stealth → UA override → navigate →
// render wait → OuterHTML. Split from realCDPFetch so the fake-browser
// integration test can drive it without a real Chrome. Mirrors the old
// single chromedp.Run action list.
func fetchViaTab(ctx context.Context, baseURL, url string) (string, error) {
	conn, tabID, err := openTab(ctx, baseURL)
	if err != nil {
		return "", err
	}
	// Replaces the old defer cancelWithDeadline(...): WS close is
	// non-blocking and /json/close carries its own deadline, so teardown is
	// bounded by construction.
	defer func() {
		closeTab(baseURL, tabID)
		conn.close()
	}()

	// Stealth: register anti-detection scripts before any page load; a
	// failure warns, not fails (old behavior).
	if script := buildStealthInjectionScript(); script != "" {
		if _, err := conn.call(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": script}); err != nil {
			slog.Warn("web: stealth injection failed", "error", err)
		}
	}

	// UA override: replace HeadlessChrome with Chrome, Linux with Windows.
	// The probe uses Runtime.evaluate; a probe failure skips the override
	// silently (old browser.GetVersion failure path).
	if raw, err := evalValue(ctx, conn, "navigator.userAgent"); err == nil {
		var ua string
		if json.Unmarshal(raw, &ua) == nil && ua != "" {
			ua = disguiseUA(ua)
			if _, err := conn.call(ctx, "Emulation.setUserAgentOverride", map[string]any{
				"userAgent":      ua,
				"acceptLanguage": "en-US,en",
				"platform":       "Win32",
			}); err != nil {
				return "", err
			}
		}
	}

	res, err := conn.call(ctx, "Page.navigate", map[string]any{"url": url})
	if err != nil {
		return "", err
	}
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	if err := json.Unmarshal(res, &nav); err != nil {
		return "", fmt.Errorf("navigate decode: %w", err)
	}
	if nav.ErrorText != "" {
		// Unreachable host / malformed URL surface here, replacing
		// chromedp's Navigate errors.
		return "", fmt.Errorf("navigate %s: %s", url, nav.ErrorText)
	}

	if err := waitForRender(ctx, conn, 200*time.Millisecond, 5*time.Second); err != nil {
		return "", err
	}

	raw, err := evalValue(ctx, conn, "document.documentElement.outerHTML")
	if err != nil {
		return "", err
	}
	var html string
	if err := json.Unmarshal(raw, &html); err != nil {
		return "", fmt.Errorf("outerHTML decode: %w", err)
	}
	return html, nil
}
