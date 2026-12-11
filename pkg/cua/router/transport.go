package router

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/liuy/gbot/pkg/cua/engine"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// transport.go is the dial side: HTTP for remote desktops, in-memory for
// the machine's own. The closer seam lets drop() release the transport's
// idle keep-alive sockets — the SDK transport has no such method; the
// sockets belong to the router's own http.Transport.

// transportCloser is what Dial returns besides the client session: the
// RoundTripper that owns the connections, plus CloseIdleConnections (the
// interface names both because http.RoundTripper alone lacks the method).
type transportCloser interface {
	http.RoundTripper
	CloseIdleConnections()
}

// noopCloser is the in-memory transport's closer: an in-memory transport
// owns no sockets; safe to call twice.
type noopCloser struct{ http.RoundTripper }

func (noopCloser) CloseIdleConnections() {}

// clientVersion is the router's MCP client version: the daemon-embedded
// cua engine's own version (the router is part of that daemon).
const clientVersion = engine.Version

// dialDesktop branches on the sentinel: the machine's own desktop dispatches
// in-process, everything else over streamable HTTP (connect(url)'s remote
// binding; the endpointOf form below).
func dialDesktop(ctx context.Context, d Desktop, localEngine func() (*mcp.Server, func() error, error), connectTimeout time.Duration) (*mcp.ClientSession, transportCloser, string, error) {
	if d.Host == LocalHost {
		return dialInProcess(ctx, localEngine)
	}
	return dialHTTP(ctx, d, connectTimeout)
}

// endpointOf resolves a Desktop's streamable-HTTP endpoint: a Host that is
// already an absolute http(s) URL passes through verbatim (connect(url)'s
// remoteDesktop built it), a bare host[:port] gets the daemon's fixed /cua
// mount (the probe path).
func endpointOf(host string) string {
	if u, err := url.Parse(host); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		return host
	}
	return "http://" + host + "/cua"
}

// tcpKeepAlive is the dialer's probe cadence: a dead peer surfaces at
// seconds-level via TCP keepalive probes instead of riding a call budget to
// its deadline.
const tcpKeepAlive = 15 * time.Second

// tcpProbeTimeout bounds the pre-handshake reachability dial: a dead
// listener answers RST immediately; a dropped SYN times out here, before
// the MCP handshake can multiply per-step waits past the connect budget.
const tcpProbeTimeout = 3 * time.Second

// probeTCP dials the endpoint's host:port and closes immediately — the
// verdict is reachability, not protocol.
func probeTCP(ctx context.Context, endpoint string, timeout time.Duration) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return fmt.Errorf("bad endpoint %q", endpoint)
	}
	d := dialerFor(timeout)
	conn, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

// dialerFor builds the transport's dialer: ConnectTimeout bounds the
// connect, TCP keepalive catches a silently dead peer.
func dialerFor(connectTimeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: connectTimeout, KeepAlive: tcpKeepAlive}
}

// dialHTTP opens the remote engine's streamable-HTTP endpoint. Client
// transport settings: DisableStandaloneSSE (the endpoint answers GET with
// 405, so a standalone SSE stream is a reconnect loop the router must not
// spin), MaxRetries -1 (the router alone owns reconnect/replay policy),
// ResponseHeaderTimeout 0 (the SDK flushes POST headers with the
// first event, i.e. after the handler returns — a header timeout tied to
// ConnectTimeout would abort every call slower than 10s).
func dialHTTP(ctx context.Context, d Desktop, connectTimeout time.Duration) (*mcp.ClientSession, transportCloser, string, error) {
	// TCP reachability probe before the MCP handshake: the SDK's Connect
	// runs initialize/tools-list/GET-stream as separate steps that each
	// wait on their own deadlines, so a silently-dropped port multiplies
	// one timeout into ~25s of handshake stalls. A raw dial gives the
	// deterministic verdict first — RST (nothing listening) fails in
	// sub-second, a drop in probeTimeout — and the handshake then runs
	// against a peer that is actually answering.
	if err := probeTCP(ctx, endpointOf(d.Host), tcpProbeTimeout); err != nil {
		// Bare error: the dialDesktop caller already wraps it in
		// DESKTOP_UNREACHABLE.
		return nil, nil, "", err
	}
	t := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialerFor(connectTimeout).DialContext,
		ResponseHeaderTimeout: 0,
		MaxIdleConnsPerHost:   1,
		IdleConnTimeout:       90 * time.Second,
	}
	client := &http.Client{Transport: t, Timeout: 0}
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpointOf(d.Host),
		HTTPClient:           client,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "gbot-cua-router", Version: clientVersion}, nil).
		Connect(ctx, transport, nil)
	if err != nil {
		return nil, nil, "", err
	}
	// serverInfo.version from the initialize the transport performed.
	version := ""
	if session.InitializeResult() != nil && session.InitializeResult().ServerInfo != nil {
		version = session.InitializeResult().ServerInfo.Version
	}
	return session, t, version, nil
}

// dialInProcess pairs the client with the daemon-embedded engine server
// over mcp.NewInMemoryTransports (net.Pipe — channel-based, so it also
// works inside testing/synctest bubbles). The server Run ends when the
// client session closes (pipe close) — that ends THIS session only. The
// factory's close func is never the client's to run: it hands out the one
// shared engine, and its close releases every snapshot in the store, so a
// connection drop (the stale refresh, a mid-call failure, Close) would
// otherwise retire every agent's element tokens. The daemon's shutdown func
// alone runs it (Instance.CuaShutdown).
func dialInProcess(ctx context.Context, local func() (*mcp.Server, func() error, error)) (*mcp.ClientSession, transportCloser, string, error) {
	if local == nil {
		return nil, nil, "", fmt.Errorf("%s: no local engine in this process", ErrDesktopUnreachable)
	}
	srv, _, err := local()
	if err != nil {
		return nil, nil, "", fmt.Errorf("%s: no local engine in this process", ErrDesktopUnreachable)
	}
	serverCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	mem1, mem2 := mcp.NewInMemoryTransports()
	go func() {
		defer cancel()
		_ = srv.Run(serverCtx, mem2)
	}()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "gbot-cua-router", Version: clientVersion}, nil).
		Connect(ctx, mem1, nil)
	if err != nil {
		cancel()
		return nil, nil, "", err
	}
	version := ""
	if session.InitializeResult() != nil && session.InitializeResult().ServerInfo != nil {
		version = session.InitializeResult().ServerInfo.Version
	}
	return session, noopCloser{}, version, nil
}
