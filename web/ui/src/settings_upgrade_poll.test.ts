import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'

const { failUpgrade, markUpgrading, notifyCapsule } = vi.hoisted(() => ({
  failUpgrade: vi.fn(),
  markUpgrading: vi.fn(),
  notifyCapsule: vi.fn(),
}))
vi.mock('./ws', () => ({ failUpgrade, markUpgrading }))
vi.mock('./capsule', () => ({ notifyCapsule }))

import { pollUpgradeOutcome } from './settings'

// The daemon's own record decides a FAILED handover: the old process keeps
// serving on the same socket, so no 1012 close ever reaches the page.
describe('pollUpgradeOutcome', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    failUpgrade.mockReset()
    notifyCapsule.mockReset()
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.useRealTimers()
  })

  it('leaves upgrade mode and shows the daemon error once the record says failed', async () => {
    let phase = 'upgrading'
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({ ok: true, json: async () => ({ phase, lastError: 'new child pid=780099 timed out' }) })),
    )
    const done = pollUpgradeOutcome()
    await vi.advanceTimersByTimeAsync(1000)
    expect(failUpgrade).not.toHaveBeenCalled()
    phase = 'failed'
    await vi.advanceTimersByTimeAsync(1000)
    await done
    expect(failUpgrade).toHaveBeenCalledTimes(1)
    expect(notifyCapsule).toHaveBeenCalledWith(
      expect.stringContaining('new child pid=780099 timed out'),
      { durationMs: 8000 },
    )
  })

  it('stops silently once the replacement answers with a fresh record', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({ ok: true, json: async () => ({ phase: '' }) })),
    )
    const done = pollUpgradeOutcome()
    await vi.advanceTimersByTimeAsync(1000)
    await done
    expect(failUpgrade).not.toHaveBeenCalled()
    expect(notifyCapsule).not.toHaveBeenCalled()
  })

  it('keeps polling through fetch errors instead of misreporting an outcome', async () => {
    let calls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        calls++
        if (calls === 1) throw new Error('socket gone during handover')
        return { ok: true, json: async () => ({ phase: 'failed', lastError: 'boom' }) }
      }),
    )
    const done = pollUpgradeOutcome()
    await vi.advanceTimersByTimeAsync(2000)
    await done
    expect(calls).toBe(2)
    expect(failUpgrade).toHaveBeenCalledTimes(1)
  })

  it('runs one poller per attempt: a joined second 202 does not double-report', async () => {
    let phase = 'upgrading'
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({ ok: true, json: async () => ({ phase, lastError: 'boom' }) })),
    )
    const first = pollUpgradeOutcome()
    const joined = pollUpgradeOutcome()
    await vi.advanceTimersByTimeAsync(1000)
    phase = 'failed'
    await vi.advanceTimersByTimeAsync(1000)
    await Promise.all([first, joined])
    expect(notifyCapsule).toHaveBeenCalledTimes(1)
    expect(failUpgrade).toHaveBeenCalledTimes(1)
  })

  it('hands control back to the caller after a failure (restart controls refresh)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({ ok: true, json: async () => ({ phase: 'failed', lastError: 'boom' }) })),
    )
    const onFailed = vi.fn()
    const done = pollUpgradeOutcome(onFailed)
    await vi.advanceTimersByTimeAsync(1000)
    await done
    expect(onFailed).toHaveBeenCalledTimes(1)
    expect(failUpgrade.mock.invocationCallOrder[0]).toBeLessThan(onFailed.mock.invocationCallOrder[0])
  })
})
