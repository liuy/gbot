import { describe, it, expect, vi, beforeEach } from 'vitest'

// Boot wiring is the system under test; the modules it wires are seams. The
// mocks must exist before './main' is imported — its top-level code runs the
// real boot once, on import.
const mountWindowControls = vi.fn()
vi.mock('./win_controls', () => ({ mountWindowControls }))
vi.mock('./chat', () => ({ createChat: vi.fn(() => ({ root: document.createElement('div') })) }))
vi.mock('./ws', () => ({ getConnection: () => ({ connected: Promise.resolve(true) }) }))

describe('main boot', () => {
  beforeEach(() => {
    document.body.innerHTML = '<div id="root"></div>'
    mountWindowControls.mockClear()
  })

  it('mounts the chat root into #root and the window controls after it', async () => {
    await import('./main')
    expect(document.getElementById('root')!.children).toHaveLength(1)
    // The frameless trio rides the boot: forgotten here, the Windows shell
    // ships without min/max/close and no test below catches it.
    expect(mountWindowControls).toHaveBeenCalledTimes(1)
  })

  it('a missing #root throws instead of mounting into nothing', async () => {
    document.body.innerHTML = ''
    vi.resetModules()
    await expect(import('./main?missing-root')).rejects.toThrow('#root element not found')
    expect(mountWindowControls).not.toHaveBeenCalled()
  })
})
