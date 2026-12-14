import { readFileSync, readdirSync, statSync } from 'node:fs'
import { resolve, join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, it, expect } from 'vitest'

// Custom-class gate: a class token used in src must have a definition in the
// BUILT stylesheet. This is the eye that was missing when 17 call sites asked
// for `mono` while no CSS defined it (found 2026-12-14) — the class silently
// rendered proportional. Checks the built asset, not src, so the gate fails
// until the definition actually ships to users.
describe('custom class gate', () => {
  const srcDir = resolve(dirname(fileURLToPath(import.meta.url)), '..') // web/ui/src
  const built = resolve(srcDir, '../../../pkg/wui/assets/index.html') // repo-root/pkg/…
  // The apps plugin's live source sits outside src but ships the same design
  // system — fold it into every scan so it can't drift off the ladder.
  const scanned = [
    ...readdir(srcDir).filter((f) => f.endsWith('.ts') && !f.endsWith('.test.ts')),
    resolve(srcDir, '../../../plugins/apps/ui.js'),
  ]

  it('every `mono` class token in src has a compiled definition in the built CSS', () => {
    const builtCss = readFileSync(built, 'utf8')
    // Negative lookarounds exclude font-mono / monospace / -mono- neighbors.
    const token = /(?<![\w-])mono(?![\w-])/
    const uses = scanned.filter((f) => token.test(readFileSync(f, 'utf8')))
    if (uses.length === 0) return // nothing demands the definition
    expect(builtCss).toMatch(/\.mono\s*\{[^}]*font-family/)
  })

  it('no half-pixel or off-ladder text sizes', () => {
    // The type ladder is integers 10/11/12/13/14/15px. Half-pixel sizes
    // (11.5/10.5/12.5/13.5) antialias blurry on Windows; 8/9px are off-ladder.
    const bad = /text-\[(?:8|9|10\.5|11\.5|12\.5|13\.5)px\]/
    const offenders = scanned
      .map((f) => ({ f, src: readFileSync(f, 'utf8') }))
      .filter(({ src }) => bad.test(src))
      .map(({ f }) => f)
    expect(offenders).toEqual([])
  })

  it('no Tailwind default-palette classes — colors ride the theme tokens (audit L1)', () => {
    // Palette classes (text-red-500 …) bypass @theme entirely: they render the
    // same raw hex in both themes, so the light theme gets dark-tuned colors.
    // Every color must be a token (blue/red/amber/danger/…), which never
    // carries a numeric scale suffix.
    const bad = /(?:text|bg|border|from|to|via)-(?:red|green|blue|gray|grey|slate|zinc|neutral|stone|orange|amber|yellow|lime|green|emerald|teal|cyan|sky|indigo|violet|purple|fuchsia|pink|rose)-\d{2,3}\b/
    const offenders = scanned
      .map((f) => ({ f, src: readFileSync(f, 'utf8') }))
      .filter(({ src }) => bad.test(src))
      .map(({ f }) => f)
    expect(offenders).toEqual([])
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
