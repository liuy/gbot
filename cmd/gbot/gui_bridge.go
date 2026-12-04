package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
)

// The wails desktop window loads the daemon-served wui through wails' own
// asset host. Because the page is proxied rather than wails-built, wails
// never injects its runtime into it — pages get the runtime only by loading
// /wails/runtime.js themselves — so the proxy both forwards requests to the
// loopback daemon and injects a bootstrap that assigns window.wails. That
// global is what the wui's dormant link bridge (web/ui/src/chat.ts) checks
// before handing external http(s) anchors to window.wails.Browser.OpenURL.

// bridgeTargetURL is the dial target for every forwarded request. Loopback,
// not localhost, so the connection never leaves the machine and no Windows
// firewall prompt can appear.
func bridgeTargetURL(wsPort string) string {
	return "http://127.0.0.1:" + wsPort
}

// runtimeBootstrapScript loads the runtime ES module served by wails' own
// asset middleware (/wails/runtime.js is answered before the chain reaches
// this proxy, so it never round-trips to the daemon) and exposes it as
// window.wails. The npm entry's window.wails assignment is what a wails-built
// page gets; this page is daemon-served, so the bootstrap makes the
// assignment explicit rather than leaning on the bundled module's own side
// effect. A module script keeps the page's own inline bundle order intact:
// modules execute after parsing, and the link bridge reads window.wails at
// click time, not at load time.
const runtimeBootstrapScript = `<script type="module">import * as wails from "/wails/runtime.js";window.wails=wails;</script>`

// injectRuntimeBootstrap returns html with the bootstrap inserted right
// after the real opening <head> tag. The single-file build inlines the app
// bundle into head, and that bundle's JS strings embed "</head>"-shaped
// markup, so head-CLOSE anchors corrupt the page; nothing can precede the
// document's real <head> tag. Unchanged when the tag is absent — the page
// then just keeps its dormant bridge.
func injectRuntimeBootstrap(html []byte) []byte {
	tag := bytes.Index(html, []byte("<head"))
	if tag < 0 {
		return html
	}
	gt := bytes.IndexByte(html[tag:], '>')
	if gt < 0 {
		return html
	}
	at := tag + gt + 1
	out := make([]byte, 0, len(html)+len(runtimeBootstrapScript))
	out = append(out, html[:at]...)
	out = append(out, runtimeBootstrapScript...)
	out = append(out, html[at:]...)
	return out
}

// injectRuntimeBootstrapResponse rewrites proxied text/html bodies in place.
// Read errors are returned (not swallowed) so ReverseProxy answers 502
// instead of serving a truncated page.
func injectRuntimeBootstrapResponse(resp *http.Response) error {
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	body = injectRuntimeBootstrap(body)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// bridgeHandler is the asset-host handler: every intercepted
// wails.localhost request is forwarded to the loopback daemon, so the page,
// its assets and its fetch calls behave as if served directly.
//
// The inbound Accept-Encoding header is dropped because the daemon serves
// index.html gzip-compressed and the bootstrap injection needs the plain
// body; with no client header Go's transport re-adds gzip itself and
// transparently decompresses every response it requested.
//
// WebSocket upgrades never arrive here — WebView2 raises
// WebResourceRequested only for file/http/https, so ws:// handshakes bypass
// interception entirely. The window URL carries the daemon's port for that
// reason (see wailsWindowURL): same-origin sockets resolve *.localhost to
// loopback and connect to the daemon directly, with no relay in between.
func bridgeHandler(wsPort string) http.Handler {
	target, err := url.Parse(bridgeTargetURL(wsPort))
	if err != nil {
		slog.Error("wails: bad wsPort for asset proxy", "wsPort", wsPort, "error", err)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "bad proxy target", http.StatusInternalServerError)
		})
	}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Header.Del("Accept-Encoding")
		},
		ModifyResponse: injectRuntimeBootstrapResponse,
	}
}
