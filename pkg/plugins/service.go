package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/utils"
)

const (
	labelPlugin  = "gbot.plugin"
	labelService = "gbot.service"
	labelProject = "com.docker.compose.project"

	stateMissing   = "missing"
	stateNoDocker  = "no-docker"
	stateNoCompose = "no-compose"
	statePulling   = "pulling"
	stateStarting  = "starting"
	stateReady     = "ready"
	stateCrashed   = "crashed"
	stateStopped   = "stopped"

	lifecycleManaged = "managed"
	lifecycleDetach  = "detach"

	defaultProjectPrefix = "gbot-plugin-"
	upWaitTimeout        = "300"
)

// Timers are package vars so tests can shorten them. The health client's
// deadline is per GET: a busy-but-healthy process answering in 3s must not be
// killed by a 2s deadline, which is why a timeout is not respawn evidence.
var (
	serviceStartTimeout  = 120 * time.Second
	serviceHealthPoll    = 250 * time.Millisecond
	serviceHealthTimeout = 2 * time.Second
	serviceStopGrace     = 5 * time.Second
)

// ServiceState is what the protocol host (host.serviceState) and the card see
// for one managed service.
type ServiceState struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	HostPort  int    `json:"hostPort,omitempty"`
	ProxyPort int    `json:"proxyPort,omitempty"`
	Error     string `json:"error,omitempty"`
	// Env is the resolved env the process runs with; only the ready frame
	// carries it and only the protocol module reads it (it strips it before the card).
	Env map[string]string `json:"env,omitempty"`
	// RSS is the live process's resident set, stamped from /proc when the row
	// holds one (0 on Windows and for a dead process — omitted by the JSON
	// tag either way). StartedAt is the process's start in unix seconds, the
	// uptime anchor for a card that polls.
	RSS       uint64 `json:"rssBytes,omitempty"`
	StartedAt int64  `json:"startedAt,omitempty"`
}

type serviceRuntime struct {
	spec    *ServiceSpec
	state   ServiceState
	proxy   *ConsoleProxy
	serving bool
	proc    *serviceProc
}

type pluginRuntime struct {
	pieces   *PluginPieces
	services map[string]*serviceRuntime
}

// pendingJob is one drain job. An all-job (all=true) sweeps, stops tracked
// plugins absent from its snapshot (nil = stop everything tracked) and
// reconciles every piece; svcJobs are per-service operations, run after the
// all-job part so they always see the rows the snapshot left behind.
type pendingJob struct {
	all     bool
	pieces  []*PluginPieces
	svcJobs []*serviceJob
}

// serviceJob is one Restart or per-service Stop, executed by the drain so it
// serializes against the reconciles touching the same rows.
type serviceJob struct {
	plugin, id string
	stop       bool
}

// ManagerOpts carries the compose naming, the container user and the data
// roots (DataDir: the plugins data root, CacheDir: the cache root). The roots
// are consumed in NewServiceManager and never again: the drain goroutine
// outlives the caller, and a per-call os.UserHomeDir() lands a reconcile's
// writes in whatever HOME is current when it runs — a test cleanup restoring
// HOME sent a TempDir path into the production state.json. Empty roots mean
// the HOME lookup runs once, in the constructor; tests pass theirs explicitly.
type ManagerOpts struct {
	ProjectPrefix string
	UID, GID      int
	DataDir       string
	CacheDir      string
}

var ErrReconcileInFlight = errors.New("plugins: service reconcile already in progress")

// Manager reconciles declared services: a binary spec as a local process, an
// image spec with docker compose. Lock rule: m.mu guards the managed tree,
// rt.state/pieces/proxy/serving/proc, pending/running/drainCancel/closed and
// nothing else. Docker calls, process spawns, health probes, downloads, disk
// I/O, proxy methods and onState run with mu released, because
// host.serviceState -> State() runs on the goja loop and must never wait on a
// download or a docker pull. Only the goroutine holding `running` writes rt
// fields, always under mu — except the exit goroutine of a service's process,
// which clears svc.proc and emits under mu: the one writer outside the drain.
type Manager struct {
	mu       sync.Mutex
	runner   CommandRunner
	opts     ManagerOpts
	listenFn func(preferred int) (*ConsoleProxy, error)
	// pluginsDirFn is resolved per call on purpose, unlike the roots: it
	// returns an error this error-less constructor could not surface, and it
	// only feeds the read-only orphan scan, so no write can land under a
	// foreign HOME through it.
	pluginsDirFn func() (string, error)
	managed      map[string]*pluginRuntime
	onState      func(plugin string, st ServiceState)
	pending      *pendingJob
	running      bool
	drainCancel  context.CancelFunc
	closed       bool
}

// NewServiceManager builds a Manager over runner. The data roots are resolved
// once here — opts first, else the HOME lookup — and never again: only this
// constructor is guaranteed to run under the caller's HOME, while the drain
// goroutine it starts can run after a test restored the real one. Tests pass
// their roots through opts explicitly.
func NewServiceManager(runner CommandRunner, opts ManagerOpts) *Manager {
	if opts.ProjectPrefix == "" {
		opts.ProjectPrefix = defaultProjectPrefix
	}
	if opts.UID == 0 {
		opts.UID = os.Getuid()
	}
	if opts.GID == 0 {
		opts.GID = os.Getgid()
	}
	if opts.DataDir == "" {
		opts.DataDir = pluginDataRoot()
	}
	if opts.CacheDir == "" {
		opts.CacheDir = CacheDir()
	}
	return &Manager{
		runner:       runner,
		opts:         opts,
		listenFn:     ListenConsoleProxy,
		pluginsDirFn: PluginsDir,
		managed:      map[string]*pluginRuntime{},
	}
}

// dataDir is PluginDataDir against the root captured at construction: no HOME
// read, so a late drain cannot land a write under whatever HOME is current.
func (m *Manager) dataDir(plugin string) string {
	return filepath.Join(m.opts.DataDir, plugin)
}

// cacheDir is CacheDir against the captured root, for the same reason.
func (m *Manager) cacheDir() string {
	return m.opts.CacheDir
}

// healedState reads the service's state.json with a foreign volumeFrom
// dropped (dropForeignVolumeFrom); ok=false for a missing or unreadable file.
// The state file is plugin-level, so no service id participates here.
func (m *Manager) healedState(plugin string) (serviceStateFile, bool) {
	dataDir := m.dataDir(plugin)
	st, err := readServiceState(dataDir)
	if err != nil {
		return serviceStateFile{}, false
	}
	return dropForeignVolumeFrom(plugin, dataDir, st), true
}

// OnState registers the per-change callback. Called without m.mu held.
func (m *Manager) OnState(fn func(plugin string, st ServiceState)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onState = fn
}

func (m *Manager) project(plugin string) string { return m.opts.ProjectPrefix + plugin }

// ---------------------------------------------------------------------------
// Synchronous entry points (tests and integration); production uses the
// *Async forms. All of them refuse to interleave with the drain.
// ---------------------------------------------------------------------------

// Reconcile reconciles one plugin now.
func (m *Manager) Reconcile(ctx context.Context, p *PluginPieces) error {
	ctx, ok := m.beginSync(ctx)
	if !ok {
		return ErrReconcileInFlight
	}
	defer m.endSync()
	return m.reconcileOne(ctx, p)
}

// ReconcileAll sweeps orphan containers, stops tracked plugins that are gone
// from pieces, then reconciles every piece.
func (m *Manager) ReconcileAll(ctx context.Context, pieces []*PluginPieces) error {
	ctx, ok := m.beginSync(ctx)
	if !ok {
		return ErrReconcileInFlight
	}
	defer m.endSync()
	m.runJob(ctx, &pendingJob{all: true, pieces: pieces})
	return nil
}

// Stop brings a plugin's services down without emitting states.
func (m *Manager) Stop(ctx context.Context, plugin string) error {
	ctx, ok := m.beginSync(ctx)
	if !ok {
		return ErrReconcileInFlight
	}
	defer m.endSync()
	m.stopPlugin(ctx, plugin)
	return nil
}

// ---------------------------------------------------------------------------
// Per-service control: Restart and one-service Stop, queued onto the drain so
// they serialize with the reconciles touching the same rows.
// ---------------------------------------------------------------------------

// Restart stops one service's running process (its whole group) and brings it
// up again through the reconcile path, so a rewritten args file takes effect.
// Idempotent: a row without a running process goes straight to the spawn —
// the same as Start. The job runs on the drain goroutine, so the error return
// covers only the queueing (a closed manager, an unknown service); a failed
// spawn surfaces as the crashed state on the usual channel.
func (m *Manager) Restart(plugin, id string) error {
	return m.queueServiceJob(&serviceJob{plugin: plugin, id: id})
}

// StopService stops one service's process and marks the row stopped, keeping
// its data whatever keepData says: this is the "the config no longer wants a
// running serve" path, and the models on disk must survive it.
func (m *Manager) StopService(plugin, id string) error {
	return m.queueServiceJob(&serviceJob{plugin: plugin, id: id, stop: true})
}

// queueServiceJob validates and queues one per-service job. A pending
// all-job keeps its queued service jobs when a newer snapshot supersedes it —
// a queued restart must survive a reload, and it stays ordered after whatever
// reconcile lands first.
func (m *Manager) queueServiceJob(j *serviceJob) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("plugins: service manager is closed")
	}
	rt := m.managed[j.plugin]
	if rt == nil || rt.services[j.id] == nil {
		return fmt.Errorf("plugins: service %s/%s is not managed", j.plugin, j.id)
	}
	if m.pending == nil {
		m.pending = &pendingJob{}
	}
	m.pending.svcJobs = append(m.pending.svcJobs, j)
	m.pumpLocked()
	return nil
}

// runServiceJob executes one queued Restart or per-service Stop.
func (m *Manager) runServiceJob(ctx context.Context, j *serviceJob) {
	svc := m.row(j.plugin, j.id)
	if svc == nil {
		return // forgotten between queueing and running
	}
	m.stopRow(ctx, j.plugin, j.id, svc)
	if j.stop {
		m.emit(ctx, j.plugin, svc, ServiceState{ID: j.id, State: stateStopped})
		return
	}
	// The pieces of the last reconcile are the spawn spec's source: the
	// manifest on disk may have changed underneath without a reconcile.
	m.mu.Lock()
	var p *PluginPieces
	if rt := m.managed[j.plugin]; rt != nil {
		p = rt.pieces
	}
	m.mu.Unlock()
	if p == nil || p.Manifest == nil || p.Manifest.Services[j.id] == nil {
		slog.Warn("plugins: service restart skipped, no current declaration", "plugin", j.plugin, "service", j.id)
		return
	}
	if err := m.reconcileService(ctx, p, j.id); err != nil {
		slog.Warn("plugins: service restart failed", "plugin", j.plugin, "service", j.id, "error", err)
	}
}

func (m *Manager) beginSync(ctx context.Context) (context.Context, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.running {
		return nil, false
	}
	m.running = true
	syncCtx, cancel := context.WithCancel(ctx)
	m.drainCancel = cancel
	return syncCtx, true
}

func (m *Manager) endSync() {
	m.mu.Lock()
	m.running = false
	m.drainCancel = nil
	m.pumpLocked()
	m.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Asynchronous entry points: jobs executed by one drain goroutine.
// ---------------------------------------------------------------------------

// ReconcileAllAsync queues one all-job (sweep + stopTrackedNotIn + every
// piece); the whole job runs inside the drain. One slot, not a queue: a
// waiting all-job's snapshot is replaced, because a later all-job's snapshot
// supersedes the earlier one's (a nil snapshot included). Service jobs queued
// while a snapshot waited ride along and run after it.
func (m *Manager) ReconcileAllAsync(pieces []*PluginPieces) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	var svc []*serviceJob
	if m.pending != nil {
		svc = m.pending.svcJobs
	}
	m.pending = &pendingJob{all: true, pieces: pieces, svcJobs: svc}
	m.pumpLocked()
}

func (m *Manager) pumpLocked() {
	if m.running || m.closed || m.pending == nil {
		return
	}
	m.running = true
	ctx, cancel := context.WithCancel(context.Background())
	m.drainCancel = cancel
	go m.drain(ctx)
}

func (m *Manager) drain(ctx context.Context) {
	for {
		m.mu.Lock()
		job := m.pending
		m.pending = nil
		if job == nil {
			m.running = false
			m.drainCancel = nil
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		if ctx.Err() != nil {
			return // Close() cancelled us; nothing else may be queued.
		}
		m.runJob(ctx, job)
	}
}

func (m *Manager) runJob(ctx context.Context, job *pendingJob) {
	if job.all {
		m.sweepOrphans(ctx, job.pieces)
		m.stopTrackedNotIn(ctx, job.pieces)
		for _, p := range job.pieces {
			if err := m.reconcileOne(ctx, p); err != nil {
				slog.Warn("plugins: service reconcile failed", "plugin", pieceName(p), "error", err)
			}
		}
	}
	for _, j := range job.svcJobs {
		m.runServiceJob(ctx, j)
	}
}

func pieceName(p *PluginPieces) string {
	if p == nil {
		return ""
	}
	return p.Name
}

// ---------------------------------------------------------------------------
// Queries (never block on I/O)
// ---------------------------------------------------------------------------

// State returns the last reported state of one service. A tracked plugin's
// service that has not reported yet reads as "starting". A live process's RSS
// and start stamp are composed in fresh on every read: the card polls through
// here, and a number frozen at emit time would be stale within seconds.
func (m *Manager) State(plugin, id string) (ServiceState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.managed[plugin]
	if rt == nil {
		return ServiceState{}, false
	}
	svc := rt.services[id]
	if svc == nil || svc.state.State == "" {
		return ServiceState{ID: id, State: stateStarting}, true
	}
	st := svc.state
	if svc.proc != nil {
		st.StartedAt = svc.proc.startedAt.Unix()
		if rss, ok := procStatusRSS(svc.proc.pid); ok {
			st.RSS = uint64(rss)
		}
	}
	return st, true
}

// Pieces returns the pieces the plugin was last reconciled with.
func (m *Manager) Pieces(plugin string) (*PluginPieces, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.managed[plugin]
	if rt == nil || rt.pieces == nil {
		return nil, false
	}
	return rt.pieces, true
}

// McpServers re-reads the plugin's MCP block against the secrets and
// state.json now on disk; nil for an untracked plugin.
func (m *Manager) McpServers(plugin string) map[string]mcp.ScopedMcpServerConfig {
	p, ok := m.Pieces(plugin)
	if !ok {
		return nil
	}
	return p.ResolveMcpServers()
}

// Close cancels the drain (an in-flight download, health wait or docker
// command fails with ctx), stops every tracked process, closes every proxy
// listener and drops queued jobs. Containers are left running; data stays.
// Idempotent.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	cancel := m.drainCancel
	m.drainCancel = nil
	m.pending = nil
	var proxies []*ConsoleProxy
	var procs []*serviceProc
	for _, rt := range m.managed {
		for _, svc := range rt.services {
			if svc.proxy != nil {
				proxies = append(proxies, svc.proxy)
				svc.proxy = nil
				svc.serving = false
			}
			if svc.proc != nil {
				// A detach service outlives the daemon: the row drops the
				// handle but the process keeps serving, and the next boot's
				// health probe registers it off the persisted port.
				if svc.spec.Lifecycle != lifecycleDetach {
					procs = append(procs, svc.proc)
				}
				svc.proc = nil
			}
		}
	}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, p := range proxies {
		_ = p.Close()
	}
	for _, p := range procs {
		stopProc(p, serviceStopGrace)
	}
}

// ---------------------------------------------------------------------------
// Reconcile
// ---------------------------------------------------------------------------

// emit is the only way a state reaches listeners: dedupe on the whole
// struct, write under mu, notify outside mu and never after Close()/cancel
// (the daemon is exiting and the module loop may already be gone). The
// emitted state is the Manager's canonical one — no live process facts
// (RSS, start stamp), which live only in the State() query: a hot-path
// re-reconcile of an unchanged service must dedupe to silence, and a fresh
// RSS read would defeat that on every pass.
func (m *Manager) emit(ctx context.Context, plugin string, rt *serviceRuntime, st ServiceState) {
	m.mu.Lock()
	if reflect.DeepEqual(rt.state, st) {
		m.mu.Unlock()
		return
	}
	rt.state = st
	silent := m.closed || ctx.Err() != nil
	fn := m.onState
	m.mu.Unlock()
	if silent || fn == nil {
		return
	}
	fn(plugin, st)
}

func (m *Manager) emitAll(ctx context.Context, plugin string, ids []string, st ServiceState) {
	for _, id := range ids {
		st.ID = id
		m.emit(ctx, plugin, m.row(plugin, id), st)
	}
}

func (m *Manager) row(plugin, id string) *serviceRuntime {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.managed[plugin].services[id]
}

// reconcileOne is the per-plugin algorithm. Only the goroutine holding
// `running` calls it.
func (m *Manager) reconcileOne(ctx context.Context, p *PluginPieces) error {
	if p == nil || p.Manifest == nil {
		return nil
	}
	plugin := p.Name
	m.mu.Lock()
	rt := m.managed[plugin]
	if rt == nil {
		rt = &pluginRuntime{services: map[string]*serviceRuntime{}}
		m.managed[plugin] = rt
	}
	rt.pieces = p
	// Rows exist before any state so Stop has somewhere to write "stopped".
	for id, spec := range p.Manifest.Services {
		if svc := rt.services[id]; svc != nil {
			svc.spec = spec
		} else {
			rt.services[id] = &serviceRuntime{spec: spec, state: ServiceState{ID: id}}
		}
	}
	m.mu.Unlock()
	ids := slices.Sorted(maps.Keys(p.Manifest.Services))

	if err := m.preparePlugin(ctx, plugin, p, ids); err != nil {
		return err
	}

	// Docker is required only by the plugin's container-shaped services: the
	// probes run when any is declared, and a missing daemon or compose fails
	// exactly those, never the plugin's process services.
	var containerIDs []string
	for _, id := range ids {
		if p.Manifest.Services[id].Image != "" {
			containerIDs = append(containerIDs, id)
		}
	}
	if len(containerIDs) > 0 {
		if _, stderr, err := m.runner.Run(ctx, "docker", "info", "--format", "{{.ServerVersion}}"); err != nil {
			m.emitAll(ctx, plugin, containerIDs, ServiceState{State: stateNoDocker, Error: cmdFailure(stderr, err).Error()})
			return nil
		}
		if _, stderr, err := m.runner.Run(ctx, "docker", "compose", "version", "--short"); err != nil {
			m.emitAll(ctx, plugin, containerIDs, ServiceState{State: stateNoCompose, Error: cmdFailure(stderr, err).Error()})
			return nil
		}
	}

	var firstErr error
	for _, id := range ids {
		if err := m.reconcileService(ctx, p, id); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// preparePlugin prepares the plugin as a whole before any service: directories
// first (generateSecret is O_EXCL and never creates them), then the secrets,
// then the data dirs (binary) and bind-mount sources (image). A failure here
// is a local misconfiguration, so it is reported before anything is downloaded,
// spawned or pulled.
func (m *Manager) preparePlugin(ctx context.Context, plugin string, p *PluginPieces, ids []string) error {
	dataDir := m.dataDir(plugin)
	err := errors.Join(
		os.MkdirAll(dataDir, 0o700),
		os.MkdirAll(filepath.Join(dataDir, "secrets"), 0o700),
	)
	if err == nil {
		err = ensureSecrets(dataDir, p.Manifest.SecretRefs())
	}
	for _, id := range ids {
		if err != nil {
			break
		}
		spec := p.Manifest.Services[id]
		if spec.Binary != nil {
			_, err = m.prepareDataDir(plugin, id, spec)
		} else {
			err = m.prepareVolume(plugin, p, id)
		}
	}
	if err != nil {
		m.emitAll(ctx, plugin, ids, ServiceState{State: stateCrashed, Error: err.Error()})
		return fmt.Errorf("plugins: service %s: %w", plugin, err)
	}
	return nil
}

// dataDirPath is the service's data dir under the plugin data dir, ""
// when the manifest declares none.
func (m *Manager) dataDirPath(plugin, id string, spec *ServiceSpec) string {
	if spec == nil || spec.DataDir == "" {
		return ""
	}
	return filepath.Join(m.dataDir(plugin), spec.DataDir)
}

// prepareDataDir checks the data dir is inside the plugin data dir before
// creating it: a symlinked ancestor would otherwise let the creation land
// outside (the manifest check is lexical only). The final component may not
// be a symlink even when it points inside.
func (m *Manager) prepareDataDir(plugin, id string, spec *ServiceSpec) (string, error) {
	dir := m.dataDirPath(plugin, id, spec)
	if dir == "" {
		return "", nil
	}
	dataDir := m.dataDir(plugin)
	if _, ok := resolveWithin(dataDir, dir); !ok {
		return "", fmt.Errorf("service %s: dataDir must be inside %s", id, dataDir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("service %s: create dataDir: %w", id, err)
	}
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("service %s: dataDir must not be a symbolic link", id)
	}
	return dir, nil
}

// volumeSource resolves one service's bind-mount source path against the
// Manager's captured roots.
func (m *Manager) volumeSource(plugin string, p *PluginPieces, id string) string {
	spec := p.Manifest.Services[id]
	if spec == nil || spec.Volume == nil {
		return ""
	}
	return substitutePluginVars(spec.Volume.From, p.RootPath, m.dataDir(plugin), m.cacheDir(), WebProxy())
}

// prepareVolume checks the bind-mount source is inside the plugin data dir
// before creating it: a symlinked ancestor would otherwise let the creation
// land outside (the manifest check is lexical only). The final component may
// not be a symlink even when it points inside.
func (m *Manager) prepareVolume(plugin string, p *PluginPieces, id string) error {
	from := m.volumeSource(plugin, p, id)
	if from == "" {
		return nil
	}
	dataDir := m.dataDir(plugin)
	if _, ok := resolveWithin(dataDir, from); !ok {
		return fmt.Errorf("service %s: volume.from must be inside %s", id, dataDir)
	}
	if err := os.MkdirAll(from, 0o700); err != nil {
		return fmt.Errorf("service %s: create volume.from: %w", id, err)
	}
	if fi, err := os.Lstat(from); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("service %s: volume.from must not be a symbolic link", id)
	}
	return nil
}

// freeLoopbackPort reserves an ephemeral port and releases it again: the
// service binds it a moment later; a lost race ends as a crashed exit.
func freeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("plugins: reserve loopback port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return 0, fmt.Errorf("plugins: release loopback port: %w", err)
	}
	return port, nil
}

var serviceHealthClient = &http.Client{Timeout: serviceHealthTimeout}

// probeResult is what one health GET established about the process.
type probeResult int

const (
	probeErr probeResult = iota // transport failure: timeout, refused, reset
	probeOK                     // HTTP 200
	probeBad                    // any other status
)

// probeHealth answers OK only on 200. A non-200 is the process's own verdict
// (respawn evidence on the hot path); a transport failure is not: a process
// that closes its listener is left alone until it exits or the next stop.
func probeHealth(port int, path string) (probeResult, error) {
	resp, err := serviceHealthClient.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		return probeErr, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return probeBad, nil
	}
	return probeOK, nil
}

// reconcileService routes one service by its declared kind: a binary spec
// runs as a local process, an image spec is brought up with docker compose.
func (m *Manager) reconcileService(ctx context.Context, p *PluginPieces, id string) error {
	if p.Manifest.Services[id].Binary != nil {
		return m.reconcileProcService(ctx, p, id)
	}
	return m.reconcileComposeService(ctx, p, id)
}

// reconcileProcService is ensureRunning: a live process that answers the
// health probe stays; anything else is stopped and spawned again. Errors are
// reported as the crashed terminal state and returned for the caller's log.
func (m *Manager) reconcileProcService(ctx context.Context, p *PluginPieces, id string) error {
	plugin := p.Name
	spec := p.Manifest.Services[id]
	svc := m.row(plugin, id)
	dataDirPath := m.dataDirPath(plugin, id, spec)

	m.mu.Lock()
	proc := svc.proc
	proxyPort := 0
	if svc.proxy != nil {
		proxyPort = svc.proxy.Port
	}
	m.mu.Unlock()
	if proc != nil && recordAlive(proc) {
		result, probeFailure := probeHealth(proc.port, spec.Health)
		switch result {
		case probeOK:
			env, err := resolveServiceEnv(m.dataDir(plugin), id, spec, proc.port, proxyPort, dataDirPath)
			if err != nil {
				// A running healthy process with an unreadable secret is a config
				// error the user must see; the process itself is left alone.
				m.emit(ctx, plugin, svc, ServiceState{ID: id, State: stateCrashed, Error: err.Error()})
				return err
			}
			return m.finishReady(ctx, plugin, id, spec, svc, proc.port, proxyPort, dataDirPath, "", env)
		case probeErr:
			slog.Warn("plugins: service health probe failed; process left alone", "plugin", plugin, "service", id, "error", probeFailure)
			return nil
		case probeBad:
			// The process's own verdict: respawn below.
		}
	} else if proc != nil && proc.cmd == nil {
		// A registered record has no cmd and no exit goroutine, so nobody
		// spoke for its death: the hot pass that notices the gone pid reports
		// it the way onProcExit would have, before the respawn below says
		// starting. A spawned record in this spot is the exit goroutine's
		// news, not this pass's.
		m.emit(ctx, plugin, svc, ServiceState{ID: id, State: stateCrashed, Error: fmt.Sprintf("registered pid %d is gone", proc.pid)})
	}
	m.stopRow(ctx, plugin, id, svc)

	// The binary comes from disk or not at all: the installer (Windows) or
	// make install both put it in ~/.gbot/bin, never the daemon. The check
	// sits before the proxy creation so a missing binary leaves no listener
	// to clean up.
	binPath := spec.Binary.Path(runtime.GOOS)
	if _, err := os.Stat(binPath); err != nil {
		err := fmt.Errorf("%s is missing; reinstall gbot (Windows) or run make install", binPath)
		m.emit(ctx, plugin, svc, ServiceState{ID: id, State: stateMissing, Error: err.Error()})
		return err
	}

	// Reuse the listener across reconciles so the origin stays put (OAuth
	// callback URLs are registered against it). state.json is read here too:
	// its PID is the registration witness for a process a previous daemon
	// left.
	prev, _ := readServiceState(m.dataDir(plugin))
	proxyPort = 0
	var created *ConsoleProxy
	if spec.Console != nil {
		m.mu.Lock()
		proxy := svc.proxy
		m.mu.Unlock()
		if proxy != nil {
			proxyPort = proxy.Port
		} else {
			proxy, err := m.listenFn(prev.ProxyPort)
			if err != nil {
				return m.crash(ctx, plugin, svc, nil, fmt.Errorf("service %s: %w", id, err))
			}
			proxyPort = proxy.Port
			created = proxy
			m.mu.Lock()
			svc.proxy = proxy
			svc.serving = false
			m.mu.Unlock()
		}
	}

	// A detach service's process survives the daemon that spawned it, so the
	// health probe on the persisted port is the boot question: an answer
	// means the serve is alive and the row registers it instead of spawning
	// a second one against the taken port. Registration first verifies the
	// pid's executable (pidRunsBinary): a recycled pid would turn stopProc's
	// group signals onto an innocent process. The registered record has no
	// cmd and nothing to reap; stopProc signals the group by pid, and
	// State()'s live facts read the foreign process like a spawned one. A
	// managed service never registers: its process dies with the daemon's
	// Close, and spawning is the single recovery line. The December 21
	// morning incident, three dictation failures in a row, was a registered
	// pid left with nothing to respawn it.
	if spec.Lifecycle == lifecycleDetach && prev.PID > 0 && prev.HostPort > 0 && pidRunsBinary(prev.PID, binPath) {
		if result, _ := probeHealth(prev.HostPort, spec.Health); result == probeOK {
			env, err := resolveServiceEnv(m.dataDir(plugin), id, spec, prev.HostPort, proxyPort, dataDirPath)
			if err != nil {
				return m.crash(ctx, plugin, svc, created, fmt.Errorf("service %s: %w", id, err))
			}
			m.mu.Lock()
			svc.proc = &serviceProc{pid: prev.PID, port: prev.HostPort, startedAt: time.Unix(prev.StartedAt, 0), done: make(chan struct{})}
			m.mu.Unlock()
			slog.Info("plugins: registered detach service", "plugin", plugin, "service", id, "pid", prev.PID, "port", prev.HostPort)
			return m.finishReady(ctx, plugin, id, spec, svc, prev.HostPort, proxyPort, dataDirPath, "", env)
		}
	}
	slog.Info("plugins: boot reconcile", "plugin", plugin, "service", id, "statePid", prev.PID, "statePort", prev.HostPort)

	// An argsFile service runs only what its args file asks for: an empty or
	// missing file means the config no longer wants this serve, and spawning
	// the bare binary would just exit on its own and flap as crashed.
	var args []string
	if spec.ArgsFile {
		fileArgs, err := m.argsFileArgs(plugin)
		if err != nil {
			return m.crash(ctx, plugin, svc, created, fmt.Errorf("service %s: %w", id, err))
		}
		slog.Info("plugins: args file read", "plugin", plugin, "service", id, "args", len(fileArgs))
		if len(fileArgs) == 0 {
			slog.Info("plugins: args file empty; service stays stopped", "plugin", plugin, "service", id)
			m.emit(ctx, plugin, svc, ServiceState{ID: id, State: stateStopped})
			return nil
		}
		args = append(slices.Clone(spec.Binary.Args), fileArgs...)
	} else {
		args = spec.Binary.Args
	}

	m.emit(ctx, plugin, svc, ServiceState{ID: id, State: stateStarting})
	port := 0
	if fixed := portFromArgs(args); fixed > 0 {
		// The args bind a fixed port (a --port in the file): probe and report
		// that one — a free pick would answer nothing for such a service.
		port = fixed
	} else {
		picked, ferr := freeLoopbackPort()
		if ferr != nil {
			return m.crash(ctx, plugin, svc, created, fmt.Errorf("service %s: %w", id, ferr))
		}
		port = picked
	}
	env, err := resolveServiceEnv(m.dataDir(plugin), id, spec, port, proxyPort, dataDirPath)
	if err != nil {
		return m.crash(ctx, plugin, svc, created, fmt.Errorf("service %s: %w", id, err))
	}
	proc, log, err := m.spawnService(plugin, id, svc, binPath, args, port, env)
	if err != nil {
		return m.crash(ctx, plugin, svc, created, fmt.Errorf("service %s: %w", id, err))
	}
	if proc == nil {
		return nil
	}

	deadline := time.Now().Add(serviceStartTimeout)
	for {
		if result, _ := probeHealth(port, spec.Health); result == probeOK {
			return m.finishReady(ctx, plugin, id, spec, svc, port, proxyPort, dataDirPath, "", env)
		}
		if !proc.alive() {
			return m.crash(ctx, plugin, svc, created, fmt.Errorf("exited: %s; %s", proc.exitStatus(), log.Tail()))
		}
		if !time.Now().Before(deadline) {
			// The tail is read before the stop: the stop itself writes to the
			// log (the helper's SIGTERM handler prints, Windows prints
			// nothing), and the card's error must not depend on the platform.
			tail := log.Tail()
			m.stopRow(ctx, plugin, id, svc)
			return m.crash(ctx, plugin, svc, created, fmt.Errorf("not healthy after %s: %s", serviceStartTimeout, tail))
		}
		// A cancelled ctx returns and nothing else: the drain's only canceller
		// is Close(), which has already taken svc.proc under mu and stops
		// every process itself; on the sync path a live tracked process stays
		// in `starting` for the next reconcile's hot path.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(serviceHealthPoll):
		}
	}
}

// reconcileComposeService brings one service up to ready under docker compose.
// Local preparation errors are returned (the row reads crashed); docker
// failures become the crashed terminal state and are returned for the caller's
// log.
func (m *Manager) reconcileComposeService(ctx context.Context, p *PluginPieces, id string) error {
	plugin := p.Name
	spec := p.Manifest.Services[id]
	dataDir := m.dataDir(plugin)
	composePath := filepath.Join(dataDir, "compose.yml")
	project := m.project(plugin)
	svc := m.row(plugin, id)

	volumeFrom := m.volumeSource(plugin, p, id)
	composeYAML, err := renderCompose(project, plugin, id, spec, dataDir, m.opts.UID, m.opts.GID)
	if err == nil {
		err = writeIfChanged(composePath, composeYAML, 0o600)
	}
	if err != nil {
		return m.crash(ctx, plugin, svc, nil, fmt.Errorf("service %s: %w", id, err))
	}

	// Reuse the listener across reconciles so the origin stays put.
	prev, _ := m.healedState(plugin)
	proxyPort := 0
	var created *ConsoleProxy
	if spec.Console != nil {
		m.mu.Lock()
		proxy := svc.proxy
		m.mu.Unlock()
		if proxy != nil {
			proxyPort = proxy.Port
		} else {
			proxy, err = m.listenFn(prev.ProxyPort)
			if err != nil {
				return m.crash(ctx, plugin, svc, nil, fmt.Errorf("service %s: %w", id, err))
			}
			proxyPort = proxy.Port
			created = proxy
			m.mu.Lock()
			svc.proxy = proxy
			svc.serving = false
			m.mu.Unlock()
		}
	}

	env, err := resolveServiceEnv(m.dataDir(plugin), id, spec, 0, proxyPort, m.dataDirPath(plugin, id, spec))
	if err == nil {
		err = writeIfChanged(filepath.Join(dataDir, "compose.env"), renderEnvFile(spec, env), 0o600)
	}
	if err != nil {
		return m.crash(ctx, plugin, svc, created, fmt.Errorf("service %s: %w", id, err))
	}

	compose := []string{"compose", "-p", project, "-f", composePath}
	if _, _, err := m.runner.Run(ctx, "docker", "image", "inspect", spec.Image); err != nil {
		m.emit(ctx, plugin, svc, ServiceState{ID: id, State: statePulling})
		if _, stderr, err := m.runner.Run(ctx, "docker", append(slices.Clone(compose), "pull")...); err != nil {
			return m.crash(ctx, plugin, svc, created, cmdFailure(stderr, err))
		}
	}
	m.emit(ctx, plugin, svc, ServiceState{ID: id, State: stateStarting})
	if _, stderr, err := m.runner.Run(ctx, "docker", append(slices.Clone(compose), "up", "-d", "--wait", "--wait-timeout", upWaitTimeout)...); err != nil {
		return m.crash(ctx, plugin, svc, created, cmdFailure(stderr, err))
	}

	stdout, stderr, err := m.runner.Run(ctx, "docker", append(slices.Clone(compose), "ps", "--all", "--format", "json")...)
	if err == nil {
		var entries []psEntry
		entries, err = parseComposePS(stdout)
		if err == nil {
			entry, found := pickServiceEntry(entries, id)
			switch {
			case !found:
				err = fmt.Errorf("no container for service %s", id)
			case entry.State == "running" && entry.Health == "healthy":
				hostPort, portErr := pickHostPort(entry, spec.Ports[0].Container)
				if portErr == nil {
					return m.finishReady(ctx, plugin, id, spec, svc, hostPort, proxyPort, m.dataDirPath(plugin, id, spec), volumeFrom, env)
				}
				err = portErr
			case entry.State == "running" && entry.Health == "unhealthy":
				err = fmt.Errorf("unhealthy: %s", entry.Status)
			case entry.State == "running":
				// --wait returned, so a healthcheck should have settled; kept
				// as a defensive non-terminal state.
				return nil
			default:
				err = fmt.Errorf("exit %d: %s", entry.ExitCode, entry.Status)
			}
		}
	}
	return m.crash(ctx, plugin, svc, created, cmdFailure(stderr, err))
}

// spawnService starts the binary with its args and env and records it on the
// row; the process's exit is reported from its own goroutine.
func (m *Manager) spawnService(plugin, id string, svc *serviceRuntime, binPath string, args []string, port int, env map[string]string) (*serviceProc, *cappedLog, error) {
	dataDir := m.dataDir(plugin)
	log, err := openCappedLog(filepath.Join(dataDir, "service.log"))
	if err != nil {
		return nil, nil, err
	}
	proc, err := startServiceProc(binPath, args, envMapToSlice(env), dataDir, log, orphanKillFor(svc.spec))
	if err != nil {
		_ = log.Close()
		return nil, nil, err
	}
	proc.port = port
	m.mu.Lock()
	svc.proc = proc
	closed := m.closed
	m.mu.Unlock()
	if closed {
		// Close collected the rows before this one landed; nothing else will
		// stop it. Nothing to report either: every listener is already gone.
		stopProc(proc, serviceStopGrace)
		return nil, nil, nil
	}
	go func() {
		<-proc.done
		m.onProcExit(plugin, id, proc)
	}()
	return proc, log, nil
}

// onProcExit is the Wait-side half: a process that dies on its own reports
// crashed with the log tail, unless it was already detached from the row (a
// stop, a respawn, Close) — then it is someone else's news.
func (m *Manager) onProcExit(plugin, id string, proc *serviceProc) {
	m.mu.Lock()
	rt := m.managed[plugin]
	if rt == nil {
		m.mu.Unlock()
		return
	}
	svc := rt.services[id]
	if svc == nil || svc.proc != proc {
		m.mu.Unlock()
		return
	}
	svc.proc = nil
	m.mu.Unlock()
	m.emit(context.Background(), plugin, svc, ServiceState{ID: id, State: stateCrashed, Error: "exited: " + proc.exitStatus() + "; " + proc.log.Tail()})
}

// envMapToSlice renders env as KEY=value lines, sorted for a stable log.
func envMapToSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for _, key := range slices.Sorted(maps.Keys(env)) {
		out = append(out, key+"="+env[key])
	}
	return out
}

// stopRow detaches the row's process under mu and stops it outside mu. A row
// without one is routine, not an edge: Stop keeps the rows, and a service that
// crashed before its spawn never had a process.
func (m *Manager) stopRow(_ context.Context, plugin, id string, svc *serviceRuntime) {
	m.mu.Lock()
	proc := svc.proc
	svc.proc = nil
	m.mu.Unlock()
	if proc != nil {
		stopProc(proc, serviceStopGrace)
	}
}

// finishReady is the tail of a ready reconcile: persist state, point the proxy
// at the service, start serving once, report ready with the resolved env.
func (m *Manager) finishReady(ctx context.Context, plugin, id string, spec *ServiceSpec, svc *serviceRuntime, port, proxyPort int, dataDirPath, volumeFrom string, env map[string]string) error {
	st := serviceStateFile{HostPort: port, ProxyPort: proxyPort, DataDir: dataDirPath, Image: spec.Image, KeepData: spec.KeepData, VolumeFrom: volumeFrom}
	// The registration witness: pid, port and start stamp are what a freshly
	// booted Manager needs to manage this process in place.
	if svc.proc != nil {
		st.PID = svc.proc.pid
		st.StartedAt = svc.proc.startedAt.Unix()
	}
	if err := writeServiceState(m.dataDir(plugin), st); err != nil {
		return m.crash(ctx, plugin, svc, nil, err)
	}
	start := false
	m.mu.Lock()
	proxy := svc.proxy
	if proxy != nil && !svc.serving {
		svc.serving = true
		start = true
	}
	m.mu.Unlock()
	if proxy != nil {
		if spec.Console != nil {
			if err := proxy.SetTarget("http://127.0.0.1:" + strconv.Itoa(port)); err != nil {
				return m.crash(ctx, plugin, svc, nil, err)
			}
			if token, ok := readSecret(m.dataDir(plugin), spec.Console.Token); ok {
				proxy.SetToken(token)
			}
		}
		if start {
			go func() {
				if err := proxy.Serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					slog.Warn("plugins: console proxy serve", "plugin", plugin, "service", id, "error", err)
				}
			}()
		}
	}
	m.emit(ctx, plugin, svc, ServiceState{ID: id, State: stateReady, HostPort: port, ProxyPort: proxyPort, Env: env})
	return nil
}

// crash reports the terminal state for a failed step. A listener created in
// this pass is closed so its port does not leak; one reused from an earlier
// pass keeps serving the previous process.
func (m *Manager) crash(ctx context.Context, plugin string, svc *serviceRuntime, created *ConsoleProxy, err error) error {
	if created != nil {
		_ = created.Close()
		m.mu.Lock()
		if svc.proxy == created {
			svc.proxy = nil
			svc.serving = false
		}
		m.mu.Unlock()
	}
	m.emit(ctx, plugin, svc, ServiceState{ID: svc.state.ID, State: stateCrashed, Error: err.Error()})
	return err
}

// argsFileArgs reads the plugin's args file (ServiceArgsFileName in the
// plugin data dir): one arg per line, trimmed, blank lines and #-comments
// skipped. A missing file is no args — with ArgsFile declared that is the
// "service not wanted right now" signal the reconcile skips the spawn on.
func (m *Manager) argsFileArgs(plugin string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(m.dataDir(plugin), ServiceArgsFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read args file: %w", err)
	}
	return argsFileLines(data), nil
}

// argsFileLines splits the args file content into arguments.
func argsFileLines(data []byte) []string {
	var out []string
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// portFromArgs reports the fixed port an args list binds via --port N
// ("--port=N" too): the health-probe port for a service that takes its
// endpoint from its arguments instead of the injected PORT env. 0 means no
// usable fixed port and the caller picks a free one.
func portFromArgs(args []string) int {
	for i, arg := range args {
		if arg == "--port" && i+1 < len(args) {
			return atoiPort(args[i+1])
		}
		if v, ok := strings.CutPrefix(arg, "--port="); ok {
			return atoiPort(v)
		}
	}
	return 0
}

func atoiPort(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 || n > 65535 {
		return 0
	}
	return n
}

// serviceLogFallbackBytes bounds the tail read when the caller's offset sits
// past the file's end (a rotation, or the log recreated since the last poll).
const serviceLogFallbackBytes = 8 << 10

// ServiceLogTail reads one service's service.log from offset; next is where
// the following read should start (the file's current size). An offset past
// the end falls back to the last serviceLogFallbackBytes so a polling module
// keeps seeing lines after a rotation; ok is false when there is no log file
// at all (never spawned). The log lives in the plugin data dir, so id plays
// no part in the path — it stays in the signature because the protocol host
// passes it through.
func (m *Manager) ServiceLogTail(plugin, id string, offset int64) (data string, next int64, ok bool) {
	f, err := os.Open(filepath.Join(m.dataDir(plugin), "service.log"))
	if err != nil {
		return "", 0, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, false
	}
	size := fi.Size()
	if offset < 0 {
		offset = 0
	}
	if offset > size {
		offset = max(size-serviceLogFallbackBytes, 0)
	}
	buf := make([]byte, size-offset)
	if _, err := f.ReadAt(buf, offset); err != nil && err != io.EOF {
		return "", 0, false
	}
	return string(buf), size, true
}

// resolveServiceEnv fills the placeholders in the service's env: secrets from
// disk, the service's own coordinates (the port picked for this spawn, the
// proxy port from the reused listener, the data dir). Anything else failed
// validation.
func resolveServiceEnv(secretsDir, id string, spec *ServiceSpec, port, proxyPort int, dataDir string) (map[string]string, error) {
	out := make(map[string]string, len(spec.Env))
	for key, value := range spec.Env {
		var unresolved error
		// ${GBOT_PLUGIN_DATA} predates the per-service dataDir variable and
		// needs no manifest context: straight replace before the regex pass.
		value = strings.ReplaceAll(value, "${GBOT_PLUGIN_DATA}", secretsDir)
		resolved := manifestVarRe.ReplaceAllStringFunc(value, func(ph string) string {
			m := manifestVarRe.FindStringSubmatch(ph)
			if m[2] != "" { // ${secret:name}
				if secret, ok := readSecret(secretsDir, m[2]); ok {
					return secret
				}
				unresolved = fmt.Errorf("secret %s is not readable", m[2])
				return ph
			}
			switch m[4] { // ${service.<id>.<field>}; m[3] == id was validated
			case "hostPort":
				return strconv.Itoa(port) // always positive: a fresh pick or a live process's port
			case "proxyPort":
				if proxyPort <= 0 {
					unresolved = fmt.Errorf("%s needs a console proxy", ph)
					return ph
				}
				return strconv.Itoa(proxyPort)
			case "proxyOrigin":
				if proxyPort <= 0 {
					unresolved = fmt.Errorf("%s needs a console proxy", ph)
					return ph
				}
				return "http://127.0.0.1:" + strconv.Itoa(proxyPort)
			default: // "dataDir": non-empty whenever referenced (validate refuses the other case)
				return dataDir
			}
		})
		if unresolved != nil {
			return nil, fmt.Errorf("service %s: env %s: %v", id, key, unresolved)
		}
		out[key] = resolved
	}
	return out, nil
}

// cmdFailure turns a failed command into the error a terminal state carries:
// the command's stderr (compose prints the cause there), or the error itself
// when stderr is empty, bounded to its last bytes.
func cmdFailure(stderr string, err error) error {
	text := strings.TrimSpace(stderr)
	if text == "" {
		text = err.Error()
	}
	if len(text) > stderrTailBytes {
		text = text[len(text)-stderrTailBytes:]
	}
	return errors.New(text)
}

// writeIfChanged rewrites path only when the content differs, so user edits
// to compose.yml survive until the declaration changes and an idempotent
// reconcile does not touch the file (compose would otherwise recreate).
func writeIfChanged(path string, data []byte, perm os.FileMode) error {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == string(data) {
		return nil
	}
	return utils.AtomicWriteFile(path, data, perm)
}

// ---------------------------------------------------------------------------
// Stop
// ---------------------------------------------------------------------------

// stopPlugin brings a tracked plugin's services down and closes their
// proxies without notifying. Rows are kept and read "stopped", so a later
// State() answers truthfully instead of the "starting" placeholder.
func (m *Manager) stopPlugin(ctx context.Context, plugin string) {
	m.mu.Lock()
	rt := m.managed[plugin]
	if rt == nil {
		m.mu.Unlock()
		return
	}
	type svcStop struct {
		id         string
		keepData   bool
		dataDir    string
		volumeFrom string
		proxy      *ConsoleProxy
		proc       *serviceProc
	}
	stops := make([]svcStop, 0, len(rt.services))
	for _, id := range slices.Sorted(maps.Keys(rt.services)) {
		svc := rt.services[id]
		stop := svcStop{id: id, keepData: true, proxy: svc.proxy, proc: svc.proc}
		if spec := svc.spec; spec != nil && spec.Binary != nil {
			// Process row: the row holds the latest declaration.
			stop.keepData = spec.KeepData
			stop.dataDir = m.dataDirPath(plugin, id, spec)
		} else if spec := svc.spec; spec != nil && rt.pieces != nil && rt.pieces.Manifest != nil {
			// Container row with the declaration still in hand.
			stop.keepData = spec.KeepData
			if spec.Volume != nil {
				stop.volumeFrom = substitutePluginVars(spec.Volume.From, rt.pieces.RootPath, m.dataDir(plugin), m.cacheDir(), WebProxy())
			}
		} else if st, ok := m.healedState(plugin); ok {
			// The declaration is gone: state.json is the only witness left
			// for keepData and the bind-mount source.
			stop.keepData = st.KeepData
			stop.volumeFrom = st.VolumeFrom
		}
		svc.proc = nil
		stops = append(stops, stop)
	}
	m.mu.Unlock()

	for _, stop := range stops {
		m.downService(ctx, plugin, stop.id, stop.keepData)
		if stop.proc != nil {
			stopProc(stop.proc, serviceStopGrace)
		}
		if !stop.keepData && stop.dataDir != "" {
			m.removeDataDir(plugin, stop.dataDir)
		}
		if !stop.keepData && stop.volumeFrom != "" {
			m.removeVolume(plugin, stop.volumeFrom)
		}
		if stop.proxy != nil {
			_ = stop.proxy.Close()
		}
	}

	m.mu.Lock()
	for _, stop := range stops {
		svc := rt.services[stop.id]
		svc.state = ServiceState{ID: stop.id, State: stateStopped}
		svc.proxy = nil
		svc.serving = false
	}
	m.mu.Unlock()
}

// downService runs `compose down` when the file exists; without it there is
// nothing compose could stop (a service that never came up has no file).
func (m *Manager) downService(ctx context.Context, plugin, id string, keepData bool) {
	composePath := filepath.Join(m.dataDir(plugin), "compose.yml")
	if _, err := os.Stat(composePath); err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("plugins: stat compose.yml", "path", composePath, "error", err)
		}
		slog.Debug("plugins: no compose.yml, skipping down", "plugin", plugin, "service", id)
		return
	}
	args := []string{"compose", "-p", m.project(plugin), "-f", composePath, "down"}
	if !keepData {
		args = append(args, "-v")
	}
	if _, stderr, err := m.runner.Run(ctx, "docker", args...); err != nil {
		slog.Warn("plugins: compose down", "plugin", plugin, "service", id, "error", cmdFailure(stderr, err))
	}
}

// removeVolume deletes a bind-mount source only when it still resolves
// inside the plugin data dir (state.json or a symlink may have been tampered
// with since the reconcile that wrote it).
func (m *Manager) removeVolume(plugin, volumeFrom string) {
	dataDir := m.dataDir(plugin)
	resolved, ok := resolveWithin(dataDir, volumeFrom)
	if !ok {
		slog.Warn("plugins: volume.from must be inside the plugin data dir, not removing", "plugin", plugin, "path", volumeFrom, "error", fmt.Errorf("volume.from must be inside %s", dataDir))
		return
	}
	if err := os.RemoveAll(resolved); err != nil {
		slog.Warn("plugins: remove volume", "plugin", plugin, "path", resolved, "error", err)
	}
}

// removeDataDir deletes the service's data dir only when it still resolves
// inside the plugin data dir (a symlink may have been planted since the
// reconcile that created it).
func (m *Manager) removeDataDir(plugin, dir string) {
	dataDir := m.dataDir(plugin)
	resolved, ok := resolveWithin(dataDir, dir)
	if !ok {
		slog.Warn("plugins: dataDir must be inside the plugin data dir, not removing", "plugin", plugin, "path", dir, "error", fmt.Errorf("dataDir must be inside %s", dataDir))
		return
	}
	if err := os.RemoveAll(resolved); err != nil {
		slog.Warn("plugins: remove dataDir", "plugin", plugin, "path", resolved, "error", err)
	}
}

// sweepOrphans is the startup scan: containers labelled gbot.plugin
// whose plugin is neither in pieces nor loadable from the plugins dir are
// removed; keepData from state.json decides the data dir's fate.
func (m *Manager) sweepOrphans(ctx context.Context, pieces []*PluginPieces) {
	stdout, stderr, err := m.runner.Run(ctx, "docker", "ps", "-a", "--filter", "label="+labelPlugin,
		"--format", `{{.ID}}`+"\t"+`{{.Label "gbot.plugin"}}`+"\t"+`{{.Label "gbot.service"}}`+"\t"+`{{.Label "com.docker.compose.project"}}`)
	if err != nil {
		slog.Warn("plugins: orphan scan skipped", "error", cmdFailure(stderr, err))
		return
	}
	in := map[string]bool{}
	for _, p := range pieces {
		in[pieceName(p)] = true
	}
	orphans := map[string]string{}
	for _, e := range parseOrphanPS(stdout) {
		if !strings.HasPrefix(e.Project, m.opts.ProjectPrefix) || in[e.Plugin] {
			continue
		}
		orphans[e.Plugin] = e.Project
	}
	for _, plugin := range slices.Sorted(maps.Keys(orphans)) {
		unloadable, err := m.pluginUnloadable(plugin)
		if unloadable {
			slog.Warn("plugins: plugin present but unloadable, leaving its containers alone", "plugin", plugin, "error", err)
			continue
		}
		m.removeOrphan(ctx, plugin, orphans[plugin])
	}
}

// pluginUnloadable reports a plugin directory that exists but cannot load:
// its containers are not ours to judge (a broken plugin.json must not cost
// the user their data), so the caller leaves them running.
func (m *Manager) pluginUnloadable(plugin string) (bool, error) {
	dir, err := m.pluginsDirFn()
	if err != nil {
		return true, err
	}
	root := filepath.Join(dir, plugin)
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return true, err
	}
	if _, err := LoadPlugin(root); err != nil {
		return true, err
	}
	return false, nil
}

// removeOrphan removes one plugin's containers and data; each step's failure
// only warns and the next step still runs.
func (m *Manager) removeOrphan(ctx context.Context, plugin, project string) {
	dataDir := m.dataDir(plugin)
	keepData := true
	var volumes []string
	if st, err := readServiceState(dataDir); err == nil {
		st = dropForeignVolumeFrom(plugin, dataDir, st)
		keepData = st.KeepData
		if st.VolumeFrom != "" {
			volumes = append(volumes, st.VolumeFrom)
		}
	}
	composePath := filepath.Join(dataDir, "compose.yml")
	if _, err := os.Stat(composePath); err == nil {
		args := []string{"compose", "-p", project, "-f", composePath, "down"}
		if !keepData {
			args = append(args, "-v")
		}
		if _, stderr, err := m.runner.Run(ctx, "docker", args...); err != nil {
			slog.Warn("plugins: orphan compose down", "plugin", plugin, "error", cmdFailure(stderr, err))
		}
	}
	m.removeMatching(ctx, plugin, "containers", []string{"ps", "-aq", "--filter", "label=" + labelProject + "=" + project}, "rm", "-f")
	m.removeMatching(ctx, plugin, "networks", []string{"network", "ls", "-q", "--filter", "label=" + labelProject + "=" + project}, "network", "rm")
	if !keepData {
		for _, volumeFrom := range volumes {
			m.removeVolume(plugin, volumeFrom)
		}
	}
	slog.Info("plugins: removed orphan service containers", "plugin", plugin, "project", project)
}

// removeMatching lists ids with the docker query and removes them with
// removeArgs + ids when the list is not empty.
func (m *Manager) removeMatching(ctx context.Context, plugin, what string, query []string, removeArgs ...string) {
	stdout, stderr, err := m.runner.Run(ctx, "docker", query...)
	if err != nil {
		slog.Warn("plugins: orphan scan list "+what, "plugin", plugin, "error", cmdFailure(stderr, err))
		return
	}
	ids := strings.Fields(stdout)
	if len(ids) == 0 {
		return
	}
	if _, stderr, err := m.runner.Run(ctx, "docker", append(slices.Clone(removeArgs), ids...)...); err != nil {
		slog.Warn("plugins: orphan scan remove "+what, "plugin", plugin, "error", cmdFailure(stderr, err))
	}
}

// stopTrackedNotIn stops plugins the Manager tracks that are absent from
// pieces (disabled or deleted) and forgets them. An unloadable plugin that
// declared containers keeps them (same judgment as the sweep — its containers
// are not ours to stop); a process-only plugin is stopped regardless, because
// a daemon-spawned child must not outlive its manager and stopping never
// deletes data beyond what keepData allows.
func (m *Manager) stopTrackedNotIn(ctx context.Context, pieces []*PluginPieces) {
	in := map[string]bool{}
	for _, p := range pieces {
		in[pieceName(p)] = true
	}
	m.mu.Lock()
	var gone []string
	for name := range m.managed {
		if !in[name] {
			gone = append(gone, name)
		}
	}
	m.mu.Unlock()
	for _, name := range gone {
		if unloadable, err := m.pluginUnloadable(name); unloadable {
			if !m.declaresContainers(name) {
				m.stopPlugin(ctx, name)
				m.mu.Lock()
				delete(m.managed, name)
				m.mu.Unlock()
				continue
			}
			slog.Warn("plugins: plugin present but unloadable, leaving its containers alone", "plugin", name, "error", err)
			continue
		}
		m.stopPlugin(ctx, name)
		m.mu.Lock()
		delete(m.managed, name)
		m.mu.Unlock()
	}
}

// declaresContainers reports whether any tracked service of the plugin is
// container-shaped: the sweep's unloadable judgment governs those only.
func (m *Manager) declaresContainers(plugin string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.managed[plugin]
	if rt == nil {
		return false
	}
	for _, svc := range rt.services {
		if svc.spec != nil && svc.spec.Image != "" {
			return true
		}
	}
	return false
}
