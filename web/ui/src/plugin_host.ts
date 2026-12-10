// Plugin card host: fetches the daemon's plugin list, opens a bottom-sheet
// card and mounts the plugin's UI module (served same-origin at the stable
// /plugins/{name}/ui route, backed by the manifest's declared ui file). The
// module contract:
//
//   export function mount(container: HTMLElement, ctx: {
//     openChannel: (plugin: string) => Channel
//     close: () => void             // closes the sheet
//     headerSlot: () => HTMLElement // header slot the module fills (idempotent)
//     setFullscreen: (on: boolean) => Promise<void> // browser fullscreen on the veil with the keyboard locked, or the CSS maximize where the API is missing
//   }): void | (() => void)         // optional cleanup fn
//
// Trust model: plugin UI modules run with full page access — installing a
// plugin is VSCode-extension-grade trust (v1: first-party plugins only).
import { createElement } from './dom'
import { renderIcon } from './icons'
import { getConnection } from './ws'
import type { Channel } from './transport'

export interface PluginCard {
  name: string
  ui: string
  // The daemon's current ui.js content hash: the ?v= value this card's module
  // import uses and the recorded-at-mount baseline the settings page's lazy
  // update check diffs against. Undefined on payloads from older daemons.
  uiHash?: string
  running: boolean
}

export async function fetchPluginList(): Promise<PluginCard[]> {
  const res = await fetch('/api/plugins')
  if (!res.ok) throw new Error(`plugin list ${res.status}`)
  return (await res.json()) as PluginCard[]
}

type MountFn = (
  container: HTMLElement,
  ctx: {
    openChannel: (name: string) => Channel
    close: () => void
    headerSlot: () => HTMLElement
    setFullscreen: (on: boolean) => Promise<void>
  },
) => void | (() => void)

export type RendererLoader = (url: string) => Promise<{ mount: MountFn }>

const defaultLoader: RendererLoader = (url) => import(/* @vite-ignore */ url)

// The uiHash each plugin's live module was last imported with — the lazy
// update check's mount-time baseline. Entries survive a close on purpose:
// the browser's module registry keeps serving the old URL's module after the
// sheet is gone, so a closed card is exactly as stale as its record says.
const mountedUiHash = new Map<string, string>()

// The last open's args, so a refresh can remount into the same host with the
// same onClosed wiring. Cleared with the card: a refresh must not resurrect
// a card the user closed.
let lastOpen: { card: PluginCard; opts: Parameters<typeof openPluginCard>[1] } | null = null

export function recordedUiHash(name: string): string | undefined {
  return mountedUiHash.get(name)
}

// pluginUiUpdates diffs a plugin payload (the settings status and the card
// list both carry name+uiHash) against the recorded mount-time hashes and
// returns name → current hash for the stale ones. A plugin never mounted
// this session has no baseline and never counts as stale: nothing was
// hosted, so the disk copy is what a mount would load anyway.
export function pluginUiUpdates(items: Array<{ name: string; uiHash?: string }>): Map<string, string> {
  const out = new Map<string, string>()
  for (const it of items) {
    if (!it.uiHash) continue
    const recorded = mountedUiHash.get(it.name)
    if (recorded !== undefined && recorded !== it.uiHash) out.set(it.name, it.uiHash)
  }
  return out
}

// refreshPluginCard applies one plugin's update: the recorded hash moves to
// the disk truth, and the open card — there is at most one, openPluginCard's
// swap rule — is closed (running the module's cleanup) and remounted through
// the same open call, whose rebuilt ctx and identical opts.host put the new
// module back where the old one lived. The ?v= on the re-import is what
// makes the browser see the new file: the module registry would otherwise
// hand back the old module for the same URL forever. No open card means
// there is nothing to remount — recording the hash alone clears the badges.
export function refreshPluginCard(name: string, uiHash: string): void {
  mountedUiHash.set(name, uiHash)
  const last = lastOpen
  if (last && last.card.name === name) {
    // A refresh's close is not a user close: the hosted shell's undock hook
    // would tear the pane down under the remount (hostedSelfClosed → pane
    // close) and strand the new module in a hidden pane. Disarm it for this
    // one close; the remount re-arms it from the same opts.
    hostedOnClosed = null
    void openPluginCard({ ...last.card, uiHash }, last.opts)
  }
}

let sheetEl: HTMLElement | null = null
let cleanup: (() => void) | null = null
// The shell's undock hook for a hosted card: fired once from the closing
// closePluginCard call, then cleared (a late re-close must not re-fire it).
let hostedOnClosed: (() => void) | null = null
// The fullscreenchange listener rides with the sheet. Its hosted target (the
// shell's pane body) outlives every card, so a close that only dropped the
// sheet would leave one listener behind per swap.
let fsListen: { target: HTMLElement; handler: () => void } | null = null

// The Keyboard Lock API is Chromium-only and absent from lib.dom. A
// keyboard object without lock counts as none: setFullscreen would throw
// synchronously on it, before the module's .catch() can see anything.
type KeyboardLock = { lock: () => Promise<void>; unlock: () => void }
function keyboardLock(): KeyboardLock | undefined {
  const kb = (navigator as Navigator & { keyboard?: Partial<KeyboardLock> }).keyboard
  return typeof kb?.lock === 'function' ? (kb as KeyboardLock) : undefined
}

export function closePluginCard(): void {
  if (fsListen) fsListen.target.removeEventListener('fullscreenchange', fsListen.handler)
  fsListen = null
  cleanup?.()
  cleanup = null
  // The exit below fires its fullscreenchange after the listener is gone, so
  // a fullscreen card's keyboard lock is released here.
  keyboardLock()?.unlock()
  if (document.fullscreenElement) void document.exitFullscreen().catch(() => undefined)
  sheetEl?.remove()
  sheetEl = null
  lastOpen = null
  const cb = hostedOnClosed
  hostedOnClosed = null
  cb?.()
}

// openPluginCard shows one card at a time (reopening swaps). loader and
// getChannel are injectable for tests; production uses a dynamic import and
// the live ws connection. host mounts the card into a supplied container
// (the desktop pane) instead of the document-body veil; onClosed fires once
// when that hosted card is closed.
export async function openPluginCard(
  card: PluginCard,
  opts: {
    loader?: RendererLoader
    getChannel?: () => { openChannel: (name: string) => Channel }
    host?: HTMLElement
    onClosed?: () => void
  } = {},
): Promise<void> {
  closePluginCard()
  // The refresh remount's args: stored after the close above (which clears
  // any previous card's record) so it always describes the card this call
  // is about to show.
  lastOpen = { card, opts }
  const getChannel = opts.getChannel ?? (() => getConnection())

  const hosted = opts.host
  const veil = createElement('div', 'vnc-veil')
  veil.style.display = ''
  const sheet = createElement('div', hosted ? 'vnc-sheet pane-hosted' : 'vnc-sheet')
  // Bar mirrors the VNC console toolbar's design language (vnc_console.ts):
  // one compact row whose first child is the ‹ back, then the plugin slot.
  // Fixed h-11 (the chat header's 44px): one bar standard across VNC, plugin
  // and artifact bars.
  const bar = createElement('div', 'flex items-center gap-[7px] px-3.5 h-11 text-[11px] text-t2')
  bar.setAttribute('data-plugin-bar', '')
  // Close lives top-left (左上=关闭自己): the window's top-right corner is
  // reserved for the frameless shell's min/max/close trio.
  const backBtn = createElement('span', 'text-t2 cursor-pointer select-none -ml-1.5 flex items-center')
  backBtn.setAttribute('data-plugin-back', '')
  backBtn.append(renderIcon('chevron-left', { size: 16 }))
  backBtn.addEventListener('click', closePluginCard)
  // capitalize is visual only: the id (browser, apps) stays the DOM text.
  const title = createElement('span', 'min-w-0 truncate text-[13px] font-semibold text-t1 capitalize')
  title.textContent = card.name
  const dot = createElement('span', 'h-[4px] w-[4px] shrink-0 rounded-full bg-t3')
  // The slot is the bar's one flex-1 region: it grows to fill the space
  // between the dot and ✕ (min-w-0 so a module may scroll horizontally
  // inside it), and its children lay out left-to-right via plain append.
  // Its bare flex+items-center default lines a plain append up with the
  // title; header ordering inside the slot and any spacing tweaks are the
  // module's decisions, same trust boundary as the rest of the plugin UI;
  // mount() hands the element over via ctx.headerSlot.
  const slot = createElement('span', 'flex items-center flex-1 min-w-0')
  bar.append(backBtn, title, dot, slot)
  // Transparent: the sheet's themed surface is the card's background. The
  // VNC screen's dark bezel (.vnc-screen) is that console's, not a plugin
  // card's — a plugin paints what it wants over the theme.
  const container = createElement('div', 'flex-1 min-h-0 relative overflow-hidden plugin-card-body')
  sheet.append(bar, container)
  // Hosted state is committed before the loader await: a close during the
  // await still finds a coherent module state (sheet attached, hook armed).
  if (hosted) {
    hosted.appendChild(sheet)
    sheetEl = sheet
    hostedOnClosed = opts.onClosed ?? null
  } else {
    veil.append(sheet)
    document.body.append(veil)
    sheetEl = veil
  }
  // Guard anchor: this call's mount root. A close or a newer open while the
  // loader is in flight moves sheetEl away from it, voiding this call.
  const myRoot = sheetEl
  // Fullscreen targets the mount root: in hosted mode the veil never enters
  // the DOM, so a request or a fullscreenchange listener left there would
  // never run — the keyboard lock would leak past the browser's own exit.
  const fsTarget: HTMLElement = hosted ?? veil

  const ctx = {
    openChannel: (plugin: string) => getChannel().openChannel(plugin),
    close: closePluginCard,
    // Same element every call: modules keep their reference across mounts.
    headerSlot: () => slot,
    // Fullscreen is the browser's own on the veil: it hides the browser UI,
    // sizes the sheet through .vnc-veil:fullscreen, and is the only state in
    // which Chromium's Keyboard Lock takes Ctrl+W and friends away from the
    // browser. Returns the browser's promise so a refusal can be seen.
    // Where the API is missing or the document not allowed fullscreen (a
    // WebView without custom-view support, iOS Safari) requestFullscreen is
    // a silent no-op: the sheet takes the VNC console's in-page maximize
    // (.vnc-max) instead, and there is no lock to take.
    setFullscreen: (on: boolean): Promise<void> => {
      if (!document.fullscreenEnabled || typeof fsTarget.requestFullscreen !== 'function') {
        sheet.classList.toggle('vnc-max', on)
        return Promise.resolve()
      }
      if (on) {
        void keyboardLock()?.lock().catch(() => undefined)
        // A refusal gives the lock back: held, it would lock every key of
        // the next fullscreen (the VNC chip's) that goes through the API.
        const request = fsTarget.requestFullscreen?.() ?? Promise.reject(new Error('fullscreen unavailable'))
        return request.catch((e: unknown) => {
          keyboardLock()?.unlock()
          throw e
        })
      }
      keyboardLock()?.unlock()
      return document.fullscreenElement ? document.exitFullscreen() : Promise.resolve()
    },
  }
  // The browser can leave fullscreen on its own (Android's back button or
  // gesture, Esc — held down where the keyboard lock is on): the lock is
  // released with it.
  const onFullscreenChange = (): void => {
    if (!document.fullscreenElement) keyboardLock()?.unlock()
  }
  fsTarget.addEventListener('fullscreenchange', onFullscreenChange)
  fsListen = { target: fsTarget, handler: onFullscreenChange }
  try {
    // The cache-buster is what a refresh rides on: the daemon serves ui.js
    // fresh from disk regardless of the query, but the browser's module
    // registry dedupes by URL — without a changed ?v= it would keep handing
    // back the old module.
    const importUrl = card.uiHash ? `${card.ui}?v=${card.uiHash}` : card.ui
    const mod = await (opts.loader ?? defaultLoader)(importUrl)
    // A close or swap during the await removed this call's root: mounting
    // now would run the module headless inside a detached container and
    // lose (or overwrite) the next card's cleanup registration.
    if (sheetEl !== myRoot) return
    const maybe = mod.mount(container, ctx)
    if (typeof maybe === 'function') cleanup = maybe
    // Baseline only on a mount that actually happened: a failed import left
    // the old module (and its record) live.
    if (card.uiHash) mountedUiHash.set(card.name, card.uiHash)
  } catch (e) {
    container.textContent = `plugin ui failed: ${String(e)}`
  }
}
