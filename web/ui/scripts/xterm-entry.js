// esbuild entry for the terminal plugin's vendored xterm.js: one ES module
// carrying the terminal, the fit addon and the stylesheet as text, so the
// plugin ships a single same-origin file (no CDN, no separate <link>).
import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import css from '@xterm/xterm/css/xterm.css'

export { Terminal, FitAddon, css }
