import { defineConfig } from 'vitest/config'

export default defineConfig({
  test: {
    environment: 'jsdom',
    globals: true,
    setupFiles: ['./src/vitest-setup.ts'],
    // Stryker's sandbox holds instrumented copies of these very tests; a
    // leftover sandbox after an interrupted run would double-collect them.
    exclude: ['**/node_modules/**', '**/dist/**', '**/.stryker-tmp/**'],
    // The default (one fork per core, 72 here) is a cold-start storm: every
    // fork's first import is an RPC to the single-threaded vite server, and
    // queued behind 72 of those a cold import sat for 2-6s — billed to the
    // first test's 5s budget, so random files timed out at random (the
    // per-file jsdom setup also ran 4x slower under the storm). 8 forks
    // finish the whole suite faster (38s vs 44-57s) with no stall tail.
    maxWorkers: 8,
  },
  // Stryker sandboxes symlink node_modules back to the real checkout; the
  // realpath falls outside the sandbox root and vite's fs guard rejects
  // `?raw` imports from it. Test runs have no HTTP attack surface.
  server: { fs: { strict: false } },
})
