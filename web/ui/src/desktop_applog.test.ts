import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { desktopAppLogs } from './desktop_applog'
import type { DesktopAppLogs } from './desktop_applog'

// The WebView2 bridge the probe keys on: postMessage records the control
// strings the adapter posts (the desktop_stt.test.ts pattern).
let posted: string[] = []
const stubDesktop = (): void => {
  vi.stubGlobal('chrome', {
    webview: {
      postMessage: (msg: string) => {
        posted.push(msg)
      },
    },
  })
}
type AppLogsFn = (id: number, text: string) => void
const appLogsFn = (): AppLogsFn | undefined =>
  (window as unknown as { __appLogs?: AppLogsFn }).__appLogs
const logs = (): DesktopAppLogs => {
  const l = desktopAppLogs()
  if (!l) throw new Error('adapter returned nothing on a desktop shell')
  return l
}
// Yield past the resolver's promise callbacks so "still pending" is a
// settled observation, not a scheduling accident.
const flush = async (): Promise<void> => {
  for (let i = 0; i < 5; i++) await Promise.resolve()
}

describe('desktop app-log adapter', () => {
  beforeEach(() => {
    posted = []
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    delete (window as unknown as Record<string, unknown>).__appLogs
  })

  it('no shell → undefined and window.__appLogs stays undefined', () => {
    expect(desktopAppLogs()).toBeUndefined()
    expect(appLogsFn()).toBeUndefined()
    expect(posted).toEqual([])
  })

  it('GBotVoice veto → undefined, nothing installed or posted', () => {
    stubDesktop()
    vi.stubGlobal('GBotVoice', {})
    expect(desktopAppLogs()).toBeUndefined()
    expect(appLogsFn()).toBeUndefined()
    expect(posted).toEqual([])
  })

  it('pull posts app-logs-tail with a fresh id each time; __appLogs resolves only the matching id', async () => {
    stubDesktop()
    const p1 = logs().pull(500)
    const p2 = logs().pull(5)
    expect(posted).toEqual(['{"type":"app-logs-tail","id":1,"n":500}', '{"type":"app-logs-tail","id":2,"n":5}'])
    const fn = appLogsFn()
    if (!fn) throw new Error('__appLogs not installed')
    // Unknown id: ignored, no throw, nothing resolves.
    expect(() => fn(99, 'nobody is waiting')).not.toThrow()
    let p2done = false
    void p2.then(() => {
      p2done = true
    })
    fn(1, 'first')
    await expect(p1).resolves.toBe('first')
    await flush()
    // The first pull's answer resolved the first only.
    expect(p2done).toBe(false)
    // A non-string payload resolves to '' rather than leaking the value.
    fn(2, 42 as unknown as string)
    await expect(p2).resolves.toBe('')
    // A resolver fires once: the id is gone after the first answer.
    expect(() => fn(1, 'late')).not.toThrow()
  })

  it('clear posts app-logs-clear and nothing else', () => {
    stubDesktop()
    logs().clear()
    expect(posted).toEqual(['{"type":"app-logs-clear"}'])
  })

  it('install is idempotent across calls (same function identity)', () => {
    stubDesktop()
    logs()
    const first = appLogsFn()
    if (!first) throw new Error('__appLogs not installed')
    logs()
    logs()
    expect(appLogsFn()).toBe(first)
    expect(posted).toEqual([])
  })

  it('a window that lost its resolver is a new page: ids restart and old waiters are dropped', async () => {
    stubDesktop()
    void logs().pull(500)
    const orphaned = logs().pull(500)
    expect(posted.map((m) => JSON.parse(m).id)).toEqual([1, 2])
    delete (window as unknown as Record<string, unknown>).__appLogs
    const fresh = logs().pull(500)
    expect(posted[2]).toBe('{"type":"app-logs-tail","id":1,"n":500}')
    const fn = appLogsFn()
    if (!fn) throw new Error('__appLogs not installed')
    let orphanedDone = false
    void orphaned.then(() => {
      orphanedDone = true
    })
    // The old page's id 2 is nobody now: nothing resolves, no throw.
    expect(() => fn(2, 'stale')).not.toThrow()
    await flush()
    expect(orphanedDone).toBe(false)
    fn(1, 'fresh')
    await expect(fresh).resolves.toBe('fresh')
    await flush()
    expect(orphanedDone).toBe(false)
  })
})
