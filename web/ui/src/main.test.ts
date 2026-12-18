import { describe, it, expect, vi, beforeEach } from 'vitest'

// Boot wiring is the system under test; the modules it wires are seams. The
// mocks must exist before './main' is imported — its top-level code runs the
// real boot once, on import.
vi.mock('./chat', () => ({ createChat: vi.fn(() => ({ root: document.createElement('div') })) }))
vi.mock('./ws', () => ({ getConnection: () => ({ connected: Promise.resolve(true) }) }))
// The desktop probe is a synchronous undefined (jsdom has no WebView2
// bridge): the mount happens synchronously at import, before any assertion.
// (Stubbing WebSocket to reject would NOT work: onerror is a macrotask.)
vi.mock('./desktop_stt', () => ({ probeDesktopBridge: () => undefined }))

describe('main boot', () => {
  beforeEach(() => {
    document.body.innerHTML = '<div id="root"></div>'
  })

  it('mounts the chat root into #root', async () => {
    await import('./main')
    expect(document.getElementById('root')!.children).toHaveLength(1)
  })

  it('a missing #root throws instead of mounting into nothing', async () => {
    document.body.innerHTML = ''
    vi.resetModules()
    await expect(import('./main?missing-root')).rejects.toThrow('#root element not found')
  })
})
