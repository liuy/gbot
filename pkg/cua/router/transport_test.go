package router

import (
	"context"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// endpointOf resolves the streamable endpoint: an absolute http(s) URL passes
// through verbatim (connect(url)'s remoteDesktop built it), everything else —
// a bare host:port, a wrong-scheme URL, a parse error, a schemeless host —
// wraps onto the daemon's fixed /cua mount over http.
func TestEndpointOf(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{"box:9000", "http://box:9000/cua"},
		{"127.0.0.1:9000", "http://127.0.0.1:9000/cua"},
		{"http://box:9000/cua", "http://box:9000/cua"},
		{"http://box:9000", "http://box:9000"},
		{"https://box:9000/sub/", "https://box:9000/sub/"}, // absolute URLs pass through verbatim (no trim — remoteDesktop trims)
		{"ftp://box/x", "http://ftp://box/x/cua"},
		{"http://", "http://http:///cua"},
		{"%zz", "http://%zz/cua"},
	} {
		if got := endpointOf(tc.host); got != tc.want {
			t.Fatalf("endpointOf(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
}

// dialInProcess's guard rails: a nil factory is the coded
// DESKTOP_UNREACHABLE (never a panic, never a silent nil session), and a
// successful dial surfaces the server's initialize version.
func TestDialInProcessNilLocalAndVersion(t *testing.T) {
	session, closer, version, err := dialInProcess(context.Background(), nil)
	if err == nil || err.Error() != "DESKTOP_UNREACHABLE: no local engine in this process" {
		t.Fatalf("nil local dial err = %v, want the coded refusal", err)
	}
	if session != nil || closer != nil || version != "" {
		t.Fatalf("nil local dial = %v %v %q, want all zero", session, closer, version)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "v-server", Version: "7.7.7"}, nil)
	session, closer, version, err = dialInProcess(context.Background(), func() (*mcp.Server, func() error, error) {
		return srv, func() error { return nil }, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close(); closer.CloseIdleConnections() })
	if version != "7.7.7" {
		t.Fatalf("in-process initialize version = %q, want the server's 7.7.7", version)
	}
}

// A malformed endpoint (no host) refuses the probe before any dial — the
// guard is unreachable through real wiring today (connect validates u.Host
// at the boundary), pinned so a future refactor keeps the refusal.
func TestProbeTCPBadEndpoint(t *testing.T) {
	if err := probeTCP(context.Background(), "http:///cua", time.Second); err == nil {
		t.Fatal("a hostless endpoint must refuse the probe")
	}
}
