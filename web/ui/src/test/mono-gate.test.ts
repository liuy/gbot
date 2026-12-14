import { readFileSync, readdirSync, statSync } from 'node:fs'
import { resolve, join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, it, expect } from 'vitest'

// Custom-class gate: a class token used in src must have a definition in the
// BUILT stylesheet. This is the eye that was missing when 17 call sites asked
// for `mono` while no CSS defined it (H1, found 2026-12-14) — the class
// silently rendered proportional. Checks the built asset, not src, so the
// gate fails until the definition actually ships to users.
describe('custom class gate', () => {
  const srcDir = resolve(dirname(fileURLToPath(import.meta.url)), '..') // web/ui/src
  const built = resolve(srcDir, '../../../pkg/wui/assets/index.html') // repo-root/pkg/…

  it('every `mono` class token in src has a compiled definition in the built CSS', () => {
    const builtCss = readFileSync(built, 'utf8')
    // Negative lookarounds exclude font-mono / monospace / -mono- neighbors.
    const token = /(?<![\w-])mono(?![\w-])/
    const uses = readdir(srcDir)
      .filter((f) => f.endsWith('.ts') && !f.endsWith('.test.ts'))
      .filter((f) => token.test(readFileSync(f, 'utf8')))
    if (uses.length === 0) return // nothing demands the definition
    expect(builtCss).toMatch(/\.mono\s*\{[^}]*font-family/)
  })
})

function readdir(dir: string): string[] {
  const out: string[] = []
  for (const name of readdirSync(dir)) {
    const p = join(dir, name)
    if (statSync(p).isDirectory()) out.push(...readdir(p))
    else out.push(p)
  }
  return out
}
