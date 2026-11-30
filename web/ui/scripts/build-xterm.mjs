// Prebundles @xterm/xterm + @xterm/addon-fit (and the stylesheet as text)
// into one ES module the daemon serves same-origin at
// /plugins/terminal/assets/xterm.js: the terminal plugin's ui.js imports it
// relatively, so the card needs no CDN and the APK stays self-contained.
//
// --line-limit wraps the ~300KB single-line minified output at 1000 chars:
// the Makefile's mutate guard rejects any diff line over 65000 chars, which
// an unwrapped bundle would trip on every regeneration. esbuild's wrapping
// is deterministic, so --check is unaffected.
//
// Usage:
//   node scripts/build-xterm.mjs           regenerate the committed bundle
//   node scripts/build-xterm.mjs --check   verify the committed bundle is
//                                          current (used by `make web-check`)
import { execFileSync } from 'node:child_process'
import { readFileSync, mkdirSync, rmSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { tmpdir } from 'node:os'

const here = dirname(fileURLToPath(import.meta.url))
const ui = join(here, '..')
const esbuild = join(ui, 'node_modules', '.bin', 'esbuild')
const out = join(ui, '..', '..', 'plugins', 'terminal', 'assets', 'xterm.js')
const check = process.argv.includes('--check')

// Deterministic output: same sources → same bytes, which is what --check
// relies on to prove the committed artifact is current.
function bundle(target) {
  mkdirSync(dirname(target), { recursive: true })
  execFileSync(
    esbuild,
    [
      join(here, 'xterm-entry.js'),
      '--bundle',
      '--format=esm',
      '--platform=browser',
      '--minify',
      '--line-limit=1000',
      '--loader:.css=text',
      `--outfile=${target}`,
    ],
    { cwd: ui, stdio: ['ignore', 'ignore', check ? 'ignore' : 'inherit'] },
  )
  return readFileSync(target)
}

if (check) {
  const tmp = join(tmpdir(), `xterm.check.${process.pid}.js`)
  try {
    const fresh = bundle(tmp)
    const committed = readFileSync(out)
    if (!fresh.equals(committed)) {
      console.error(
        'xterm.js is stale — run `npm run build:xterm` in web/ui and commit the result',
      )
      process.exit(1)
    }
    console.log(`xterm.js up to date (${committed.length} bytes)`)
  } finally {
    rmSync(tmp, { force: true })
  }
} else {
  bundle(out)
  console.log('bundled →', out)
}
