import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import type { SttNativeCaptureHandle } from './stt'

// Module state (armed/ready/frameSink/perm single-flight) must be fresh per
// test: vi.resetModules + a dynamic import re-executes the module. The
// permission global is registered on the shared jsdom window, so it needs an
// explicit cleanup — resetModules does not touch window.

interface BridgeCalls {
  start: number
  stop: number
  request: number
}

function mockBridge(overrides: Partial<{
  hasMicPermission: () => boolean
  start: () => boolean
}> = {}) {
  const calls: BridgeCalls = { start: 0, stop: 0, request: 0 }
  const bridge = {
    hasMicPermission: vi.fn(() => true),
    requestMicPermission: vi.fn(() => {
      calls.request++
    }),
    start: vi.fn((): boolean => {
      calls.start++
      return true
    }),
    stop: vi.fn(() => {
      calls.stop++
    }),
    ...overrides,
  }
  return { bridge, calls }
}

function mockPort() {
  const posted: (string | ArrayBuffer)[] = []
  const port = {
    posted,
    onmessage: null as ((ev: { data: unknown }) => void) | null,
    postMessage(data: string | ArrayBuffer) {
      posted.push(data)
    },
  }
  return { port, posted }
}

function makeFrame(first: number[], fill = 512): ArrayBuffer {
  const i16 = new Int16Array(fill)
  for (let i = 0; i < first.length && i < fill; i++) i16[i] = first[i]
  return i16.buffer
}

beforeEach(() => {
  vi.resetModules()
  delete (window as unknown as Record<string, unknown>).__gbotVoicePermissionResult
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('nativeSttDeps detection', () => {
  it('cold start: no bridges → undefined, nothing registered on window', async () => {
    const { nativeSttDeps } = await import('./stt_native')
    expect(nativeSttDeps()).toBe(undefined)
    expect('__gbotVoicePermissionResult' in window).toBe(false)
  })

  it('only GBotVoice without the port → undefined, no init, no globals', async () => {
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge } = mockBridge()
    const { port, posted } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    expect(nativeSttDeps()).toBe(undefined)
    expect(posted).toEqual([]) // nothing armed — the port stays untouched
    expect(port.onmessage).toBe(null)
    expect('__gbotVoicePermissionResult' in window).toBe(false)
  })
})

describe('stt_native handshake and frames', () => {
  it('both bridges → deps with openNativeCapture; init sent exactly once across repeat calls', async () => {
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge } = mockBridge()
    const { port, posted } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    vi.stubGlobal('GBotVoicePort', port)
    const deps = nativeSttDeps()
    expect(typeof deps?.openNativeCapture).toBe('function')
    nativeSttDeps() // second consumer (voice page) — arm is once-only
    expect(posted).toEqual(['init'])
  })

  it('ready ack before openNativeCapture: capture opens with no wait, no permission roundtrip', async () => {
    vi.useFakeTimers()
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge, calls } = mockBridge()
    const { port } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    vi.stubGlobal('GBotVoicePort', port)
    const deps = nativeSttDeps()
    port.onmessage!({ data: '{"type":"ready"}' })
    // Fake timers are NOT advanced: only the ready message can unblock this.
    const handle = await deps!.openNativeCapture(() => {})
    expect(calls.start).toBe(1)
    expect(typeof handle.stop).toBe('function')
  })

  it('ack timeout (recovery path): openNativeCapture proceeds after 2s, start refusal rejects', async () => {
    vi.useFakeTimers()
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge } = mockBridge({ start: () => false })
    const { port } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    vi.stubGlobal('GBotVoicePort', port)
    const deps = nativeSttDeps()
    // No ready ack ever arrives.
    const pending = deps!.openNativeCapture(() => {})
    vi.advanceTimersByTime(2000)
    const err = await pending.then(
      () => null,
      (e: unknown) => e,
    )
    expect((err as Error).message).toBe('native capture start refused')
  })

  it('frame conversion: 1024B ArrayBuffer → Float32Array(512) at /32767 scale', async () => {
    vi.useFakeTimers()
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge } = mockBridge()
    const { port } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    vi.stubGlobal('GBotVoicePort', port)
    const deps = nativeSttDeps()
    port.onmessage!({ data: '{"type":"ready"}' })
    const frames: Float32Array[] = []
    await deps!.openNativeCapture((f) => frames.push(f))
    port.onmessage!({ data: makeFrame([0, 32767, -32767]) })
    expect(frames.length).toBe(1)
    expect(frames[0].length).toBe(512)
    expect(frames[0][1]).toBe(1)
    expect(frames[0][2]).toBe(-1)
    expect(frames[0][0]).toBe(0)
  })

  it('level messages feed micLevel; non-JSON strings are ignored without throwing', async () => {
    vi.useFakeTimers()
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge } = mockBridge()
    const { port } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    vi.stubGlobal('GBotVoicePort', port)
    const deps = nativeSttDeps()
    port.onmessage!({ data: '{"type":"ready"}' })
    const handle: SttNativeCaptureHandle = await deps!.openNativeCapture(() => {})
    port.onmessage!({ data: '{"type":"level","v":0.5}' })
    expect(handle.micLevel!()).toBe(0.5) // 0.5 is float-exact
    // A malformed string must not break the channel: no throw, level intact.
    port.onmessage!({ data: 'garbage{' })
    expect(handle.micLevel!()).toBe(0.5)
  })

  it('hot path: frames flow, handle.stop() stops the bridge and drops later frames', async () => {
    vi.useFakeTimers()
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge, calls } = mockBridge()
    const { port } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    vi.stubGlobal('GBotVoicePort', port)
    const deps = nativeSttDeps()
    port.onmessage!({ data: '{"type":"ready"}' })
    const frames: Float32Array[] = []
    const handle = await deps!.openNativeCapture((f) => frames.push(f))
    port.onmessage!({ data: makeFrame([1]) })
    expect(frames.length).toBe(1)
    handle.stop()
    expect(calls.stop).toBe(1)
    port.onmessage!({ data: makeFrame([2]) })
    expect(frames.length).toBe(1) // the sink was cleared — no late frame
  })
})

describe('stt_native permission flow', () => {
  it('grant: request → __gbotVoicePermissionResult(true) → bridge.start exactly once', async () => {
    vi.useFakeTimers()
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge, calls } = mockBridge({ hasMicPermission: () => false })
    const { port } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    vi.stubGlobal('GBotVoicePort', port)
    const deps = nativeSttDeps()
    port.onmessage!({ data: '{"type":"ready"}' })
    const pending = deps!.openNativeCapture(() => {})
    await vi.waitFor(() => expect(calls.request).toBe(1))
    ;(
      window as unknown as { __gbotVoicePermissionResult: (g: boolean) => void }
    ).__gbotVoicePermissionResult(true)
    await pending
    expect(calls.start).toBe(1)
  })

  it('denial: openNativeCapture rejects with NotAllowedError (maps to sttMicDenied)', async () => {
    vi.useFakeTimers()
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge, calls } = mockBridge({ hasMicPermission: () => false })
    const { port } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    vi.stubGlobal('GBotVoicePort', port)
    const deps = nativeSttDeps()
    port.onmessage!({ data: '{"type":"ready"}' })
    const pending = deps!.openNativeCapture(() => {})
    await vi.waitFor(() => expect(calls.request).toBe(1))
    ;(
      window as unknown as { __gbotVoicePermissionResult: (g: boolean) => void }
    ).__gbotVoicePermissionResult(false)
    const err = await pending.then(
      () => null,
      (e: unknown) => e,
    )
    expect((err as DOMException).name).toBe('NotAllowedError')
    expect((err as Error).message).toBe('mic permission denied')
    // No capture was started on a denial.
    expect(calls.start).toBe(0)
  })

  it('single flight: two openers during one pending dialog share one bridge request', async () => {
    vi.useFakeTimers()
    const { nativeSttDeps } = await import('./stt_native')
    const { bridge, calls } = mockBridge({ hasMicPermission: () => false })
    const { port } = mockPort()
    vi.stubGlobal('GBotVoice', bridge)
    vi.stubGlobal('GBotVoicePort', port)
    const deps = nativeSttDeps()
    port.onmessage!({ data: '{"type":"ready"}' })
    const p1 = deps!.openNativeCapture(() => {})
    const p2 = deps!.openNativeCapture(() => {})
    await vi.waitFor(() => expect(calls.request).toBe(1))
    ;(
      window as unknown as { __gbotVoicePermissionResult: (g: boolean) => void }
    ).__gbotVoicePermissionResult(true)
    const [h1, h2] = await Promise.all([p1, p2])
    // One system dialog, two handles — both settle on the same grant.
    expect(calls.request).toBe(1)
    expect(calls.start).toBe(2)
    expect(typeof h1.stop).toBe('function')
    expect(typeof h2.stop).toBe('function')
  })
})
