package engine

import "testing"

func TestEngineIdentity(t *testing.T) {
	if Version != "0.1.0" {
		t.Fatalf("Version = %q, want 0.1.0", Version)
	}
	if ServerName != "gbot-cua" {
		t.Fatalf("ServerName = %q, want gbot-cua", ServerName)
	}
}
