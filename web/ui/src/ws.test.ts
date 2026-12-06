import { describe, it, expect, beforeEach, vi, afterEach } from 'vitest'

class MockWebSocket {
  static instances: MockWebSocket[] = []
  static OPEN = 1
  static CLOSED = 3
  readyState = MockWebSocket.OPEN
  binaryType: string = 'blob'
  onopen: (() => void) | null = null
  onclose: ((ev: CloseEvent) => void) | null = null
  onerror: (() => void) | null = null
  onmessage: ((ev: { data: string | ArrayBuffer }) => void) | null = null
  sentMessages: string[] = []
  urls: string[] = []

  constructor(...args: ConstructorParameters<typeof WebSocket>) {
    this.urls.push(String(args[0]))
    MockWebSocket.instances.push(this)
  }
  close() {
    this.readyState = MockWebSocket.CLOSED
  }
  send(data: string) {
    this.sentMessages.push(data)
  }
  // Dispatch a text or binary frame to the stored onmessage handler.
  dispatchMessage(data: string | ArrayBuffer) {
    this.onmessage!({ data })
  }
}

// Dynamic re-imports of the module graph dominate these tests' wall time;
// under a loaded CI box (concurrent vitest workers) the 5s default ran out
// before the imports finished, not before any assertion did.
describe('ws reconnect backoff', { timeout: 15000 }, () => {
  beforeEach(() => {
    MockWebSocket.instances = []
    vi.stubGlobal('WebSocket', MockWebSocket)
    vi.stubGlobal('location', { host: 'localhost' })
    vi.useFakeTimers()
    vi.resetModules()
  })
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('dials wss on an https page and ws otherwise (tailscale-serve entrance)', async () => {
    // The stub must actually shape the module's URL choice — a silently
    // no-op stub would render both assertions below meaningless.
    vi.stubGlobal('location', { protocol: 'https:', host: 'servere5.ts.net' })
    expect(location.protocol).toBe('https:')
    const { getConnection } = await import('./ws')
    getConnection()
    expect(MockWebSocket.instances[0].urls[0]).toBe('wss://servere5.ts.net/ws/chat')

    vi.resetModules()
    MockWebSocket.instances = []
    vi.stubGlobal('location', { protocol: 'http:', host: '192.168.3.207' })
    expect(location.protocol).toBe('http:')
    const mod2 = await import('./ws')
    mod2.getConnection()
    expect(MockWebSocket.instances[0].urls[0]).toBe('ws://192.168.3.207/ws/chat')
  })

  it('reconnect delay stays 1s when onclose fires before onopen (rapid disconnect)', async () => {
    const { getConnection } = await import('./ws')
    getConnection()

    MockWebSocket.instances[0].onopen!()

    MockWebSocket.instances[0].onclose!({ code: 1006 } as CloseEvent)
    vi.advanceTimersByTime(999)
    expect(MockWebSocket.instances.length).toBe(1)
    vi.advanceTimersByTime(1)
    expect(MockWebSocket.instances.length).toBe(2)

    MockWebSocket.instances[1].onclose!({ code: 1006 } as CloseEvent)
    vi.advanceTimersByTime(999)
    expect(MockWebSocket.instances.length).toBe(2)
    vi.advanceTimersByTime(1)
    expect(MockWebSocket.instances.length).toBe(3)
  })

  it('forwards messages to listeners', async () => {
    const { getConnection } = await import('./ws')
    const conn = getConnection()
    const listener = vi.fn()
    conn.subscribe(listener)

    const ws = MockWebSocket.instances[0]
    ws.onopen!()

    ws.onmessage!({ data: JSON.stringify({ type: 'error', message: 'test' }) })
    expect(listener).toHaveBeenCalledTimes(1)
    expect(listener).toHaveBeenCalledWith({ type: 'error', message: 'test' })
  })

  it('onStateChange fires connected on onopen', async () => {
    const { getConnection } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    MockWebSocket.instances[0].onopen!()
    expect(states).toEqual(['connected'])
  })

  it('onStateChange fires reconnecting on onclose then connected on retry', async () => {
    const { getConnection } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    MockWebSocket.instances[0].onopen!()
    MockWebSocket.instances[0].onclose!({ code: 1006 } as CloseEvent)
    expect(states).toEqual(['connected', 'reconnecting'])

    vi.advanceTimersByTime(1000)
    MockWebSocket.instances[1].onopen!()
    expect(states).toEqual(['connected', 'reconnecting', 'connected'])
  })

  it('onStateChange fires disconnected after 5 failed reconnects', async () => {
    const { getConnection } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    MockWebSocket.instances[0].onopen!()
    // 5 failed reconnect attempts
    for (let i = 0; i < 5; i++) {
      MockWebSocket.instances[MockWebSocket.instances.length - 1].onclose!({ code: 1006 } as CloseEvent)
      vi.advanceTimersByTime(1000)
    }
    // After 5th failure, reconnectCount=6 > 5 → disconnected
    MockWebSocket.instances[MockWebSocket.instances.length - 1].onclose!({ code: 1006 } as CloseEvent)

    const reconnectingCount = states.filter(s => s === 'reconnecting').length
    expect(reconnectingCount).toBe(5)
    expect(states[states.length - 1]).toBe('disconnected')
  })

  it('disconnected is not fired again after cap (stale onclose guard)', async () => {
    const { getConnection } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    MockWebSocket.instances[0].onopen!()
    for (let i = 0; i < 5; i++) {
      MockWebSocket.instances[MockWebSocket.instances.length - 1].onclose!({ code: 1006 } as CloseEvent)
      vi.advanceTimersByTime(1000)
    }
    MockWebSocket.instances[MockWebSocket.instances.length - 1].onclose!({ code: 1006 } as CloseEvent)

    const beforeLen = states.length
    // Try triggering another onclose on the same socket
    MockWebSocket.instances[MockWebSocket.instances.length - 1].onclose?.()
    expect(states.length).toBe(beforeLen)
  })
})

describe('ws upgrading mode', () => {
  beforeEach(() => {
    MockWebSocket.instances = []
    vi.stubGlobal('WebSocket', MockWebSocket)
    vi.stubGlobal('location', { host: 'localhost' })
    vi.useFakeTimers()
    vi.resetModules()
  })
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('close 1012 enters upgrading and reconnects on the 250ms fast cadence', async () => {
    const { getConnection } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    MockWebSocket.instances[0].onopen!()
    MockWebSocket.instances[0].onclose!({ code: 1012 } as CloseEvent)
    expect(states).toEqual(['connected', 'upgrading'])
    expect(MockWebSocket.instances.length).toBe(1)
    vi.advanceTimersByTime(249)
    expect(MockWebSocket.instances.length).toBe(1)
    vi.advanceTimersByTime(1)
    expect(MockWebSocket.instances.length).toBe(2)
  })

  it('upgrading reconnects keep going past 5 failures without disconnecting', async () => {
    const { getConnection } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    MockWebSocket.instances[0].onopen!()
    MockWebSocket.instances[0].onclose!({ code: 1012 } as CloseEvent)
    for (let i = 0; i < 6; i++) {
      MockWebSocket.instances[MockWebSocket.instances.length - 1].onclose!({ code: 1006 } as CloseEvent)
      vi.advanceTimersByTime(250)
    }
    expect(states).not.toContain('disconnected')
    expect(states.filter(s => s === 'reconnecting').length).toBe(0)
    expect(states[states.length - 1]).toBe('upgrading')
    // 1 initial socket + 6 reconnect sockets (one per 250 ms cycle).
    expect(MockWebSocket.instances.length).toBe(7)
  })

  it('markUpgrading then close 1006 stays in upgrading, onopen recovers to connected', async () => {
    const { getConnection, markUpgrading } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    MockWebSocket.instances[0].onopen!()
    markUpgrading()
    expect(states).toEqual(['connected', 'upgrading'])
    MockWebSocket.instances[0].onclose!({ code: 1006 } as CloseEvent)
    expect(states[states.length - 1]).toBe('upgrading')

    vi.advanceTimersByTime(250)
    MockWebSocket.instances[1].onopen!()
    expect(states[states.length - 1]).toBe('connected')
  })

  it('failUpgrade returns to the prior connection state (connected, or reconnecting while a timer is pending) and is a no-op when idle', async () => {
    const { getConnection, markUpgrading, failUpgrade } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    // Not upgrading: nothing to report.
    failUpgrade()
    expect(states).toEqual([])

    // Connected socket (the failed handover left it open): back to connected.
    MockWebSocket.instances[0].onopen!()
    markUpgrading()
    failUpgrade()
    expect(states[states.length - 1]).toBe('connected')

    // Socket dropped mid-attempt, reconnect timer pending: still a reconnect.
    markUpgrading()
    MockWebSocket.instances[0].onclose!({ code: 1006 } as CloseEvent)
    failUpgrade()
    expect(states[states.length - 1]).toBe('reconnecting')
  })
  it('taken_over during upgrading still reconnects (not disconnected)', async () => {
    const { getConnection, markUpgrading } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    MockWebSocket.instances[0].onopen!()
    markUpgrading()
    MockWebSocket.instances[0].onclose!({ code: 1000, reason: 'taken_over' } as CloseEvent)
    expect(states).not.toContain('disconnected')
    expect(states[states.length - 1]).toBe('upgrading')
    vi.advanceTimersByTime(250)
    expect(MockWebSocket.instances.length).toBe(2)
  })

  it('90s cap gives up and reports disconnected', async () => {
    const { getConnection, markUpgrading } = await import('./ws')
    const conn = getConnection()
    const states: string[] = []
    conn.onStateChange((s) => states.push(s))

    MockWebSocket.instances[0].onopen!()
    markUpgrading()
    MockWebSocket.instances[0].onclose!({ code: 1006 } as CloseEvent)
    vi.setSystemTime(Date.now() + 91_000)
    MockWebSocket.instances[MockWebSocket.instances.length - 1].onclose!({ code: 1006 } as CloseEvent)
    expect(states[states.length - 1]).toBe('disconnected')
    const lenAfterCap = MockWebSocket.instances.length
    vi.advanceTimersByTime(1000)
    expect(MockWebSocket.instances.length).toBe(lenAfterCap)
  })
})

describe('ws binary frame routing', () => {
  beforeEach(() => {
    MockWebSocket.instances = []
    vi.stubGlobal('WebSocket', MockWebSocket)
    vi.stubGlobal('location', { host: 'localhost' })
    vi.resetModules()
  })
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('sets binaryType to arraybuffer on connect', async () => {
    const { getConnection } = await import('./ws')
    getConnection()
    expect(MockWebSocket.instances[0].binaryType).toBe('arraybuffer')
  })

  it('routes text frames to text listeners and ignores binary frames', async () => {
    const { getConnection } = await import('./ws')
    const conn = getConnection()
    const textListener = vi.fn()
    conn.subscribe(textListener)

    // Inbound binary frames have no consumers since the Send tool left wui;
    // they must not reach text listeners as garbage.
    MockWebSocket.instances[0].dispatchMessage(new Uint8Array([1, 2, 3]).buffer)
    expect(textListener).not.toHaveBeenCalled()

    MockWebSocket.instances[0].dispatchMessage(JSON.stringify({ type: 'error', message: 'hi' }))
    expect(textListener).toHaveBeenCalledTimes(1)
    expect(textListener).toHaveBeenCalledWith({ type: 'error', message: 'hi' })
  })
})
