import { createNode } from './dom'

// The pane headers' shared 4px status dot — the plugin bar's span
// (plugin_host.ts) mirrored byte for byte so the four surfaces cannot drift
// apart. The gray is the bg-t3 class; a stateful surface paints over it with
// an inline background (the terminal module's precedent:
// var(--color-green)/var(--color-red) + a title). The state itself is the
// caller's: this factory only owns the markup.
export function createStatusDot(anchor: string): HTMLElement {
  return createNode('span', {
    className: 'h-[4px] w-[4px] shrink-0 rounded-full bg-t3',
    attrs: { [anchor]: '' },
  })
}
