package plugins

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/liuy/gbot/pkg/mcp"
	"github.com/liuy/gbot/pkg/utils"
)

const (
	labelPlugin  = "gbot.plugin"
	labelService = "gbot.service"
	labelProject = "com.docker.compose.project"

	stateNoDocker  = "no-docker"
	stateNoCompose = "no-compose"
	statePulling   = "pulling"
	stateStarting  = "starting"
	stateReady     = "ready"
	stateCrashed   = "crashed"
	stateStopped   = "stopped"

	defaultProjectPrefix = "gbot-plugin-"
	upWaitTimeout        = "300"
)

// ServiceState is what the protocol host (host.serviceState) and the card see
// for one managed service.
type ServiceState struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	HostPort  int    `json:"hostPort,omitempty"`
	ProxyPort int    `json:"proxyPort,omitempty"`
	Error     string `json:"error,omitempty"`
	// Env is the resolved compose.env content; only the ready frame carries
	// it and only the protocol module reads it (it strips it before the card).
	Env map[string]string `json:"env,omitempty"`
}

type serviceRuntime struct {
	spec    *ServiceSpec
	state   ServiceState
	proxy   *ConsoleProxy
	serving bool
}

type pluginRuntime struct {
	pieces   *PluginPieces
	services map[string]*serviceRuntime
}

// pendingJob is one all-job waiting for the drain. A pointer, because a nil
// snapshot (stop everything tracked) is a real job and must not read as "none".
type pendingJob struct {
	pieces []*PluginPieces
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

// Manager reconciles declared services with docker compose. Lock rule: m.mu
// guards the managed tree, rt.state/pieces/proxy/serving, pending/running/
// drainCancel/closed and nothing else. Docker calls, disk I/O, proxy methods
// and onState run with mu released, because host.serviceState -> State()
// runs on the goja loop and must never wait on a docker pull. Only the
// goroutine holding `running` writes rt fields, always under mu.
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
func (m *Manager) healedState(plugin, id string) (serviceStateFile, bool) {
	dataDir := m.dataDir(plugin)
	st, err := readServiceState(dataDir, id)
	if err != nil {
		return serviceStateFile{}, false
	}
	return dropForeignVolumeFrom(plugin, id, dataDir, st), true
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
	m.runJob(ctx, pieces)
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
// piece); the whole job runs inside the drain. One slot, not a queue: a job
// still waiting is replaced, because a later all-job's snapshot supersedes
// the earlier one's (a nil snapshot included).
func (m *Manager) ReconcileAllAsync(pieces []*PluginPieces) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.pending = &pendingJob{pieces: pieces}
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
		m.runJob(ctx, job.pieces)
	}
}

func (m *Manager) runJob(ctx context.Context, pieces []*PluginPieces) {
	m.sweepOrphans(ctx, pieces)
	m.stopTrackedNotIn(ctx, pieces)
	for _, p := range pieces {
		if err := m.reconcileOne(ctx, p); err != nil {
			slog.Warn("plugins: service reconcile failed", "plugin", pieceName(p), "error", err)
		}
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
// service that has not reported yet reads as "starting".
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
	return svc.state, true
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

// Close cancels the drain (in-flight docker commands fail with ctx), closes
// every proxy listener and drops queued jobs. Containers are left running.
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
	for _, rt := range m.managed {
		for _, svc := range rt.services {
			if svc.proxy != nil {
				proxies = append(proxies, svc.proxy)
				svc.proxy = nil
				svc.serving = false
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
}

// ---------------------------------------------------------------------------
// Reconcile
// ---------------------------------------------------------------------------

// emit is the only way a state reaches listeners: dedupe on the whole
// struct, write under mu, notify outside mu and never after Close()/cancel
// (the daemon is exiting and the module loop may already be gone).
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
	if _, stderr, err := m.runner.Run(ctx, "docker", "info", "--format", "{{.ServerVersion}}"); err != nil {
		m.emitAll(ctx, plugin, ids, ServiceState{State: stateNoDocker, Error: cmdFailure(stderr, err).Error()})
		return nil
	}
	if _, stderr, err := m.runner.Run(ctx, "docker", "compose", "version", "--short"); err != nil {
		m.emitAll(ctx, plugin, ids, ServiceState{State: stateNoCompose, Error: cmdFailure(stderr, err).Error()})
		return nil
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
// then the bind-mount sources. A failure here is a local misconfiguration, so
// it is reported before any docker command runs.
func (m *Manager) preparePlugin(ctx context.Context, plugin string, p *PluginPieces, ids []string) error {
	dataDir := m.dataDir(plugin)
	err := errors.Join(
		os.MkdirAll(dataDir, 0o700),
		os.MkdirAll(filepath.Join(dataDir, "secrets"), 0o700),
		os.MkdirAll(filepath.Join(dataDir, "services"), 0o700),
	)
	for _, id := range ids {
		err = errors.Join(err, os.MkdirAll(filepath.Join(dataDir, "services", id), 0o700))
	}
	if err == nil {
		err = ensureSecrets(dataDir, p.Manifest.SecretRefs())
	}
	for _, id := range ids {
		if err != nil {
			break
		}
		err = m.prepareVolume(plugin, p, id)
	}
	if err != nil {
		m.emitAll(ctx, plugin, ids, ServiceState{State: stateCrashed, Error: err.Error()})
		return fmt.Errorf("plugins: service %s: %w", plugin, err)
	}
	return nil
}

// volumeSource resolves one service's bind-mount source path against the
// Manager's captured roots.
func (m *Manager) volumeSource(plugin string, p *PluginPieces, id string) string {
	spec := p.Manifest.Services[id]
	if spec == nil || spec.Volume == nil {
		return ""
	}
	return substitutePluginVars(spec.Volume.From, p.RootPath, m.dataDir(plugin), m.cacheDir())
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

// reconcileService brings one service up to ready. Local preparation errors
// are returned (the row reads crashed); docker failures become the crashed
// terminal state and are returned for the caller's log.
func (m *Manager) reconcileService(ctx context.Context, p *PluginPieces, id string) error {
	plugin := p.Name
	spec := p.Manifest.Services[id]
	dataDir := m.dataDir(plugin)
	svcDir := filepath.Join(dataDir, "services", id)
	composePath := filepath.Join(svcDir, "compose.yml")
	project := m.project(plugin)
	row := m.row(plugin, id)

	volumeFrom := m.volumeSource(plugin, p, id)
	composeYAML, err := renderCompose(project, plugin, id, spec, dataDir, m.opts.UID, m.opts.GID)
	if err == nil {
		err = writeIfChanged(composePath, composeYAML, 0o600)
	}
	if err != nil {
		return m.crash(ctx, plugin, row, nil, fmt.Errorf("service %s: %w", id, err))
	}

	// Reuse the listener across reconciles so the origin stays put.
	prev, _ := m.healedState(plugin, id)
	proxyPort := 0
	var created *ConsoleProxy
	if spec.Console != nil {
		m.mu.Lock()
		proxy := row.proxy
		m.mu.Unlock()
		if proxy != nil {
			proxyPort = proxy.Port
		} else {
			proxy, err = m.listenFn(prev.ProxyPort)
			if err != nil {
				return m.crash(ctx, plugin, row, nil, fmt.Errorf("service %s: %w", id, err))
			}
			proxyPort = proxy.Port
			created = proxy
			m.mu.Lock()
			row.proxy = proxy
			row.serving = false
			m.mu.Unlock()
		}
	}

	env, err := resolveServiceEnv(m.dataDir(plugin), id, spec, proxyPort)
	if err == nil {
		err = writeIfChanged(filepath.Join(svcDir, "compose.env"), renderEnvFile(spec, env), 0o600)
	}
	if err != nil {
		return m.crash(ctx, plugin, row, created, fmt.Errorf("service %s: %w", id, err))
	}

	compose := []string{"compose", "-p", project, "-f", composePath}
	if _, _, err := m.runner.Run(ctx, "docker", "image", "inspect", spec.Image); err != nil {
		m.emit(ctx, plugin, row, ServiceState{ID: id, State: statePulling})
		if _, stderr, err := m.runner.Run(ctx, "docker", append(slices.Clone(compose), "pull")...); err != nil {
			return m.crash(ctx, plugin, row, created, cmdFailure(stderr, err))
		}
	}
	m.emit(ctx, plugin, row, ServiceState{ID: id, State: stateStarting})
	if _, stderr, err := m.runner.Run(ctx, "docker", append(slices.Clone(compose), "up", "-d", "--wait", "--wait-timeout", upWaitTimeout)...); err != nil {
		return m.crash(ctx, plugin, row, created, cmdFailure(stderr, err))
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
					return m.finishReady(ctx, plugin, id, spec, row, proxyPort, hostPort, volumeFrom, env)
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
	return m.crash(ctx, plugin, row, created, cmdFailure(stderr, err))
}

// finishReady is the tail of a ready reconcile: persist state, point the proxy
// at the container, start serving once, report ready with the resolved env.
func (m *Manager) finishReady(ctx context.Context, plugin, id string, spec *ServiceSpec, row *serviceRuntime, proxyPort, hostPort int, volumeFrom string, env map[string]string) error {
	if err := writeServiceState(m.dataDir(plugin), id, serviceStateFile{
		HostPort: hostPort, ProxyPort: proxyPort, Image: spec.Image, KeepData: spec.KeepData, VolumeFrom: volumeFrom,
	}); err != nil {
		return m.crash(ctx, plugin, row, nil, err)
	}
	start := false
	m.mu.Lock()
	proxy := row.proxy
	if proxy != nil && !row.serving {
		row.serving = true
		start = true
	}
	m.mu.Unlock()
	if proxy != nil {
		if spec.Console != nil {
			if err := proxy.SetTarget("http://127.0.0.1:" + strconv.Itoa(hostPort)); err != nil {
				return m.crash(ctx, plugin, row, nil, err)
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
	m.emit(ctx, plugin, row, ServiceState{ID: id, State: stateReady, HostPort: hostPort, ProxyPort: proxyPort, Env: env})
	return nil
}

// crash reports the terminal state for a failed step. A listener created in
// this pass is closed so its port does not leak; one reused from an earlier
// pass keeps serving the previous container.
func (m *Manager) crash(ctx context.Context, plugin string, row *serviceRuntime, created *ConsoleProxy, err error) error {
	if created != nil {
		_ = created.Close()
		m.mu.Lock()
		if row.proxy == created {
			row.proxy = nil
			row.serving = false
		}
		m.mu.Unlock()
	}
	m.emit(ctx, plugin, row, ServiceState{ID: row.state.ID, State: stateCrashed, Error: err.Error()})
	return err
}

// resolveServiceEnv resolves the placeholders in the service's env: secrets
// from disk, the service's own proxy coordinates from this pass. Anything
// else was rejected by manifest validation.
func resolveServiceEnv(dataDir, id string, spec *ServiceSpec, proxyPort int) (map[string]string, error) {
	out := make(map[string]string, len(spec.Env))
	for key, value := range spec.Env {
		var unresolved error
		resolved := manifestVarRe.ReplaceAllStringFunc(value, func(ph string) string {
			m := manifestVarRe.FindStringSubmatch(ph)
			if m[2] != "" {
				if secret, ok := readSecret(dataDir, m[2]); ok {
					return secret
				}
				unresolved = fmt.Errorf("secret %s is not readable", m[2])
				return ph
			}
			if proxyPort <= 0 {
				unresolved = fmt.Errorf("%s needs a console proxy", ph)
				return ph
			}
			if m[4] == "proxyPort" {
				return strconv.Itoa(proxyPort)
			}
			return "http://127.0.0.1:" + strconv.Itoa(proxyPort)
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
// Stop and orphan recovery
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
		volumeFrom string
		proxy      *ConsoleProxy
	}
	stops := make([]svcStop, 0, len(rt.services))
	for _, id := range slices.Sorted(maps.Keys(rt.services)) {
		svc := rt.services[id]
		stop := svcStop{id: id, keepData: true, proxy: svc.proxy}
		if spec := svc.spec; spec != nil && rt.pieces != nil && rt.pieces.Manifest != nil {
			stop.keepData = spec.KeepData
			if spec.Volume != nil {
				stop.volumeFrom = substitutePluginVars(spec.Volume.From, rt.pieces.RootPath, m.dataDir(plugin), m.cacheDir())
			}
		} else if st, ok := m.healedState(plugin, id); ok {
			stop.keepData = st.KeepData
			stop.volumeFrom = st.VolumeFrom
		}
		stops = append(stops, stop)
	}
	m.mu.Unlock()

	for _, stop := range stops {
		m.downService(ctx, plugin, stop.id, stop.keepData)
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
	composePath := filepath.Join(m.dataDir(plugin), "services", id, "compose.yml")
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
	states, _ := filepath.Glob(filepath.Join(dataDir, "services", "*", "state.json"))
	for _, path := range states {
		st, err := readServiceStateFile(path)
		if err != nil {
			keepData = true
			continue
		}
		st = dropForeignVolumeFrom(plugin, filepath.Base(filepath.Dir(path)), dataDir, st)
		keepData = keepData && st.KeepData
		if st.VolumeFrom != "" {
			volumes = append(volumes, st.VolumeFrom)
		}
	}
	for _, path := range states {
		composePath := filepath.Join(filepath.Dir(path), "compose.yml")
		if _, err := os.Stat(composePath); err != nil {
			continue
		}
		args := []string{"compose", "-p", project, "-f", composePath, "down"}
		if !keepData {
			args = append(args, "-v")
		}
		if _, stderr, err := m.runner.Run(ctx, "docker", args...); err != nil {
			slog.Warn("plugins: orphan compose down", "plugin", plugin, "error", cmdFailure(stderr, err))
		}
		break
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
// pieces (disabled or deleted) and forgets them. An unloadable plugin dir
// keeps its containers (same judgment as the sweep).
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
			slog.Warn("plugins: plugin present but unloadable, leaving its containers alone", "plugin", name, "error", err)
			continue
		}
		m.stopPlugin(ctx, name)
		m.mu.Lock()
		delete(m.managed, name)
		m.mu.Unlock()
	}
}
