// Local/remote daemon target switch, shared by the header popup and the
// settings card. Two storage backends behind one interface: the Android
// shell (window.GBotNative → Kotlin prefs) and everything else (browser /
// wails window → this origin's localStorage + location.assign with a
// #from= return path). The two never sync — each origin owns its list.

export interface RemoteTarget {
  name: string
  host: string
  port: number
}
export const WEB_REMOTES_KEY = 'wui_remotes'
export const LOCAL_TARGET = 'local'

/** The device-local daemon's page — bridge restart and the home target share this test. */
export function isLoopbackHost(hostname: string): boolean {
  // location.hostname keeps the brackets on IPv6 ('[::1]'); Kotlin's Uri.getHost() strips them.
  const h = hostname.startsWith('[') && hostname.endsWith(']') ? hostname.slice(1, -1) : hostname
  // wails.localhost is the Windows desktop shell's origin for the same local
  // daemon (Chromium resolves *.localhost to loopback); without it the shell
  // reads as a remote endpoint.
  return h === '127.0.0.1' || h === 'localhost' || h === '::1' || h === 'wails.localhost'
}

/** '#from=<encoded origin>' → normalized origin; null when absent or not an http(s) origin. */
export function parseFromHash(hash: string): string | null {
  if (!hash.startsWith('#')) return null
  const raw = new URLSearchParams(hash.slice(1)).get('from')
  if (!raw) return null
  try {
    const u = new URL(raw)
    if ((u.protocol !== 'http:' && u.protocol !== 'https:') || !u.host) return null
    return u.origin
  } catch {
    return null
  }
}

/** Navigation URL for an endpoint — mirrors Kotlin buildTargetUrl (full-origin hosts carry scheme/port/path), except an authority without its own port takes the entered one. The endpoint's name rides along in the hash: the remote page cannot read the home origin's list (origin isolation), and Android shows the name only because its shell injects it. */
export function buildRemoteUrl(entry: RemoteTarget, fromOrigin: string): string {
  const scheme = /^(https?:\/\/)([^/?#]+)((?:\/.*)?)$/.exec(entry.host)
  let base: string
  if (scheme) {
    // The port field and a scheme host describe ONE origin: an authority
    // without its own port takes the entered port — dropping it points the
    // switch at scheme-default 80/443, where no daemon listens. "Own port"
    // is tested on the userinfo-stripped hostport: [::1]'s colons and
    // user:pass@'s are not port separators. An authority that already has
    // a port wins (the field is stale there).
    const hostport = scheme[2].slice(scheme[2].lastIndexOf('@') + 1)
    const authority = /:\d*$/.test(hostport) || entry.port <= 0 ? scheme[2] : `${scheme[2]}:${entry.port}`
    base = `${scheme[1]}${authority}${scheme[3] ?? ''}`.replace(/\/+$/, '') + '/'
  } else {
    base = `http://${entry.host}:${entry.port}/`
  }
  const name = entry.name ? `&name=${encodeURIComponent(entry.name)}` : ''
  return `${base}#from=${encodeURIComponent(fromOrigin)}${name}`
}

/** The endpoint name a switching page carried along in its hash; null when absent. */
export function parseNameFromHash(hash: string): string | null {
  if (!hash.startsWith('#')) return null
  const raw = new URLSearchParams(hash.slice(1)).get('name')
  return raw ? raw : null
}

/** Lenient: never throws; non-array → []; non-object elements skipped; missing fields → ''/0. */
export function parseRemoteTargets(json: string): RemoteTarget[] {
  let parsed: unknown
  try {
    parsed = JSON.parse(json)
  } catch {
    return []
  }
  if (!Array.isArray(parsed)) return []
  const out: RemoteTarget[] = []
  for (const e of parsed) {
    if (typeof e !== 'object' || e === null) continue
    const o = e as Record<string, unknown>
    out.push({
      name: typeof o.name === 'string' ? o.name : '',
      host: typeof o.host === 'string' ? o.host : '',
      port: typeof o.port === 'number' ? o.port : 0,
    })
  }
  return out
}

interface BridgeHost {
  getRemoteTargets?: () => string
  setRemoteTargets?: (json: string) => boolean
  switchTo?: (name: string) => void
}
interface InjectedTargetState {
  target: string
  current: string
}
export interface PickerLocal {
  active: boolean
}
export interface PickerModel {
  local: PickerLocal | null
  remotes: { entry: RemoteTarget; active: boolean }[]
}
interface StoreBase {
  /** Raw JSON array text ('[]' when nothing saved or the read threw) — the settings prefill keeps its lenient per-field fallbacks. */
  rawList(): string
  /** Whole-list persist. false = backend rejected with its own toast; THROWS when storage itself failed or the bridge threw (caller toasts). */
  save(next: RemoteTarget[]): boolean
  /** 'local' → the local origin; a name → that endpoint with #from = the HOME origin (falls back to the current origin when the page has none). Unknown name / 'local' without a home: no-op. */
  switchTo(name: string): void
  /** Popup model, rebuilt at every open so saved endpoints appear without a reload. */
  picker(): PickerModel
  wordmark(): string
}
export type TargetStore =
  | (StoreBase & { backend: 'bridge'; applyTarget(payloadJson: string): void })
  | (StoreBase & { backend: 'web' })

export function createTargetStore(): TargetStore {
  const host = (window as unknown as { GBotNative?: BridgeHost }).GBotNative
  return host ? bridgeStore(host) : webStore()
}

function bridgeStore(host: BridgeHost): TargetStore {
  let state: InjectedTargetState | null = null
  const remoteActive = () => state?.target === 'remote'
  const list = () => {
    try {
      return parseRemoteTargets(host.getRemoteTargets?.() ?? '[]')
    } catch {
      return []
    }
  }
  return {
    backend: 'bridge',
    applyTarget: (payloadJson) => {
      try {
        state = JSON.parse(payloadJson) as InjectedTargetState
      } catch {
        // malformed injection — keep the last known state
      }
    },
    rawList: () => host.getRemoteTargets?.() ?? '[]',
    save: (next) => host.setRemoteTargets?.(JSON.stringify(next)) !== false,
    switchTo: (name) => host.switchTo?.(name),
    picker: () => ({
      local: { active: !remoteActive() },
      remotes: list().map((entry) => ({ entry, active: remoteActive() && entry.name === state?.current })),
    }),
    wordmark: () => (remoteActive() && state?.current ? state.current : 'GBot'),
  }
}

function webStore(): TargetStore {
  const home = () => isLoopbackHost(location.hostname)
  const localOrigin = (): string | null => (home() ? location.origin : parseFromHash(location.hash))
  // getItem itself throws when storage is disabled by policy — mirror the
  // bridge path (getRemoteTargets throwing → '[]') so the read degrades silently.
  const readRaw = (): string => {
    try {
      return localStorage.getItem(WEB_REMOTES_KEY) ?? '[]'
    } catch {
      return '[]'
    }
  }
  const list = () => parseRemoteTargets(readRaw())
  return {
    backend: 'web',
    rawList: readRaw,
    // Not caught: a write failure is the caller's to toast (read fails silent, write fails loud).
    save: (next) => {
      localStorage.setItem(WEB_REMOTES_KEY, JSON.stringify(next))
      return true
    },
    switchTo: (name) => {
      if (name === LOCAL_TARGET) {
        const lo = localOrigin()
        if (lo !== null) location.assign(`${lo}/`)
        return
      }
      const entry = list().find((e) => e.name === name)
      // Pass HOME through: the return path is always home, never the previous
      // hop; only a page without #from degrades to its own origin.
      if (entry) location.assign(buildRemoteUrl(entry, localOrigin() ?? location.origin))
    },
    picker: () => {
      const lo = localOrigin()
      // The local row renders exactly like Android's: label 本地, no address
      // echo — on a remote page an inactive click returns to the #from home.
      return {
        local: lo === null ? null : { active: home() },
        remotes: list().map((entry) => ({ entry, active: false })),
      }
    },
    wordmark: () => parseNameFromHash(location.hash) ?? (home() ? 'GBot' : location.host),
  }
}
