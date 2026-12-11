import { describe, it, expect } from 'vitest'
import { createStatusDot } from './status_dot'

// The pane headers' shared dot: one factory, so no surface can drift off the
// plugin bar's markup (plugin_host.ts is the shape reference the factory
// mirrors byte for byte).
describe('createStatusDot', () => {
  it('builds the 4px rounded span carrying the caller’s anchor attribute', () => {
    const dot = createStatusDot('data-test-dot')
    expect(dot.tagName).toBe('SPAN')
    expect(dot.className).toBe('h-[4px] w-[4px] shrink-0 rounded-full bg-t3')
    expect(dot.getAttribute('data-test-dot')).toBe('')
    // Neutral by default: the gray is the bg-t3 class, so no state is painted
    // and no tooltip lies before the caller sets one.
    expect(dot.style.background).toBe('')
    expect(dot.title).toBe('')
  })
})
