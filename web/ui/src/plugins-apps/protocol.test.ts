// protocol.js unit tests: the apps bridge normalizes the gateway's
// /api/connections list into one status frame. The gateway is the daemon's
// managed service: the module reads its state from host.serviceState on every
// status and takes the bearer and address from the ready service. The module
// top-level reads host.config and registers host.channel('apps') on import, so
// every test installs a fresh globalThis.host and re-imports the module
// (vi.resetModules) to get clean config and cache state.
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest'

type FetchCall = { url: string; opts?: { headers?: Record<string, string> } }
type FetchResult = { status: number; body: string }
type FetchImpl = (url: string) => Promise<FetchResult>
type ServiceState = Record<string, unknown> | null

// HostStub IS the object installed as globalThis.host: the module reads
// config/channel/fetch/log/serviceState off it, the tests read the
// observation fields (chLog, fetchLog, onMessage) off the same object.
interface HostStub {
  config: Record<string, unknown> | null
  channelNames: string[]
  fetchLog: FetchCall[]
  log: ReturnType<typeof vi.fn>
  chLog: string[]
  onMessage: ((m: string) => void) | null
  channel: (name: string) => { send: (s: string) => void; onMessage: (cb: (m: string) => void) => void }
  fetch: (url: string, opts?: { headers?: Record<string, string> }) => Promise<FetchResult>
  serviceState: Mock<() => ServiceState>
}

// The gateway's list: two credential connections (one needing a reauth) and
// one auto-generated virtual entry. The virtual flag is the whole split: the
// card's groups follow the same rows as the agent's apps.list().
const CONNECTIONS_BODY = JSON.stringify([
  {
    id: 'github:default',
    service: 'github',
    connectionName: 'default',
    authType: 'oauth2',
    configured: true,
    status: 'active',
    virtual: false,
    default: true,
    profile: { accountId: 'octo', displayName: 'octo-account', grantedScopes: [] },
  },
  {
    id: 'gmail:default',
    service: 'gmail',
    connectionName: 'default',
    authType: 'oauth2',
    configured: true,
    status: 'reauth_required',
    virtual: false,
    default: true,
    profile: { accountId: 'g', displayName: 'gmail-account', grantedScopes: [] },
  },
  {
    id: 'arxiv:default',
    service: 'arxiv',
    connectionName: 'default',
    authType: 'no_auth',
    configured: true,
    virtual: true,
    default: true,
    profile: { accountId: 'arxiv:public', displayName: 'arXiv Public', grantedScopes: [] },
  },
])

// The generated admin token the managed gateway was started with: it lives
// in the service's env (and in the process env), never in a frame or a log line.
const MANAGED_TOKEN = 'q7Z-managed-admin-token-0000='
// What the host answers for the ready managed service: the Manager's shape
// (json tag names; env only on the ready state).
const READY: ServiceState = { id: 'oc', state: 'ready', hostPort: 34567, proxyPort: 41001, env: { OOMOL_CONNECT_ADMIN_TOKEN: MANAGED_TOKEN } }
const READY_VIEW = { id: 'oc', state: 'ready', hostPort: 34567, proxyPort: 41001 }
// The admin API as the module derives it from the service.
const API = 'http://127.0.0.1:34567'
// Every ready status frame opens with these placing fields, whatever the
// admin calls then answer.
const READY_HEAD = { type: 'status', service: READY_VIEW }

// The public icon catalog: a separate, bearer-less host. Tests never touch
// the real one — okImpl answers any URL ending in the path, and tests that
// care about the URL set catalogUrl explicitly.
const CATALOG_PATH = '/public/v1/apps'
const DEFAULT_CATALOG_URL = 'https://connector.oomol.com' + CATALOG_PATH
const GITHUB_ICON = 'https://static.oomol.com/logo/third-party/github.svg'
const ARXIV_ICON = 'https://static.oomol.com/logo/third-party/arxiv.svg'
const WIND_ICON = 'https://static.oomol.com/logo/third-party/wind.svg'
const OTHER_ICON = 'https://static.oomol.com/logo/third-party/other.svg'
const CATALOG_BODY = JSON.stringify({
  data: [
    { service: 'github', iconUrl: GITHUB_ICON },
    { service: 'arxiv', iconUrl: ARXIV_ICON },
    { service: 'gmail' },
    { service: 'arxiv', iconUrl: 42 },
    { iconUrl: 'https://static.oomol.com/orphan.svg' },
    null,
  ],
})

// Names come from the list's own profile.displayName, never a catalog: the
// account label is what the user named the connection. The gateway labels its
// virtual rows "<Provider> Public"; the module drops that suffix.
const CONNECTED = [
  { service: 'github', name: 'octo-account', state: 'ok', iconUrl: GITHUB_ICON },
  { service: 'gmail', name: 'gmail-account', state: 'reauth' },
]
const NOAUTH = [{ service: 'arxiv', name: 'arXiv', iconUrl: ARXIV_ICON }]
// The ready frame with the catalog fetched: the full normalization, pinned.
const READY_STATUS = { ...READY_HEAD, connected: CONNECTED, noauth: NOAUTH }
// A failed admin call after the service is ready: the placing fields stay
// (the card keeps its console), the error names the outage.
const UNREACHABLE = { ...READY_HEAD, error: 'gateway_unreachable' }

function makeHost(config: Record<string, unknown> | null, impl: FetchImpl): HostStub {
  const host: HostStub = {
    config,
    channelNames: [],
    fetchLog: [],
    log: vi.fn(),
    chLog: [],
    onMessage: null,
    channel: (name) => {
      host.channelNames.push(name)
      return {
        send: (s: string) => {
          host.chLog.push(s)
        },
        onMessage: (cb: (m: string) => void) => {
          host.onMessage = cb
        },
      }
    },
    fetch: (url, opts) => {
      host.fetchLog.push({ url, opts })
      return impl(url)
    },
    // Unwired by default: host.serviceState answers null.
    serviceState: vi.fn<() => ServiceState>(() => null),
  }
  ;(globalThis as Record<string, unknown>).host = host
  return host
}

async function load(): Promise<HostStub> {
  vi.resetModules()
  await import('../../plugins-apps/protocol.js')
  const host = (globalThis as Record<string, unknown>).host as HostStub
  if (!host.onMessage) throw new Error('protocol.js never registered ch.onMessage')
  return host
}

// setImmediate hop flushes the fetch→parse→reply promise chain.
const tick = (): Promise<void> => new Promise<void>((resolve) => setImmediate(resolve))

async function sendFrame(host: HostStub, frame: unknown): Promise<void> {
  host.onMessage!(JSON.stringify(frame))
  await tick()
  await tick()
}
const sendStatus = (host: HostStub): Promise<void> => sendFrame(host, { type: 'status' })
// A daemon push (ProtocolRunner.Notify) arrives through the same onMessage.
const notify = (host: HostStub, service: unknown, extra: Record<string, unknown> = {}): Promise<void> =>
  sendFrame(host, { type: 'service', service, ...extra })

function replies(host: HostStub): unknown[] {
  return host.chLog.map((s) => JSON.parse(s))
}

// The admin calls only (the catalog is a third-party host).
const adminCalls = (host: HostStub): FetchCall[] => host.fetchLog.filter((c) => c.url.includes('/api/'))
const connectionsCalls = (host: HostStub): FetchCall[] => host.fetchLog.filter((c) => c.url.endsWith('/api/connections'))

const okImpl: FetchImpl = async (url) => {
  if (url.endsWith('/api/connections')) return { status: 200, body: CONNECTIONS_BODY }
  if (url.endsWith(CATALOG_PATH)) return { status: 200, body: CATALOG_BODY }
  throw new Error('unexpected url ' + url)
}

describe('apps protocol bridge', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })
  afterEach(() => {
    delete (globalThis as Record<string, unknown>).host
  })

  it('opens exactly one channel named apps on import', async () => {
    makeHost({}, okImpl)
    const host = await load()
    expect(host.channelNames).toEqual(['apps'])
    expect(host.onMessage).toBeTypeOf('function')
  })

  describe('status', () => {
    it('answers ready from host.serviceState: bearer and URL from the service, console through the proxy, env never on the wire', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(host.serviceState).toHaveBeenCalledTimes(1)
      expect(host.serviceState).toHaveBeenCalledWith('oc')
      // The one admin call plus the public catalog: nothing else is fetched.
      expect(host.fetchLog.map((c) => c.url)).toEqual([API + '/api/connections', DEFAULT_CATALOG_URL])
      expect(adminCalls(host)[0].opts?.headers).toEqual({ Authorization: 'Bearer ' + MANAGED_TOKEN })
      // The catalog is public and third-party: it gets the request, never the bearer.
      expect(host.fetchLog[1].opts?.headers).toBeUndefined()
      expect(replies(host)).toEqual([READY_STATUS])
      // The generated token is the gateway's secret: not in the frame, and
      // the frame carries no env key at all.
      expect(host.chLog.join('\n')).not.toContain(MANAGED_TOKEN)
      expect(host.chLog.join('\n')).not.toContain('env')
      expect(JSON.stringify(host.log.mock.calls)).not.toContain(MANAGED_TOKEN)
    })

    it('a ready service without a proxy omits proxyPort (no console to open)', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue({ ...READY, proxyPort: 0 })
      await sendStatus(host)
      expect(replies(host)[0]).toMatchObject({ service: { id: 'oc', state: 'ready', hostPort: 34567 } })
      expect((replies(host)[0].service as Record<string, unknown>).proxyPort).toBeUndefined()
    })

    // Not ready: no fetch, the service as the card may see it, and the
    // error says whether the daemon is on it or the user has to act.
    it.each([
      ['pulling', { id: 'oc', state: 'pulling' }, { id: 'oc', state: 'pulling' }, 'service_pending'],
      ['missing', { id: 'oc', state: 'missing' }, { id: 'oc', state: 'missing' }, 'service_missing'],
      ['starting', { id: 'oc', state: 'starting' }, { id: 'oc', state: 'starting' }, 'service_pending'],
      // A stopped service reads as the same wait as starting.
      ['stopped', { id: 'oc', state: 'stopped' }, { id: 'oc', state: 'stopped' }, 'service_pending'],
      ['no-docker', { id: 'oc', state: 'no-docker' }, { id: 'oc', state: 'no-docker' }, 'service_unavailable'],
      ['no-compose', { id: 'oc', state: 'no-compose' }, { id: 'oc', state: 'no-compose' }, 'service_unavailable'],
      ['crashed', { id: 'oc', state: 'crashed', error: 'exit 1' }, { id: 'oc', state: 'crashed', error: 'exit 1' }, 'service_unavailable'],
    ])('%s answers without a fetch, service as reported, %s', async (_name, state, view, error) => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue(state)
      await sendStatus(host)
      expect(host.fetchLog).toEqual([])
      expect(replies(host)).toEqual([{ type: 'status', service: view, error }])
    })

    it('a crashed service is service_unavailable with the last error verbatim', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue({ id: 'oc', state: 'crashed', error: 'exit 137: Exited (137) 2 minutes ago' })
      await sendStatus(host)
      expect(replies(host)).toEqual([
        {
          type: 'status',
          service: { id: 'oc', state: 'crashed', error: 'exit 137: Exited (137) 2 minutes ago' },
          error: 'service_unavailable',
        },
      ])
      expect(host.fetchLog).toEqual([])
    })

    // Unwired or untracked: the same "wait" the Manager reports for a service
    // it has not heard of yet, under the manifest's service id.
    it('host.serviceState null answers a starting oc', async () => {
      makeHost({}, okImpl)
      const host = await load()
      await sendStatus(host)
      expect(replies(host)).toEqual([{ type: 'status', service: { id: 'oc', state: 'starting' }, error: 'service_pending' }])
      expect(host.fetchLog).toEqual([])
    })

    it('a state without an id is reported under the manifest service id', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue({ state: 'starting' })
      await sendStatus(host)
      expect((replies(host)[0] as Record<string, unknown>).service).toEqual({ id: 'oc', state: 'starting' })
    })

    it('splits the one connections list on the virtual flag, bearer on that admin call only', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([READY_STATUS])
      expect(adminCalls(host).map((c) => c.url)).toEqual([API + '/api/connections'])
      expect(adminCalls(host)[0].opts?.headers).toEqual({ Authorization: 'Bearer ' + MANAGED_TOKEN })
    })

    it('catalogUrl overrides the public default; the admin address comes from the service port', async () => {
      makeHost({ catalogUrl: 'http://catalog.test' + CATALOG_PATH }, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(host.fetchLog.map((c) => c.url)).toEqual([API + '/api/connections', 'http://catalog.test/public/v1/apps'])
      expect(replies(host)[0]).toMatchObject({ service: READY_VIEW })
    })

    it('non-status and non-JSON frames are ignored', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      host.onMessage!('not json')
      host.onMessage!(JSON.stringify({ type: 'refresh' }))
      host.onMessage!(JSON.stringify({ error: 'gateway_unreachable' }))
      await tick()
      expect(host.chLog).toEqual([])
      expect(host.fetchLog).toEqual([])
    })

    // virtual:true is the no-login group whatever else the row carries; every
    // other row is a credential connection. A row without a profile (or with
    // an empty label) names itself by its service id; a null row and a row
    // whose service is not a string are skipped.
    it('virtual rows go to noauth and the rest to connected, in list order, names from the profile or the service id', async () => {
      const connections = JSON.stringify([
        { service: 'ghost', authType: 'api_key', virtual: false, status: 'active', profile: { displayName: 'ghost-account' } },
        { service: 'v', virtual: true },
        { service: 'bare', status: 'active' },
        { service: 'vn', virtual: true, profile: { accountId: 'x', displayName: 'V Named', grantedScopes: [] } },
        { service: 'vf', virtual: true, profile: { displayName: '' } },
        { service: 42, virtual: true },
        null,
      ])
      const impl: FetchImpl = async (url) =>
        url.endsWith('/api/connections') ? { status: 200, body: connections } : okImpl(url)
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([
        {
          ...READY_HEAD,
          connected: [
            { service: 'ghost', name: 'ghost-account', state: 'ok' },
            { service: 'bare', name: 'bare', state: 'ok' },
          ],
          noauth: [
            { service: 'v', name: 'v' },
            { service: 'vn', name: 'V Named' },
            { service: 'vf', name: 'vf' },
          ],
        },
      ])
    })

    // The agent's apps.list() counts a credential connection as usable exactly
    // on status "active" (harness.js); the card maps the same rows the same
    // way, so a status the agent would not use never reads Active here.
    it('a connected row reads ok exactly on status active; any other status, or none, reads reauth', async () => {
      const connections = JSON.stringify([
        { service: 'live', virtual: false, status: 'active' },
        { service: 'expired', virtual: false, status: 'reauth_required' },
        { service: 'pending', virtual: false, status: 'pending' },
        { service: 'failed', virtual: false, status: 'error' },
        { service: 'silent', virtual: false },
        { service: 'cased', virtual: false, status: 'Active' },
      ])
      const impl: FetchImpl = async (url) =>
        url.endsWith('/api/connections') ? { status: 200, body: connections } : okImpl(url)
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([
        {
          ...READY_HEAD,
          connected: [
            { service: 'live', name: 'live', state: 'ok' },
            { service: 'expired', name: 'expired', state: 'reauth' },
            { service: 'pending', name: 'pending', state: 'reauth' },
            { service: 'failed', name: 'failed', state: 'reauth' },
            { service: 'silent', name: 'silent', state: 'reauth' },
            { service: 'cased', name: 'cased', state: 'reauth' },
          ],
          noauth: [],
        },
      ])
    })

    it('an empty connections list answers two empty groups', async () => {
      const impl: FetchImpl = async (url) =>
        url.endsWith('/api/connections') ? { status: 200, body: '[]' } : okImpl(url)
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([{ ...READY_HEAD, connected: [], noauth: [] }])
    })
  })

  describe('failed admin calls', () => {
    // The failed gateway answers carry the same placing fields (service with
    // its proxyPort) so the card keeps its console while the admin call
    // fails; the managed token is shown nowhere, so it is masked nowhere.
    it.each([
      ['refused 401', 401],
      ['refused 403', 403],
      ['unavailable 503', 503],
    ])('a %s on connections answers gateway_unreachable with service kept', async (_name, status) => {
      const impl: FetchImpl = async (url) =>
        url.endsWith('/api/connections') ? { status, body: 'nope' } : okImpl(url)
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([UNREACHABLE])
      expect(host.chLog.join('\n')).not.toContain(MANAGED_TOKEN)
      expect(JSON.stringify(host.log.mock.calls)).not.toContain(MANAGED_TOKEN)
    })

    // A valid JSON body with a failure status must still fail: the status
    // guard is the only thing standing between this and a parsed-but-wrong
    // payload being reported as a healthy result.
    it('non-200 with valid JSON body still answers gateway_unreachable', async () => {
      const impl: FetchImpl = async (url) =>
        url.endsWith('/api/connections') ? { status: 502, body: '[]' } : okImpl(url)
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([UNREACHABLE])
    })

    // A 200 carrying an error envelope (or any non-list) is an outage: it
    // must not render as "nothing connected".
    it.each([
      ['an object', '{}'],
      ['an error envelope', JSON.stringify({ ok: false, error: { code: 'x', message: 'y' } })],
      ['JSON null', 'null'],
    ])('a 200 that is %s answers gateway_unreachable, not an empty list', async (_name, body) => {
      const impl: FetchImpl = async (url) =>
        url.endsWith('/api/connections') ? { status: 200, body } : okImpl(url)
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([UNREACHABLE])
    })

    // The list is read on every status, so a refusal is never cached: the
    // next status asks again and heals once the gateway answers.
    it.each([
      ['401', 401],
      ['403', 403],
      ['503', 503],
    ])('a %s on connections is retried on the next status', async (_code, status) => {
      let refused = true
      const impl: FetchImpl = async (url) => {
        if (url.endsWith('/api/connections')) {
          if (refused) return { status, body: 'nope' }
          return { status: 200, body: CONNECTIONS_BODY }
        }
        return okImpl(url)
      }
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([UNREACHABLE])
      expect(connectionsCalls(host)).toHaveLength(1)
      refused = false
      await sendStatus(host)
      expect(replies(host)).toEqual([UNREACHABLE, READY_STATUS])
      expect(connectionsCalls(host)).toHaveLength(2)
    })

    it('unparseable JSON on connections answers gateway_unreachable', async () => {
      const impl: FetchImpl = async (url) =>
        url.endsWith('/api/connections') ? { status: 200, body: '{"trunc' } : okImpl(url)
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([UNREACHABLE])
    })
  })

  describe('service pushes', () => {
    it('a daemon push saying ready answers a full status (the frame carries no env, so the state is re-read)', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await notify(host, { id: 'oc', state: 'ready', hostPort: 34567, proxyPort: 41001 })
      expect(replies(host)).toEqual([READY_STATUS])
      expect(host.fetchLog.map((c) => c.url)).toEqual([API + '/api/connections', DEFAULT_CATALOG_URL])
    })

    it('a daemon push for a pending or unavailable state answers at once from the frame, without re-reading or fetching', async () => {
      makeHost({}, okImpl)
      const host = await load()
      await notify(host, { id: 'oc', state: 'pulling' })
      await notify(host, { id: 'oc', state: 'starting' })
      await notify(host, { id: 'oc', state: 'crashed', error: 'exit 1' })
      expect(host.serviceState).not.toHaveBeenCalled()
      expect(host.fetchLog).toEqual([])
      expect(replies(host)).toEqual([
        { type: 'status', service: { id: 'oc', state: 'pulling' }, error: 'service_pending' },
        { type: 'status', service: { id: 'oc', state: 'starting' }, error: 'service_pending' },
        { type: 'status', service: { id: 'oc', state: 'crashed', error: 'exit 1' }, error: 'service_unavailable' },
      ])
    })

    // A malformed push has nothing to show: no frame back, no fetch.
    it.each([[null], ['ready'], [42]])('a service push without a service object (%j) is ignored', async (service) => {
      makeHost({}, okImpl)
      const host = await load()
      await notify(host, service)
      expect(host.chLog).toEqual([])
      expect(host.fetchLog).toEqual([])
    })

    // The late registration is a fact about the live engines, not about the
    // service: once a frame said so, every status says so — through a
    // crash and back — because the engines' nil does not heal.
    it('toolsNewEnginesOnly is sticky: set by one push, echoed on every later status, cleared only by a module reload', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await notify(host, { id: 'oc', state: 'ready' }, { toolsNewEnginesOnly: true })
      expect((replies(host)[0] as Record<string, unknown>).toolsNewEnginesOnly).toBe(true)
      // A later ready push without the key: still echoed.
      await notify(host, { id: 'oc', state: 'ready' })
      expect((replies(host)[1] as Record<string, unknown>).toolsNewEnginesOnly).toBe(true)
      // Crashed (serviceState changed in step), push without the key: the
      // unavailable answer still says so.
      host.serviceState.mockReturnValue({ id: 'oc', state: 'crashed', error: 'exit 1' })
      await notify(host, { id: 'oc', state: 'crashed', error: 'exit 1' })
      expect(replies(host)[2]).toEqual({
        type: 'status',
        service: { id: 'oc', state: 'crashed', error: 'exit 1' },
        error: 'service_unavailable',
        toolsNewEnginesOnly: true,
      })
      // Back to ready, push without the key: the limit outlives the outage.
      host.serviceState.mockReturnValue(READY)
      await notify(host, { id: 'oc', state: 'ready' })
      expect(replies(host)[3]).toMatchObject({ service: READY_VIEW, toolsNewEnginesOnly: true })
      expect(replies(host)[3]).not.toHaveProperty('error')
      // Only a reload (fresh import) starts without it.
      const before = replies(host).length
      const fresh = await load()
      fresh.serviceState.mockReturnValue(READY)
      await sendStatus(fresh)
      expect(replies(fresh)).toHaveLength(before + 1)
      expect(replies(fresh).at(-1)).not.toHaveProperty('toolsNewEnginesOnly')
    })

    it('a plain status request never invents toolsNewEnginesOnly', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)[0]).not.toHaveProperty('toolsNewEnginesOnly')
    })
  })

  describe('icon catalog', () => {
    it('the icon catalog is fetched once per daemon lifetime across status frames, and concurrent frames share one fetch', async () => {
      makeHost({}, okImpl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      host.onMessage!(JSON.stringify({ type: 'status' }))
      host.onMessage!(JSON.stringify({ type: 'status' }))
      await tick()
      await tick()
      expect(connectionsCalls(host)).toHaveLength(2)
      expect(host.fetchLog.filter((c) => c.url.endsWith(CATALOG_PATH))).toHaveLength(1)
      expect(replies(host)).toHaveLength(2)
      for (const reply of replies(host)) expect(reply).toMatchObject({ connected: expect.any(Array) })
      await sendStatus(host)
      expect(host.fetchLog.filter((c) => c.url.endsWith(CATALOG_PATH))).toHaveLength(1)
      expect(replies(host)).toHaveLength(3)
    })

    // The catalog is decoration: a failed fetch must neither fail the status
    // nor poison the cache — the next status retries and heals.
    it('a failed catalog fetch leaves the status intact without iconUrl, and the next status retries', async () => {
      let catalogOk = false
      const impl: FetchImpl = async (url) => {
        if (url.endsWith(CATALOG_PATH)) {
          if (!catalogOk) throw new Error('ECONNREFUSED')
          return { status: 200, body: CATALOG_BODY }
        }
        return okImpl(url)
      }
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toEqual([
        {
          ...READY_HEAD,
          connected: [
            { service: 'github', name: 'octo-account', state: 'ok' },
            { service: 'gmail', name: 'gmail-account', state: 'reauth' },
          ],
          noauth: [{ service: 'arxiv', name: 'arXiv' }],
        },
      ])
      expect(host.fetchLog.filter((c) => c.url.endsWith(CATALOG_PATH))).toHaveLength(1)
      catalogOk = true
      await sendStatus(host)
      expect(replies(host)[1]).toEqual(READY_STATUS)
      expect(host.fetchLog.filter((c) => c.url.endsWith(CATALOG_PATH))).toHaveLength(2)
    })

    // The catalog is a third-party host: slow or blocked, it must not hold
    // the status. The answer goes out without icons after iconWaitMs; the
    // fetch keeps running, and when it lands the module pushes one status so
    // the card repaints with the icons without being reopened.
    it('a pending catalog does not hold the status; its arrival pushes the icons', async () => {
      let release!: (v: { status: number; body: string }) => void
      const pending = new Promise<{ status: number; body: string }>((r) => {
        release = r
      })
      const impl: FetchImpl = (url) => (url.endsWith(CATALOG_PATH) ? pending : okImpl(url))
      makeHost({ iconWaitMs: 20 }, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      // Only setTimeout is faked (tick() leans on a real setImmediate): the
      // race's deadline fires on demand instead of the test waiting it out.
      vi.useFakeTimers({ toFake: ['setTimeout'] })
      try {
        await sendStatus(host)
        await vi.advanceTimersByTimeAsync(20)
        await tick()
        expect(replies(host)).toHaveLength(1)
        expect(replies(host)[0]).toMatchObject({ connected: expect.any(Array) })
        expect(JSON.stringify(replies(host)[0])).not.toContain('iconUrl')
        release({ status: 200, body: CATALOG_BODY })
        for (let i = 0; i < 10; i++) await tick()
        // Pushed, not asked for: the second frame is the catalog's arrival.
        expect(replies(host)).toHaveLength(2)
        expect(replies(host)[1]).toEqual(READY_STATUS)
        // One push per landing: nothing else follows, and no second fetch.
        await tick()
        expect(replies(host)).toHaveLength(2)
        expect(host.fetchLog.filter((c) => c.url.endsWith(CATALOG_PATH))).toHaveLength(1)
      } finally {
        vi.useRealTimers()
      }
    })

    // A status still parked on its own connections fetch when the catalog
    // lands carries the icons itself (from the cache): no push on top, and
    // no bare answer either — a timer could not order this, so the module
    // counts in-flight statuses instead. A bare answer first, so the push
    // condition is actually armed when the catalog lands.
    it('a catalog landing while a status is in flight adds no push and that status carries the icons', async () => {
      const bare = {
        ...READY_HEAD,
        connected: CONNECTED.map(({ iconUrl: _i, ...row }) => row),
        noauth: NOAUTH.map(({ iconUrl: _i, ...row }) => row),
      }
      let releaseCatalog!: (v: { status: number; body: string }) => void
      let releaseConnections!: (v: { status: number; body: string }) => void
      const catalog = new Promise<{ status: number; body: string }>((r) => {
        releaseCatalog = r
      })
      const held = new Promise<{ status: number; body: string }>((r) => {
        releaseConnections = r
      })
      let connectionsCalls = 0
      const impl: FetchImpl = (url) => {
        if (url.endsWith(CATALOG_PATH)) return catalog
        if (url.endsWith('/api/connections')) {
          connectionsCalls++
          return connectionsCalls === 1 ? Promise.resolve({ status: 200, body: CONNECTIONS_BODY }) : held
        }
        return okImpl(url)
      }
      makeHost({ iconWaitMs: 20 }, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      vi.useFakeTimers({ toFake: ['setTimeout'] })
      try {
        host.onMessage!(JSON.stringify({ type: 'status' }))
        await vi.advanceTimersByTimeAsync(20)
        await tick()
        expect(replies(host)).toEqual([bare])
        host.onMessage!(JSON.stringify({ type: 'status' }))
        await tick()
        releaseCatalog({ status: 200, body: CATALOG_BODY })
        for (let i = 0; i < 5; i++) await tick()
        expect(replies(host)).toEqual([bare])
        releaseConnections({ status: 200, body: CONNECTIONS_BODY })
        for (let i = 0; i < 10; i++) await tick()
        expect(replies(host)).toEqual([bare, READY_STATUS])
      } finally {
        vi.useRealTimers()
      }
    })

    it.each([
      ['non-200', { status: 503, body: 'nope' }],
      ['unparseable', { status: 200, body: '{"trunc' }],
      ['wrong shape', { status: 200, body: JSON.stringify({ data: 'nope' }) }],
      ['missing data', { status: 200, body: '{}' }],
      ['JSON null', { status: 200, body: 'null' }],
    ])('a %s catalog never fails the status and is retried', async (_name, result) => {
      const impl: FetchImpl = async (url) => (url.endsWith(CATALOG_PATH) ? result : okImpl(url))
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      expect(replies(host)).toMatchObject([{ connected: expect.any(Array), noauth: expect.any(Array) }])
      const first = replies(host)[0] as { connected: object[]; noauth: object[] }
      expect(first.connected).toHaveLength(2)
      expect(first.noauth).toHaveLength(1)
      for (const item of [...first.connected, ...first.noauth]) {
        expect(item).not.toHaveProperty('iconUrl')
      }
      await sendStatus(host)
      expect(host.fetchLog.filter((c) => c.url.endsWith(CATALOG_PATH))).toHaveLength(2)
    })

    // A well-formed but empty catalog is a success, not a failure: it caches
    // like any other answer instead of refetching on every status.
    it('an empty catalog is cached', async () => {
      const impl: FetchImpl = async (url) =>
        url.endsWith(CATALOG_PATH) ? { status: 200, body: '{"data":[]}' } : okImpl(url)
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      await sendStatus(host)
      expect(host.fetchLog.filter((c) => c.url.endsWith(CATALOG_PATH))).toHaveLength(1)
    })

    // One status against a hand-built catalog and one credential row per
    // service: these cases care only about which iconUrl lands on which row.
    async function iconRows(catalog: unknown[], services: string[]): Promise<Record<string, unknown>[]> {
      const rowsBody = JSON.stringify(services.map((service) => ({ service, status: 'active' })))
      const impl: FetchImpl = async (url) => {
        if (url.endsWith(CATALOG_PATH)) return { status: 200, body: JSON.stringify({ data: catalog }) }
        if (url.endsWith('/api/connections')) return { status: 200, body: rowsBody }
        throw new Error('unexpected url ' + url)
      }
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      return (replies(host)[0] as { connected: Record<string, unknown>[] }).connected
    }

    // The gateway names some rows after the provider rather than the catalog
    // service (Wind's catalog entry is "wind", its connection "aifinmarket"),
    // and the catalog carries the other name in searchAliases — the match the
    // upstream console makes and the card must make too.
    it('a row whose service is a catalog entry alias gets that entry icon', async () => {
      const rows = await iconRows([{ service: 'wind', iconUrl: WIND_ICON, searchAliases: ['AIFinMarket'] }], ['aifinmarket'])
      expect(rows).toEqual([{ service: 'aifinmarket', name: 'aifinmarket', state: 'ok', iconUrl: WIND_ICON }])
    })

    // Aliases are written by the user, so the name is compared normalized:
    // surrounding and inner whitespace and case carry no meaning, and a
    // non-string in the array is not a name.
    it('aliases are matched on the normalized name and non-strings are ignored', async () => {
      const rows = await iconRows(
        [{ service: 'wind', iconUrl: WIND_ICON, searchAliases: ['  AI Fin  Market ', null, 42] }],
        ['aifinmarket'],
      )
      expect(rows).toEqual([{ service: 'aifinmarket', name: 'aifinmarket', state: 'ok', iconUrl: WIND_ICON }])
    })

    // Only the whole normalized name matches: neither a longer service that
    // starts with an alias nor a shorter one reaches across.
    it('aliases are not matched by prefix or substring', async () => {
      const rows = await iconRows([{ service: 'wind', iconUrl: WIND_ICON, searchAliases: ['AIFinMarket'] }], [
        'windx',
        'aifin',
      ])
      expect(rows).toEqual([
        { service: 'windx', name: 'windx', state: 'ok' },
        { service: 'aifin', name: 'aifin', state: 'ok' },
      ])
      for (const row of rows) expect(row).not.toHaveProperty('iconUrl')
    })

    // An entry without a usable iconUrl contributes nothing to the map, its
    // aliases included — a row is left bare rather than half-matched.
    it('an alias on an entry without an iconUrl resolves nothing', async () => {
      const rows = await iconRows([{ service: 'wind', searchAliases: ['AIFinMarket'] }], ['aifinmarket'])
      expect(rows).toEqual([{ service: 'aifinmarket', name: 'aifinmarket', state: 'ok' }])
      expect(rows[0]).not.toHaveProperty('iconUrl')
    })

    // The service key is the authority and an alias only the fallback, so a
    // row named after a real service never takes another entry's icon — in
    // either catalog order.
    it('a service key wins over another entry alias that normalizes to it', async () => {
      const rows = await iconRows(
        [
          { service: 'wind', iconUrl: WIND_ICON },
          { service: 'other', iconUrl: OTHER_ICON, searchAliases: ['Wind'] },
        ],
        ['wind', 'other'],
      )
      expect(rows).toEqual([
        { service: 'wind', name: 'wind', state: 'ok', iconUrl: WIND_ICON },
        { service: 'other', name: 'other', state: 'ok', iconUrl: OTHER_ICON },
      ])
    })

    it('a service key wins even when the alias was registered first', async () => {
      const rows = await iconRows(
        [
          { service: 'other', iconUrl: OTHER_ICON, searchAliases: ['Wind'] },
          { service: 'wind', iconUrl: WIND_ICON },
        ],
        ['wind'],
      )
      expect(rows).toEqual([{ service: 'wind', name: 'wind', state: 'ok', iconUrl: WIND_ICON }])
    })

    // The collision is skipped on the way in, not merely outranked at lookup:
    // service keys stay exact while alias keys are normalized, so a row whose
    // service differs from the service key only in case can only be reached
    // through an alias key — and that alias was never registered.
    it('an alias that collides with a service key is not registered', async () => {
      const rows = await iconRows(
        [
          { service: 'wind', iconUrl: WIND_ICON },
          { service: 'other', iconUrl: OTHER_ICON, searchAliases: ['WIND'] },
        ],
        ['Wind'],
      )
      expect(rows).toEqual([{ service: 'Wind', name: 'Wind', state: 'ok' }])
      expect(rows[0]).not.toHaveProperty('iconUrl')
    })

    // Two entries claiming one alias: the catalog's order decides, first wins.
    it('the first entry claiming an alias keeps it', async () => {
      const rows = await iconRows(
        [
          { service: 'wind', iconUrl: WIND_ICON, searchAliases: ['AIFinMarket'] },
          { service: 'other', iconUrl: OTHER_ICON, searchAliases: ['AIFinMarket'] },
        ],
        ['aifinmarket'],
      )
      expect(rows).toEqual([{ service: 'aifinmarket', name: 'aifinmarket', state: 'ok', iconUrl: WIND_ICON }])
    })

    // The alias pass runs after every service key is in the map, so an entry
    // listed before the service its alias names cannot claim that name.
    it('an alias never claims a service key whichever order the catalog lists them in', async () => {
      const rows = await iconRows(
        [
          { service: 'other', iconUrl: OTHER_ICON, searchAliases: ['WIND'] },
          { service: 'wind', iconUrl: WIND_ICON },
        ],
        ['Wind'],
      )
      expect(rows).toEqual([{ service: 'Wind', name: 'Wind', state: 'ok' }])
      expect(rows[0]).not.toHaveProperty('iconUrl')
    })
  })

  // Only the gateway's virtual rows carry its "<Provider> Public" label; a
  // credential connection the user named "... Public" keeps that name.
  describe('virtual row names', () => {
    it('drops the Public suffix from virtual rows and leaves credential names alone', async () => {
      const rows = JSON.parse(CONNECTIONS_BODY) as { profile: { displayName: string } }[]
      rows[1].profile.displayName = 'Work Public'
      const impl: FetchImpl = async (url) =>
        url.endsWith('/api/connections') ? { status: 200, body: JSON.stringify(rows) } : okImpl(url)
      makeHost({}, impl)
      const host = await load()
      host.serviceState.mockReturnValue(READY)
      await sendStatus(host)
      const reply = replies(host)[0] as { connected: { name: string }[]; noauth: { name: string }[] }
      expect(reply.noauth.map((r) => r.name)).toEqual(['arXiv'])
      expect(reply.connected.map((r) => r.name)).toEqual(['octo-account', 'Work Public'])
    })
  })
})
