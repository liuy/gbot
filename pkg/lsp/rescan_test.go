package lsp

import (
	"context"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"
)

// rescanStub swaps execLookPath for a PATH simulation keyed by binary name;
// values are the paths ScanServers and spawnClient resolve to.
func rescanStub(t *testing.T, onPATH map[string]string) {
	t.Helper()
	orig := execLookPath
	t.Cleanup(func() { execLookPath = orig })
	execLookPath = func(file string) (string, error) {
		if p, ok := onPATH[file]; ok {
			return p, nil
		}
		return "", fs.ErrNotExist
	}
}

func TestRegistry_Rescan_AddsNewServersAndFreezesPrefix(t *testing.T) {
	onPATH := map[string]string{"zserver": "/usr/bin/zserver"}
	rescanStub(t, onPATH)

	specs := []ServerSpec{
		{Name: "zserver", Command: "zserver", FileExts: []string{".z"}, Language: "Z"},
		{Name: "aserver", Command: "aserver", FileExts: []string{".a"}, Language: "A"},
	}
	r := NewRegistry(t.TempDir())
	r.Scan(specs)
	if got := snapshotNames(r); !slices.Equal(got, []string{"zserver"}) {
		t.Fatalf("after boot Scan = %v, want [zserver]", got)
	}

	onPATH["aserver"] = "/usr/bin/aserver"
	added, removed := r.Rescan(specs)

	if len(removed) != 0 {
		t.Errorf("removed = %v, want none", removed)
	}
	if len(added) != 1 || added[0].Name != "aserver" {
		t.Fatalf("added = %v, want exactly [aserver]", added)
	}
	// symbol#N numbering is positional: the boot-time prefix must keep its
	// slots, so name-sorting the merged list (aserver < zserver) is a bug.
	if got := snapshotNames(r); !slices.Equal(got, []string{"zserver", "aserver"}) {
		t.Errorf("specs after Rescan = %v, want append-only [zserver aserver]", got)
	}
	spec, ok := r.SpecForFile("/proj/main.a")
	if !ok || spec.Name != "aserver" {
		t.Errorf("SpecForFile(.a) = (%q, %v), want aserver", spec.Name, ok)
	}

	// Idempotent: a second rescan over the same PATH discovers nothing.
	added2, removed2 := r.Rescan(specs)
	if len(added2) != 0 || len(removed2) != 0 {
		t.Errorf("second Rescan = (%v, %v), want no changes", added2, removed2)
	}
	if got := snapshotNames(r); !slices.Equal(got, []string{"zserver", "aserver"}) {
		t.Errorf("specs after second Rescan = %v, want unchanged", got)
	}
}

func TestRegistry_Rescan_RemovalKeepsLiveClient(t *testing.T) {
	onPATH := map[string]string{"dyingserver": "/usr/bin/dyingserver"}
	rescanStub(t, onPATH)

	spec := ServerSpec{Name: "dyingserver", Command: "dyingserver", FileExts: []string{".d"}, Language: "D"}
	r := NewRegistry(t.TempDir())
	r.Scan([]ServerSpec{spec})

	c, _, cleanup := newInProcessServer(t)
	defer cleanup()
	r.InjectClientInRoot("dyingserver", r.DefaultRoot(), spec, c)

	delete(onPATH, "dyingserver")
	added, removed := r.Rescan([]ServerSpec{spec})

	if len(added) != 0 {
		t.Errorf("added = %v, want none", added)
	}
	if len(removed) != 1 || removed[0].Name != "dyingserver" {
		t.Fatalf("removed = %v, want exactly [dyingserver]", removed)
	}
	if r.HasExtension(".d") {
		t.Error("HasExtension(.d) = true after removal, want false: the vanished spec must leave routing")
	}
	if _, ok := r.SpecForFile("/proj/main.d"); ok {
		t.Error("SpecForFile(.d) still resolves after the spec was removed")
	}
	if got := snapshotNames(r); len(got) != 0 {
		t.Errorf("specs after removal = %v, want empty", got)
	}
	// Routing is gone but the running process serves until natural death: the
	// Dead-channel eviction goroutine reaps it, and a respawn attempt dies at
	// lookpath on its own. Killing it here would sever in-flight requests.
	r.mu.RLock()
	live, ok := r.live[clientKey{"dyingserver", r.rootDir}]
	r.mu.RUnlock()
	if !ok || live != c {
		t.Fatalf("live client evicted by Rescan (present=%v, same=%v)", ok, live == c)
	}
	if !c.IsAlive() {
		t.Error("Rescan killed the live client")
	}
}

func TestRegistry_Rescan_ExtFirstWins(t *testing.T) {
	onPATH := map[string]string{"firstls": "/usr/bin/firstls"}
	rescanStub(t, onPATH)

	specs := []ServerSpec{
		{Name: "firstls", Command: "firstls", FileExts: []string{".f"}, Language: "F"},
		{Name: "secondls", Command: "secondls", FileExts: []string{".f"}, Language: "F"},
	}
	r := NewRegistry(t.TempDir())
	r.Scan(specs)

	onPATH["secondls"] = "/usr/bin/secondls"
	added, _ := r.Rescan(specs)
	if len(added) != 1 || added[0].Name != "secondls" {
		t.Fatalf("added = %v, want exactly [secondls]", added)
	}
	// Mid-session the existing routing is baked into client references and the
	// rendered server list — a newly seen spec must not steal an owned ext
	// (Scan's last-wins is boot-only semantics).
	spec, ok := r.SpecForFile("/proj/main.f")
	if !ok || spec.Name != "firstls" {
		t.Errorf("SpecForFile(.f) = (%q, %v), want firstls to keep the ext", spec.Name, ok)
	}
	if got := snapshotNames(r); !slices.Equal(got, []string{"firstls", "secondls"}) {
		t.Errorf("specs = %v, want [firstls secondls]", got)
	}
}

func TestRegistry_Rescan_ReleasesLock(t *testing.T) {
	rescanStub(t, map[string]string{"ls": "/usr/bin/ls"})
	r := NewRegistry(t.TempDir())
	r.Rescan([]ServerSpec{{Name: "ls", Command: "ls", FileExts: []string{".l"}, Language: "L"}})
	// A Rescan that forgets r.mu.Unlock() deadlocks every later registry call,
	// so the release is probed with a bounded acquire instead of hanging tests
	// that follow.
	if !r.mu.TryRLock() {
		t.Fatal("r.mu still held after Rescan returned")
	}
	r.mu.RUnlock()
}

func TestRegistry_Rescan_RemovalOnlyDropsOwnExts(t *testing.T) {
	onPATH := map[string]string{
		"sls": "/usr/bin/sls",
		"tls": "/usr/bin/tls",
	}
	rescanStub(t, onPATH)
	// Two specs share .x; Scan's last-wins gives tls the routing, so removing
	// sls later must not drop .x — the delete may only take extensions whose
	// current owner is the vanished spec itself.
	specs := []ServerSpec{
		{Name: "sls", Command: "sls", FileExts: []string{".x"}, Language: "S"},
		{Name: "tls", Command: "tls", FileExts: []string{".x"}, Language: "T"},
	}
	r := NewRegistry(t.TempDir())
	r.Scan(specs)

	delete(onPATH, "sls")
	_, removed := r.Rescan(specs)
	if len(removed) != 1 || removed[0].Name != "sls" {
		t.Fatalf("removed = %v, want exactly [sls]", removed)
	}
	spec, ok := r.SpecForFile("/proj/f.x")
	if !ok || spec.Name != "tls" {
		t.Errorf("SpecForFile(.x) = (%q, %v), want tls to keep the ext after sls uninstalls", spec.Name, ok)
	}
	if got := snapshotNames(r); !slices.Equal(got, []string{"tls"}) {
		t.Errorf("specs = %v, want [tls]", got)
	}
}

func TestRegistry_Rescan_DeduplicatesByName(t *testing.T) {
	rescanStub(t, map[string]string{"dupls": "/usr/bin/dupls"})
	// A misconfigured spec list naming the same server twice must still yield
	// one registry entry — Rescan keys everything on Name.
	specs := []ServerSpec{
		{Name: "dupls", Command: "dupls", FileExts: []string{".d1"}, Language: "D"},
		{Name: "dupls", Command: "dupls", FileExts: []string{".d2"}, Language: "D"},
	}
	r := NewRegistry(t.TempDir())
	added, _ := r.Rescan(specs)
	if len(added) != 1 || added[0].Name != "dupls" {
		t.Fatalf("added = %v, want exactly one dupls", added)
	}
	if r.NumServers() != 1 {
		t.Errorf("NumServers = %d, want 1", r.NumServers())
	}
	if !r.HasExtension(".d1") || r.HasExtension(".d2") {
		t.Errorf("exts after dedupe: .d1=%v .d2=%v, want first-occurrence-wins: the duplicate entry is skipped whole, exts included", r.HasExtension(".d1"), r.HasExtension(".d2"))
	}
}

func TestRegistry_ForFileInRoot_LazyRescanSelfHeals(t *testing.T) {
	onPATH := map[string]string{}
	rescanStub(t, onPATH)

	r := NewRegistry(t.TempDir())
	r.Scan([]ServerSpec{{Name: "clangd", Command: "clangd", FileExts: []string{".cc"}, Language: "C"}})
	if r.NumServers() != 0 {
		t.Fatalf("NumServers = %d, want 0 (clangd not installed at boot)", r.NumServers())
	}

	// clangd is installed after boot; the request must route into a spawn
	// attempt against the freshly found spec instead of failing the ext lookup.
	// The fake path is not executable, so the observable self-heal is a spawn
	// error naming clangd — not the "no lsp server" extToSpec miss.
	onPATH["clangd"] = "/gbot-nonexistent-dir/clangd"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := r.ForFileInRoot(ctx, "/proj/main.cc", r.DefaultRoot())
	if err == nil {
		t.Fatal("expected spawn failure for the non-executable fake path")
	}
	if strings.Contains(err.Error(), "no lsp server") {
		t.Fatalf("err = %q, want routing past the extToSpec miss into a spawn attempt", err)
	}
	if !strings.Contains(err.Error(), "clangd") {
		t.Errorf("err = %q, want the newly discovered clangd in the spawn error", err)
	}
	if !r.HasExtension(".cc") {
		t.Error("HasExtension(.cc) = false after lazy rescan, want true")
	}
}

func TestRegistry_ForFileInRoot_LazyRescanStillMissKeepsError(t *testing.T) {
	rescanStub(t, map[string]string{})

	r := NewRegistry(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := r.ForFileInRoot(ctx, "/proj/main.py", r.DefaultRoot())
	if err == nil {
		t.Fatal("expected the no-server error")
	}
	want := `no lsp server for file extension ".py" (path: /proj/main.py)`
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}
	if r.NumServers() != 0 {
		t.Errorf("NumServers = %d, want 0: a rescan that finds nothing must not invent specs", r.NumServers())
	}
}
