// protocol.js unit tests: the terminal plugin's bridge routes JSON frames
// between the card and the bash session it spawns through host.spawn. The
// module top-level runs host.channel('terminal') on import, so every test
// installs a fresh globalThis.host and re-imports the module (vi.resetModules).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

type MockTool = ReturnType<typeof vi.fn>
interface HandleStub {
  pid: number
  pty: boolean
  write: MockTool
  resize: MockTool
  kill: MockTool
  onData: MockTool
  onExit: MockTool
}
interface HostStub {
  chLog: string[]
  channelNames: string[]
  onMessage: ((m: string) => void) | null
  onClose: (() => void) | null
  onCloseCalls: number
  spawn: MockTool
  log: MockTool
  channel: (name: string) => {
    send(s: string): void
    onMessage(cb: (m: string) => void): void
    onClose(cb: () => void): void
  }
}

function makeHandle(pty = true): HandleStub {
  return { pid: 4242, pty, write: vi.fn(), resize: vi.fn(), kill: vi.fn(), onData: vi.fn(), onExit: vi.fn() }
}

function makeHost(): HostStub {
  const host = {
    chLog: [] as string[],
    channelNames: [] as string[],
    onMessage: null as ((m: string) => void) | null,
    onClose: null as (() => void) | null,
    onCloseCalls: 0,
    spawn: vi.fn(),
    log: vi.fn(),
  }
  host.channel = (name: string) => {
    host.channelNames.push(name)
    return {
      send: (s: string) => host.chLog.push(s),
      onMessage: (cb: (m: string) => void) => {
        host.onMessage = cb
      },
      onClose: (cb: () => void) => {
        host.onCloseCalls++
        host.onClose = cb
      },
    }
  }
  return host
}

async function loadProtocol(host: HostStub): Promise<void> {
  vi.resetModules()
  ;(globalThis as Record<string, unknown>).host = host
  await import('../../plugins-terminal/protocol.js')
}

// setImmediate hop flushes the spawn promise's then/catch chain.
const tick = (): Promise<void> => new Promise<void>((resolve) => setImmediate(resolve))

function send(host: HostStub, frame: unknown): void {
  if (!host.onMessage) throw new Error('protocol.js never registered ch.onMessage')
  host.onMessage(typeof frame === 'string' ? frame : JSON.stringify(frame))
}

function sent(host: HostStub): Array<Record<string, unknown>> {
  return host.chLog.map((s) => JSON.parse(s) as Record<string, unknown>)
}

const OPEN = { type: 'open', cols: 80, rows: 24 }
const READY = { type: 'ready', pty: true }

// Opens the session and lets the spawn resolve to handle.
async function openResolved(host: HostStub, handle: HandleStub): Promise<void> {
  host.spawn.mockResolvedValue(handle)
  await loadProtocol(host)
  send(host, OPEN)
  await tick()
}

function exitCb(handle: HandleStub): (code: number) => void {
  return handle.onExit.mock.calls[0][0] as (code: number) => void
}

describe('terminal protocol.js bridge', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })
  afterEach(() => {
    delete (globalThis as Record<string, unknown>).host
  })

  it('opens exactly one channel named terminal on import and registers onClose', async () => {
    const host = makeHost()
    await loadProtocol(host)
    expect(host.channelNames).toEqual(['terminal'])
    expect(host.onMessage).toBeTypeOf('function')
    expect(host.onCloseCalls).toBe(1)
  })

  it('open spawns one bash on a pty sized by the card and announces ready once resolved', async () => {
    const host = makeHost()
    host.spawn.mockResolvedValue(makeHandle())
    await loadProtocol(host)
    send(host, OPEN)
    expect(host.spawn).toHaveBeenCalledTimes(1)
    expect(host.spawn).toHaveBeenCalledWith({ cmd: 'bash', pty: true, cols: 80, rows: 24 })
    // Before resolution nothing is announced: the card learns the session
    // from the ready frame, not from the open echo.
    expect(sent(host)).toEqual([])
    await tick()
    expect(sent(host)).toEqual([READY])
  })

  it('a degraded (pipe) handle is announced with pty:false', async () => {
    const host = makeHost()
    await openResolved(host, makeHandle(false))
    expect(sent(host)).toEqual([{ type: 'ready', pty: false }])
  })

  it('pty output travels base64 in out frames', async () => {
    const host = makeHost()
    const handle = makeHandle()
    await openResolved(host, handle)
    expect(handle.onData).toHaveBeenCalledTimes(1)
    const onData = handle.onData.mock.calls[0][0] as (b: { toString(enc: string): string }) => void
    onData({ toString: (enc: string) => (enc === 'base64' ? 'aGVsbG8=' : '') })
    expect(sent(host)).toEqual([READY, { type: 'out', data: 'aGVsbG8=' }])
  })

  it('in and resize frames pass through to the handle', async () => {
    const host = makeHost()
    const handle = makeHandle()
    await openResolved(host, handle)
    send(host, { type: 'in', data: 'ls\r' })
    send(host, { type: 'resize', cols: 120, rows: 40 })
    expect(handle.write).toHaveBeenCalledTimes(1)
    expect(handle.write).toHaveBeenCalledWith('ls\r')
    expect(handle.resize).toHaveBeenCalledTimes(1)
    expect(handle.resize).toHaveBeenCalledWith(120, 40)
    // No reply frames for these.
    expect(sent(host)).toEqual([READY])
  })

  it('a resize with a non-positive dimension is dropped', async () => {
    const host = makeHost()
    const handle = makeHandle()
    await openResolved(host, handle)
    send(host, { type: 'resize', cols: 0, rows: 40 })
    send(host, { type: 'resize', cols: 120, rows: -1 })
    expect(handle.resize).not.toHaveBeenCalled()
  })

  it('exit reports the code and retires the session: later frames for it do nothing, a new open spawns afresh', async () => {
    const host = makeHost()
    const first = makeHandle()
    host.spawn.mockResolvedValueOnce(first).mockResolvedValueOnce(makeHandle())
    await loadProtocol(host)
    send(host, OPEN)
    await tick()
    exitCb(first)(0)
    expect(sent(host)).toEqual([READY, { type: 'exit', code: 0 }])
    send(host, { type: 'in', data: 'x' })
    send(host, { type: 'kill' })
    expect(first.write).not.toHaveBeenCalled()
    expect(first.kill).not.toHaveBeenCalled()
    send(host, OPEN)
    await tick()
    expect(host.spawn).toHaveBeenCalledTimes(2)
    expect(sent(host)).toEqual([READY, { type: 'exit', code: 0 }, READY])
  })

  it('a spawn rejection becomes an error frame carrying the message, and retires the session', async () => {
    const host = makeHost()
    host.spawn.mockRejectedValueOnce(new Error('boom')).mockResolvedValueOnce(makeHandle())
    await loadProtocol(host)
    send(host, OPEN)
    await tick()
    expect(sent(host)).toEqual([{ type: 'error', error: 'boom' }])
    send(host, { type: 'kill' })
    send(host, OPEN)
    await tick()
    expect(host.spawn).toHaveBeenCalledTimes(2)
    expect(sent(host)).toEqual([{ type: 'error', error: 'boom' }, READY])
  })

  it('a duplicate open for a live session is ignored', async () => {
    const host = makeHost()
    await openResolved(host, makeHandle())
    send(host, OPEN)
    send(host, OPEN)
    await tick()
    expect(host.spawn).toHaveBeenCalledTimes(1)
    expect(sent(host)).toEqual([READY])
  })

  it('a duplicate open while the first spawn is still pending spawns nothing new', async () => {
    const host = makeHost()
    host.spawn.mockResolvedValue(makeHandle())
    await loadProtocol(host)
    send(host, OPEN)
    send(host, OPEN)
    await tick()
    expect(host.spawn).toHaveBeenCalledTimes(1)
  })

  it('junk frames have no side effects, and neither do in or kill before any open', async () => {
    const host = makeHost()
    const handle = makeHandle()
    await openResolved(host, handle)
    for (const frame of [
      'not json at all',
      'null',
      '42',
      JSON.stringify({ type: 'zzz' }),
      JSON.stringify({ type: 'in', data: 5 }),
      JSON.stringify({ type: 'resize', cols: 'a', rows: 40 }),
    ]) {
      send(host, frame)
    }
    expect(handle.write).not.toHaveBeenCalled()
    expect(handle.resize).not.toHaveBeenCalled()
    expect(handle.kill).not.toHaveBeenCalled()
    expect(sent(host)).toEqual([READY])
    const fresh = makeHost()
    await loadProtocol(fresh)
    send(fresh, { type: 'in', data: 'x' })
    send(fresh, { type: 'resize', cols: 120, rows: 40 })
    send(fresh, { type: 'kill' })
    expect(fresh.spawn).not.toHaveBeenCalled()
    expect(sent(fresh)).toEqual([])
  })

  it('a kill of a live session kills the handle and reports no exit; the next open spawns afresh', async () => {
    const host = makeHost()
    const first = makeHandle()
    const second = makeHandle()
    host.spawn.mockResolvedValueOnce(first).mockResolvedValueOnce(second)
    await loadProtocol(host)
    send(host, OPEN)
    await tick()
    send(host, { type: 'kill' })
    expect(first.kill).toHaveBeenCalledTimes(1)
    send(host, OPEN)
    await tick()
    expect(host.spawn).toHaveBeenCalledTimes(2)
    expect(sent(host)).toEqual([READY, READY])
    // The killed handle's late bytes and exit land behind its successor, so
    // s is live: only session identity drops them — a null check would
    // forward the bytes, report the exit and retire the successor.
    const onData = first.onData.mock.calls[0][0] as (b: { toString(enc: string): string }) => void
    onData({ toString: (enc: string) => (enc === 'base64' ? 'aGVsbG8=' : '') })
    expect(sent(host)).toEqual([READY, READY])
    exitCb(first)(137)
    expect(sent(host)).toEqual([READY, READY])
    send(host, { type: 'in', data: 'x' })
    expect(second.write).toHaveBeenCalledWith('x')
  })

  it('onClose kills the live handle and forgets the session', async () => {
    const host = makeHost()
    const handle = makeHandle()
    await openResolved(host, handle)
    host.onClose!()
    expect(handle.kill).toHaveBeenCalledTimes(1)
    send(host, { type: 'in', data: 'x' })
    send(host, { type: 'kill' })
    expect(handle.write).not.toHaveBeenCalled()
    expect(handle.kill).toHaveBeenCalledTimes(1)
  })

  it('bytes and an exit that arrive after onClose reach nobody', async () => {
    const host = makeHost()
    const handle = makeHandle()
    await openResolved(host, handle)
    const onData = handle.onData.mock.calls[0][0] as (b: { toString(enc: string): string }) => void
    host.onClose!()
    onData({ toString: (enc: string) => (enc === 'base64' ? 'aGVsbG8=' : '') })
    exitCb(handle)(137)
    expect(sent(host)).toEqual([READY])
  })

  it('a spawn that resolves after onClose is killed at once and never announced', async () => {
    const host = makeHost()
    const handle = makeHandle()
    host.spawn.mockResolvedValue(handle)
    await loadProtocol(host)
    send(host, OPEN)
    host.onClose!()
    await tick()
    expect(handle.kill).toHaveBeenCalledTimes(1)
    expect(handle.onData).not.toHaveBeenCalled()
    expect(handle.onExit).not.toHaveBeenCalled()
    expect(sent(host)).toEqual([])
  })

  it('a kill while the spawn is still pending kills the handle at resolution and announces nothing', async () => {
    const host = makeHost()
    const handle = makeHandle()
    host.spawn.mockResolvedValue(handle)
    await loadProtocol(host)
    send(host, OPEN)
    send(host, { type: 'kill' })
    expect(handle.kill).not.toHaveBeenCalled()
    await tick()
    expect(handle.kill).toHaveBeenCalledTimes(1)
    expect(handle.onData).not.toHaveBeenCalled()
    expect(handle.onExit).not.toHaveBeenCalled()
    expect(sent(host)).toEqual([])
    send(host, { type: 'in', data: 'x' })
    expect(handle.write).not.toHaveBeenCalled()
  })

  it('a kill inside the spawn window retires the session: the next open spawns afresh', async () => {
    const host = makeHost()
    const first = makeHandle()
    const second = makeHandle()
    host.spawn.mockResolvedValueOnce(first).mockResolvedValueOnce(second)
    await loadProtocol(host)
    send(host, OPEN)
    send(host, { type: 'kill' })
    // The next open lands before either spawn resolves, so the stale one
    // resolves into a live successor: only its session identity tells it
    // apart (s is set — a null check would let it announce a second ready
    // and leave its handle alive).
    send(host, OPEN)
    await tick()
    expect(host.spawn).toHaveBeenCalledTimes(2)
    expect(first.kill).toHaveBeenCalledTimes(1)
    expect(sent(host)).toEqual([READY])
  })
})
