import { describe, it, expect, vi, afterEach, beforeEach } from 'vitest'
import {
  createTargetStore,
  isLoopbackHost,
  parseFromHash,
  parseNameFromHash,
  buildRemoteUrl,
  parseRemoteTargets,
  type RemoteTarget,
} from './target_store'

describe('target_store pure helpers', () => {
  it('isLoopbackHost admits exactly the loopback names plus the wails shell origin', () => {
    expect(isLoopbackHost('127.0.0.1')).toBe(true)
    expect(isLoopbackHost('localhost')).toBe(true)
    expect(isLoopbackHost('::1')).toBe(true)
    // The Windows desktop shell serves the same local daemon from
    // wails.localhost; it must not read as a remote endpoint.
    expect(isLoopbackHost('wails.localhost')).toBe(true)
    expect(isLoopbackHost('wails.localhost.evil.com')).toBe(false)
    // WHATWG URL keeps the brackets on IPv6 hostnames — location.hostname's real shape.
    expect(isLoopbackHost('[::1]')).toBe(true)
    // Half a bracket pair is not the browser's shape: nothing is stripped,
    // and slice(1,-1) of these must not land on a loopback name either.
    expect(isLoopbackHost('[::1')).toBe(false)
    expect(isLoopbackHost('[::1x')).toBe(false)
    expect(isLoopbackHost('::1]')).toBe(false)
    expect(isLoopbackHost('x::1]')).toBe(false)
    expect(isLoopbackHost('100.117.35.55')).toBe(false)
    expect(isLoopbackHost('localhost.example')).toBe(false)
    expect(isLoopbackHost('')).toBe(false)
  })

  it('parseFromHash decodes the encoded home origin', () => {
    expect(parseFromHash('#from=http%3A%2F%2Flocalhost%3A8765')).toBe('http://localhost:8765')
  })

  it('parseFromHash accepts an unencoded origin and normalizes it', () => {
    expect(parseFromHash('#from=http://LocalHost:8765/')).toBe('http://localhost:8765')
  })

  it('parseFromHash accepts an https origin (both schemes, not http only)', () => {
    expect(parseFromHash('#from=https%3A%2F%2Fmachine.ts.net')).toBe('https://machine.ts.net')
  })

  it('parseFromHash returns the origin, never the userinfo', () => {
    // The echoed address must be the real navigation target: the userinfo is dropped.
    expect(parseFromHash('#from=http%3A%2F%2Flocalhost%3A8765%40evil.com')).toBe('http://evil.com')
  })

  it('parseFromHash reads from among other params', () => {
    expect(parseFromHash('#a=1&from=http%3A%2F%2Fnas.local%3A9000&b=2')).toBe('http://nas.local:9000')
  })

  it('parseFromHash rejects everything that is not an http(s) origin', () => {
    expect(parseFromHash('')).toBeNull()
    expect(parseFromHash('#')).toBeNull()
    expect(parseFromHash('#no-ar')).toBeNull()
    expect(parseFromHash('#from=')).toBeNull()
    expect(parseFromHash('#from=javascript%3Aalert(1)')).toBeNull()
    expect(parseFromHash('#from=file%3A%2F%2F%2Fetc')).toBeNull()
    // A non-http scheme WITH a host — only the protocol check rejects this
    // (javascript:/file: above have an empty host and would pass on that alone).
    expect(parseFromHash('#from=ftp%3A%2F%2Fnas.local')).toBeNull()
    expect(parseFromHash('#from=https%3A%2F%2F')).toBeNull()
    // No leading '#': the guard is the only thing telling these apart from a real hash.
    expect(parseFromHash('from=http%3A%2F%2Flocalhost%3A8765')).toBeNull()
    expect(parseFromHash('?from=http%3A%2F%2Flocalhost%3A8765')).toBeNull()
  })

  it('buildRemoteUrl: bare host gets http://host:port/ plus the encoded origin and name', () => {
    expect(buildRemoteUrl({ name: 'nas', host: 'nas.box.local', port: 9000 }, 'http://localhost:8765')).toBe(
      'http://nas.box.local:9000/#from=http%3A%2F%2Flocalhost%3A8765&name=nas',
    )
  })

  it('buildRemoteUrl: a scheme host without its own port takes the entered port — it must not be dropped', () => {
    // http://IP + a port field used to navigate to scheme-default 80, where
    // no daemon listens; the two fields describe one origin.
    expect(buildRemoteUrl({ name: 'srv', host: 'http://100.127.196.67', port: 8765 }, 'http://localhost:18765')).toBe(
      'http://100.127.196.67:8765/#from=http%3A%2F%2Flocalhost%3A18765&name=srv',
    )
    expect(buildRemoteUrl({ name: 'tail', host: 'https://machine.ts.net', port: 443 }, 'http://localhost:8765')).toBe(
      'https://machine.ts.net:443/#from=http%3A%2F%2Flocalhost%3A8765&name=tail',
    )
    expect(buildRemoteUrl({ name: 'nas', host: 'http://nas.local/base', port: 9000 }, 'http://localhost:8765')).toBe(
      'http://nas.local:9000/base/#from=http%3A%2F%2Flocalhost%3A8765&name=nas',
    )
    // The port separator test runs on the userinfo-stripped hostport: [::1]'s
    // colons and user:pass@'s colon are not port separators.
    expect(buildRemoteUrl({ name: 'v6', host: 'http://[::1]', port: 8765 }, 'http://localhost:8765')).toBe(
      'http://[::1]:8765/#from=http%3A%2F%2Flocalhost%3A8765&name=v6',
    )
    expect(buildRemoteUrl({ name: 'u', host: 'http://user:pass@nas.local', port: 9000 }, 'http://localhost:8765')).toBe(
      'http://user:pass@nas.local:9000/#from=http%3A%2F%2Flocalhost%3A8765&name=u',
    )
  })

  it('buildRemoteUrl carries the endpoint name so the remote page can show it (no name → no param)', () => {
    expect(buildRemoteUrl({ name: 'e5', host: 'http://100.127.196.67', port: 1234 }, 'http://localhost:8765')).toBe(
      'http://100.127.196.67:1234/#from=http%3A%2F%2Flocalhost%3A8765&name=e5',
    )
    expect(buildRemoteUrl({ name: '', host: 'http://100.127.196.67', port: 1234 }, 'http://localhost:8765')).toBe(
      'http://100.127.196.67:1234/#from=http%3A%2F%2Flocalhost%3A8765',
    )
  })

  it('parseNameFromHash decodes the carried name; absent or empty is null', () => {
    expect(parseNameFromHash('#from=http%3A%2F%2Flocalhost%3A8765&name=e5')).toBe('e5')
    expect(parseNameFromHash('#from=http%3A%2F%2Flocalhost%3A8765&name=%E6%A1%8C%E9%9D%A2%E6%9C%8D')).toBe('桌面服')
    expect(parseNameFromHash('#from=http%3A%2F%2Flocalhost%3A8765')).toBe(null)
    expect(parseNameFromHash('#name=e5')).toBe('e5')
    expect(parseNameFromHash('')).toBe(null)
  })

  it('buildRemoteUrl: a scheme authority with its own port wins over the field (slashes collapsed, path kept)', () => {
    expect(buildRemoteUrl({ name: 'nas', host: 'http://nas.local:9000/base', port: 1 }, 'http://localhost:8765')).toBe(
      'http://nas.local:9000/base/#from=http%3A%2F%2Flocalhost%3A8765&name=nas',
    )
    expect(buildRemoteUrl({ name: 'v6', host: 'http://[::1]:9000', port: 1 }, 'http://localhost:8765')).toBe(
      'http://[::1]:9000/#from=http%3A%2F%2Flocalhost%3A8765&name=v6',
    )
    expect(buildRemoteUrl({ name: 'tail', host: 'https://machine.ts.net:8443///', port: 1 }, 'http://localhost:8765')).toBe(
      'https://machine.ts.net:8443/#from=http%3A%2F%2Flocalhost%3A8765&name=tail',
    )
    // The scheme test is anchored: a scheme embedded mid-host is a bare host.
    expect(buildRemoteUrl({ name: 'x', host: 'evil.box/https://inner', port: 9000 }, 'http://localhost:8765')).toBe(
      'http://evil.box/https://inner:9000/#from=http%3A%2F%2Flocalhost%3A8765&name=x',
    )
  })

  it('buildRemoteUrl: a scheme host with a missing port (0) keeps the scheme default', () => {
    expect(buildRemoteUrl({ name: 'tail', host: 'https://machine.ts.net', port: 0 }, 'http://localhost:8765')).toBe(
      'https://machine.ts.net/#from=http%3A%2F%2Flocalhost%3A8765&name=tail',
    )
  })

  it('parseRemoteTargets: array passes through, anything else degrades to []', () => {
    expect(parseRemoteTargets('[]')).toEqual([])
    expect(parseRemoteTargets('{"not":"an array"}')).toEqual([])
    expect(parseRemoteTargets('not json')).toEqual([])
    expect(
      parseRemoteTargets('[{"name":"a","host":"h","port":1}, "x", null, {"host":"h2"}]'),
    ).toEqual([
      { name: 'a', host: 'h', port: 1 },
      { name: '', host: 'h2', port: 0 },
    ])
    // Wrong-typed fields degrade like missing ones — a string port is not a number.
    expect(parseRemoteTargets('[{"name":1,"host":2,"port":"3"}]')).toEqual([{ name: '', host: '', port: 0 }])
  })
})

describe('createTargetStore — bridge backend', () => {
  const ENTRIES: RemoteTarget[] = [
    { name: '桌面', host: '192.168.1.5', port: 8765 },
    { name: 'nas', host: 'nas.box.local', port: 9000 },
  ]
  const JSON_ENTRIES = JSON.stringify(ENTRIES)

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('selects the bridge backend when GBotNative exists', () => {
    vi.stubGlobal('GBotNative', {})
    expect(createTargetStore().backend).toBe('bridge')
  })

  it('rawList forwards getRemoteTargets; missing method yields []', () => {
    vi.stubGlobal('GBotNative', { getRemoteTargets: () => JSON_ENTRIES })
    expect(createTargetStore().rawList()).toBe(JSON_ENTRIES)
    vi.stubGlobal('GBotNative', {})
    expect(createTargetStore().rawList()).toBe('[]')
  })

  it('save sends the whole list as JSON and maps true/false/undefined', () => {
    const setRemoteTargets = vi.fn(() => true)
    vi.stubGlobal('GBotNative', { setRemoteTargets })
    const store = createTargetStore()
    expect(store.save(ENTRIES)).toBe(true)
    expect(setRemoteTargets).toHaveBeenCalledTimes(1)
    expect(setRemoteTargets).toHaveBeenCalledWith(JSON_ENTRIES)
    setRemoteTargets.mockReturnValue(false)
    expect(store.save(ENTRIES)).toBe(false)
    // Older Kotlin builds lack the method — only an explicit false is a rejection.
    vi.stubGlobal('GBotNative', {})
    expect(createTargetStore().save(ENTRIES)).toBe(true)
  })

  it('a throwing setRemoteTargets makes save throw (the caller toasts)', () => {
    vi.stubGlobal('GBotNative', {
      setRemoteTargets: () => {
        throw new Error('bridge down')
      },
    })
    const store = createTargetStore()
    expect(() => store.save([{ name: 'a', host: 'h', port: 1 }])).toThrow('bridge down')
  })

  it('switchTo forwards the name verbatim', () => {
    const switchTo = vi.fn()
    vi.stubGlobal('GBotNative', { switchTo })
    createTargetStore().switchTo('nas')
    expect(switchTo).toHaveBeenCalledTimes(1)
    expect(switchTo).toHaveBeenCalledWith('nas')
  })

  it('picker before any injection: local active, remotes from the getter, none active', () => {
    vi.stubGlobal('GBotNative', { getRemoteTargets: () => JSON_ENTRIES })
    expect(createTargetStore().picker()).toEqual({
      local: { active: true },
      remotes: [
        { entry: ENTRIES[0], active: false },
        { entry: ENTRIES[1], active: false },
      ],
    })
  })

  it('picker after a remote injection: local inactive, only the named entry active', () => {
    vi.stubGlobal('GBotNative', { getRemoteTargets: () => JSON_ENTRIES })
    const store = createTargetStore()
    store.applyTarget(JSON.stringify({ target: 'remote', current: 'nas', remotes: ENTRIES }))
    expect(store.picker()).toEqual({
      local: { active: false },
      remotes: [
        { entry: ENTRIES[0], active: false },
        { entry: ENTRIES[1], active: true },
      ],
    })
  })

  it('applyTarget with malformed JSON keeps the previous state', () => {
    vi.stubGlobal('GBotNative', {})
    const store = createTargetStore()
    store.applyTarget(JSON.stringify({ target: 'remote', current: 'nas', remotes: [] }))
    store.applyTarget('not json')
    expect(store.wordmark()).toBe('nas')
  })

  it('wordmark: brand at local, current name at remote, brand for empty current', () => {
    vi.stubGlobal('GBotNative', {})
    const store = createTargetStore()
    expect(store.wordmark()).toBe('GBot')
    store.applyTarget(JSON.stringify({ target: 'remote', current: 'nas', remotes: [] }))
    expect(store.wordmark()).toBe('nas')
    store.applyTarget(JSON.stringify({ target: 'remote', current: '', remotes: [] }))
    expect(store.wordmark()).toBe('GBot')
    store.applyTarget(JSON.stringify({ target: 'local', current: 'nas', remotes: [] }))
    expect(store.wordmark()).toBe('GBot')
  })

  it('a throwing getRemoteTargets degrades the picker to the local row', () => {
    vi.stubGlobal('GBotNative', {
      getRemoteTargets: () => {
        throw new Error('bridge down')
      },
    })
    expect(createTargetStore().picker()).toEqual({ local: { active: true }, remotes: [] })
  })
})

describe('createTargetStore — web backend', () => {
  const stubLocation = (loc: Record<string, unknown>) => {
    const assign = vi.fn()
    vi.stubGlobal('location', { ...loc, assign })
    return assign
  }
  const HOME = { hostname: 'localhost', host: 'localhost:8765', origin: 'http://localhost:8765', hash: '' }
  const REMOTE = (hash: string) => ({
    hostname: '192.168.1.5',
    host: '192.168.1.5:8765',
    origin: 'http://192.168.1.5:8765',
    hash,
  })
  const FROM_HOME = '#from=http%3A%2F%2Flocalhost%3A8765'
  const NAS: RemoteTarget = { name: 'nas', host: 'nas.box.local', port: 9000 }
  const NAS_FROM_HOME = 'http://nas.box.local:9000/#from=http%3A%2F%2Flocalhost%3A8765&name=nas'

  beforeEach(() => {
    localStorage.removeItem('wui_remotes')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('selects the web backend without GBotNative', () => {
    expect((window as unknown as { GBotNative?: unknown }).GBotNative).toBeUndefined()
    expect(createTargetStore().backend).toBe('web')
  })

  it('rawList is [] when nothing is stored, the stored text otherwise', () => {
    const store = createTargetStore()
    expect(store.rawList()).toBe('[]')
    localStorage.setItem('wui_remotes', '[{"name":"nas","host":"nas.box.local","port":9000}]')
    expect(store.rawList()).toBe('[{"name":"nas","host":"nas.box.local","port":9000}]')
  })

  it('save writes the exact JSON array under wui_remotes and returns true', () => {
    expect(createTargetStore().save([NAS, { name: 'desk', host: '192.168.1.5', port: 8765 }])).toBe(true)
    expect(localStorage.getItem('wui_remotes')).toBe(
      '[{"name":"nas","host":"nas.box.local","port":9000},{"name":"desk","host":"192.168.1.5","port":8765}]',
    )
  })

  it('save rethrows a storage failure', () => {
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new DOMException('quota', 'QuotaExceededError')
    })
    expect(() => createTargetStore().save([NAS])).toThrow('quota')
  })

  it("a throwing getItem (storage disabled by policy) reads as [] — rawList '[]', picker keeps only the local row, switchTo(name) is a no-op", () => {
    localStorage.setItem('wui_remotes', JSON.stringify([NAS]))
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new DOMException('denied', 'SecurityError')
    })
    const assign = stubLocation(HOME)
    const store = createTargetStore()
    expect(store.rawList()).toBe('[]')
    expect(store.picker().remotes).toEqual([])
    expect(store.picker().local).not.toBeNull()
    expect(() => store.switchTo('nas')).not.toThrow()
    expect(assign).not.toHaveBeenCalled()
  })

  it("home page: switchTo('local') reloads the home origin; switchTo(name) navigates with #from=home origin", () => {
    localStorage.setItem('wui_remotes', JSON.stringify([NAS]))
    const assign = stubLocation(HOME)
    const store = createTargetStore()
    store.switchTo('local')
    store.switchTo('nas')
    expect(assign.mock.calls).toEqual([['http://localhost:8765/'], [NAS_FROM_HOME]])
  })

  it("remote page with #from: switchTo('local') returns to the from-origin; switching on carries the home origin as from", () => {
    localStorage.setItem('wui_remotes', JSON.stringify([NAS]))
    const assign = stubLocation(REMOTE(FROM_HOME))
    const store = createTargetStore()
    store.switchTo('local')
    store.switchTo('nas')
    expect(assign.mock.calls).toEqual([['http://localhost:8765/'], [NAS_FROM_HOME]])
  })

  it('remote page without #from switching to another endpoint carries the current origin as from', () => {
    localStorage.setItem('wui_remotes', JSON.stringify([NAS]))
    const assign = stubLocation(REMOTE(''))
    createTargetStore().switchTo('nas')
    expect(assign.mock.calls).toEqual([['http://nas.box.local:9000/#from=http%3A%2F%2F192.168.1.5%3A8765&name=nas']])
  })

  it("remote page without #from: switchTo('local') is a no-op", () => {
    const assign = stubLocation(REMOTE(''))
    createTargetStore().switchTo('local')
    expect(assign).not.toHaveBeenCalled()
  })

  it('unknown name is a no-op', () => {
    localStorage.setItem('wui_remotes', JSON.stringify([NAS]))
    const assign = stubLocation(HOME)
    createTargetStore().switchTo('ghost')
    expect(assign).not.toHaveBeenCalled()
  })

  it('home picker: an active local row; entries from storage inactive', () => {
    localStorage.setItem('wui_remotes', JSON.stringify([NAS]))
    stubLocation(HOME)
    expect(createTargetStore().picker()).toEqual({
      local: { active: true },
      remotes: [{ entry: NAS, active: false }],
    })
  })

  it('remote picker with #from: an inactive local row (plain 本地 label, like Android)', () => {
    stubLocation(REMOTE(FROM_HOME))
    expect(createTargetStore().picker()).toEqual({
      local: { active: false },
      remotes: [],
    })
  })

  it('remote picker without #from: no local row', () => {
    stubLocation(REMOTE(''))
    expect(createTargetStore().picker().local).toBeNull()
  })

  it('wordmark: brand at home, host:port elsewhere', () => {
    stubLocation(HOME)
    expect(createTargetStore().wordmark()).toBe('GBot')
    stubLocation(REMOTE(FROM_HOME))
    expect(createTargetStore().wordmark()).toBe('192.168.1.5:8765')
  })

  it('wordmark: a name carried in the hash wins over host:port', () => {
    stubLocation(REMOTE('#from=http%3A%2F%2Flocalhost%3A8765&name=e5'))
    expect(createTargetStore().wordmark()).toBe('e5')
  })
})
