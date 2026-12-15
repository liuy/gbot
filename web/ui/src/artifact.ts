import type { Block } from './model'
import type { ArtifactListItem } from './types'
import { createElement } from './dom'
import { renderIcon } from './icons'
import { createIconButton } from './buttons'
import { loadModelViewer } from './model_viewer_loader'
import { t } from './i18n'
import { builtinGame, GAME_TITLE_KEYS } from './games'
import { isImeKeyEvent } from './utils'

// Tool summaries carry the raw Write/Edit file_path. The current convention
// is an absolute <projectspace>/artifacts/... path; the relative artifacts/
// prefix stays recognized for transcripts recorded by the old redirect
// mechanism (same file in both forms dedupes to the same card name).
const ARTIFACT_PREFIX = 'artifacts/'
const ARTIFACT_SEG = '/artifacts/'

// isArtifactPath reports whether a Write/Edit file_path lands inside an
// artifacts directory — an /artifacts/ path segment (absolute form) or the
// legacy relative prefix.
function isArtifactPath(path: string): boolean {
  return path.startsWith(ARTIFACT_PREFIX) || path.includes(ARTIFACT_SEG)
}

// artifactName extracts the path below the artifacts directory.
function artifactName(path: string): string {
  if (path.startsWith(ARTIFACT_PREFIX)) return path.slice(ARTIFACT_PREFIX.length)
  const i = path.indexOf(ARTIFACT_SEG)
  return path.slice(i + ARTIFACT_SEG.length)
}

export type ArtifactWrite = {
  name: string
  updated: boolean
}

// collectArtifactWrites derives artifact cards purely from a block tree — the
// same function serves live query_end and history replay, so replay needs no
// separate logic. Dedup keeps the LAST write per file: iteration prompts say
// "Edit the existing file", and updated === last write was an Edit is a purely
// local rule that stays consistent across out-of-order history pages.
export function collectArtifactWrites(blocks: Block[]): ArtifactWrite[] {
  const byName = new Map<string, ArtifactWrite>()
  walk(blocks)
  return [...byName.values()]

  function walk(list: Block[]) {
    for (const b of list) {
      if (b.kind !== 'tool') continue
      if (
        (b.name === 'Write' || b.name === 'Edit') &&
        b.state === 'done' &&
        isArtifactPath(b.summary)
      ) {
        const name = artifactName(b.summary)
        if (name) byName.set(name, { name, updated: b.name === 'Edit' })
      }
      // Wire blocks may omit children (JSON omitempty on the wire type).
      if (b.children && b.children.length > 0) walk(b.children)
    }
  }
}

export function artifactURL(name: string): string {
  // Encode per segment so the directory slash survives as a separator.
  const encoded = name.split('/').map(encodeURIComponent).join('/')
  return `/artifacts/${encoded}`
}

// Display-name mapping for builtin games (L22): opening a game shows its
// localized name (中国象棋 / Chinese Chess), never the file-ish id — the
// Display names come from games.ts (GAME_TITLE_KEYS) — every surface
// renders the same key for the same entry; anything else passes through
// verbatim, and the id (not this title) stays the artifact key for URLs,
// downloads and docked-row highlighting.
const artifactDisplayName = (name: string): string => {
  const key = GAME_TITLE_KEYS[name]
  return key === undefined ? name : t(key)
}

// isGLTFArtifactName reports whether an artifact opens the 3D viewer instead
// of the iframe: glTF binaries and JSON are the only artifact types a browser
// cannot render from a Content-Type alone.
export function isGLTFArtifactName(name: string): boolean {
  return /\.(glb|gltf)$/i.test(name)
}

// The walk toggle is always visible (single-user deployment); ?walk-off
// hides it as a kill-switch.
export function isWalkToggleEnabled(search: string): boolean {
  return !new URLSearchParams(search).has('walk-off')
}

// The artifacts directory is the source of truth, so the list is fetched on
// demand (sidebar open) rather than tracked as state pushed over the WS.
export async function fetchArtifactList(): Promise<ArtifactListItem[]> {
  const res = await fetch('/api/artifacts')
  if (!res.ok) throw new Error(`artifact list fetch failed: ${res.status}`)
  return res.json()
}

export function formatArtifactSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}

export function createArtifactCard(
  write: ArtifactWrite,
  onOpen: (name: string) => void,
): HTMLElement {
  const card = createElement('div', 'artifact-card')

  const preview = createElement('div', 'card-preview')
  // No thumbnail for download-type artifacts: the iframe would navigate to the
  // file itself, and the App's WebView DownloadListener turns that navigation
  // into a real download the moment the card scrolls into view — bypassing the
  // confirm card entirely. Images are the exception: browsers render them in
  // the frame, so the navigation never becomes a download.
  if (!isDownloadableArtifact(write.name) || isImageArtifact(write.name)) {
    const frame = createElement('iframe')
    frame.src = artifactURL(write.name)
    frame.setAttribute('loading', 'lazy')
    // Thumbnails run NO scripts: an iframe page keeps running its JS/WebGL
    // forever after load (offscreen iframes are not throttled), so a chat
    // full of artifact cards would hold one live page — and GPU context —
    // per card. Sandbox without allow-scripts renders the page statically;
    // the sheet stays the one interactive surface (≤1 live artifact page).
    frame.setAttribute('sandbox', '')
    // Thumbnail is decorative — keep it out of the tab order; preview is not
    // interactive either (pointer-events:none in CSS), the whole card clicks.
    frame.setAttribute('tabindex', '-1')
    preview.appendChild(frame)
  }

  const body = createElement('div', 'card-body')
  const titleRow = createElement('div', 'card-title-row')
  const title = createElement('span', 'card-title')
  title.textContent = write.name.split('/').pop() ?? write.name
  titleRow.appendChild(title)
  const meta = createElement('span', 'card-meta-inline')
  const sizeEl = createElement('span')
  sizeEl.textContent = '—'
  meta.appendChild(sizeEl)
  if (write.updated) {
    const dot = createElement('span', 'card-fresh-dot')
    const sep = createElement('span')
    sep.textContent = '·'
    const updated = createElement('span', 'card-updated')
    updated.textContent = 'Updated'
    titleRow.appendChild(dot)
    meta.append(sep, updated)
    card.classList.add('stale')
  }
  titleRow.appendChild(meta)
  body.appendChild(titleRow)
  card.append(preview, body)

  // The wire stream never carries byte counts (Write/Edit output is a one-line
  // confirmation), so HEAD is the only size source; failures keep the em-dash.
  fetch(artifactURL(write.name), { method: 'HEAD' })
    .then((res) => res.headers.get('content-length'))
    .then((len) => {
      const bytes = len === null ? NaN : Number.parseInt(len, 10)
      if (Number.isFinite(bytes)) sizeEl.textContent = formatArtifactSize(bytes)
    })
    .catch(() => {})

  card.addEventListener('click', () => {
    // Opening the sheet shows the current content — consume the stale marker.
    card.classList.remove('stale')
    onOpen(write.name)
  })
  return card
}

export interface ArtifactSheetHandles {
  root: HTMLElement
  // hosted: the desktop pane mounts this sheet (desktop_shell.ts) — the
  // phone handle gives way to the pane bar; absent/false is the phone
  // bottom sheet.
  open: (name: string, opts?: { hosted?: boolean }) => void
  close: () => void
  isOpen: () => boolean
  current: () => string
  reload: () => void
}

const SHEET_MIN_H = 15 // below this pct on release → collapse
const SHEET_MAX_H = 92 // ceiling: leave room for the system status bar
const SHEET_DRAG_FLOOR = 10 // floor while dragging; release still decides close
const SHEET_DRAG_SLOP = 5 // movement under this counts as a click (close)
const SHEET_DEFAULT_H = 70

export function createArtifactSheet(opts: { onSelfClose?: () => void } = {}): ArtifactSheetHandles {
  const root = createElement('div', 'artifact-sheet')
  const frame = createElement('iframe')
  // No sandbox attribute here: the response CSP header carries the sandbox
  // policy (allow-scripts allow-same-origin). An attribute-level sandbox
  // without allow-same-origin would re-opaque the origin and kill
  // localStorage despite the header.
  const handle = createElement('div', 'sheet-handle')
  const modelHost = createElement('div', 'gltf-host')
  modelHost.style.display = 'none'

  // Walk-mode state rides dataset.walk on the sheet root — '' (orbit) |
  // 'entering' | 'active' — which is the CSS and test anchor; the walkFailed
  // notice is spinner-only state. The four controls below live in the top
  // bar (appended there with it), itself a root child, so a
  // modelHost.replaceChildren() remount can never wipe them.
  const walkToggle = createElement('button', 'walk-toggle')
  walkToggle.type = 'button'
  const walkSpinner = createElement('div', 'walk-loading')
  const walkHint = createElement('div', 'walk-hint')
  // The bar's download chip: one affordance for every openable type on both
  // surfaces (phone sheet and desktop pane) — the type-gated floating glass
  // button it replaced was invisible-on-light-theme liability. The target
  // name rides a dedicated variable set at open() instead of currentName
  // (which survives close), so a click on a closed sheet downloads nothing.
  // p-2 makes a 32px touch target — the same stray-thumb-tap class of risk
  // the vnc veil-tap close carried: a bare 16px glyph on the phone band is
  // too easy to hit while reaching for the walk toggle.
  const downloadBtn = createIconButton({
    icon: 'download',
    label: t('artifactDownload'),
    labelKey: 'artifactDownload',
    variant: 'ghost',
    size: 'auto',
    iconSize: 16,
    className: 'cursor-pointer select-none p-2',
  })
  downloadBtn.setAttribute('data-artifact-download', '')
  let downloadName = ''
  downloadBtn.addEventListener('click', () => {
    if (downloadName === '') return
    downloadArtifact(downloadName)
  })
  root.append(frame, modelHost, handle)

  // Entry: text CTA naming the mode. Inside: exit icon only (label kept for
  // a11y). Same vertical padding as .walk-hint so the capsules align.
  const setWalkToggleMode = (walking: boolean) => {
    walkToggle.classList.toggle('icon-only', walking)
    if (walking) {
      walkToggle.replaceChildren(renderIcon('door-exit', { size: 14 }))
      walkToggle.setAttribute('aria-label', t('walkExit'))
    } else {
      walkToggle.textContent = t('walkEnter')
      walkToggle.removeAttribute('aria-label')
    }
  }
  setWalkToggleMode(false)

  // One of the two surfaces is visible at a time; display:'' restores the
  // CSS default (iframe block, host flex child of the sheet).
  const showFrame = (show: boolean) => {
    frame.style.display = show ? '' : 'none'
    modelHost.style.display = show ? 'none' : ''
  }

  let walkElement: HTMLElement | null = null

  const showWalkSpinner = (text: string | null) => {
    if (text === null) {
      walkSpinner.style.display = 'none'
      return
    }
    walkSpinner.classList.toggle('failed', text === t('walkFailed'))
    // Informational copy: no spinner glyph — nothing is loading.
    walkSpinner.classList.toggle('notice', text === t('walkNoFloor'))
    walkSpinner.textContent = text
    walkSpinner.style.display = ''
  }

  // UI-only reset: the mounted element itself is torn down by the
  // replaceChildren() that every caller of this performs (or is about to).
  const resetWalkUi = () => {
    walkElement = null
    root.dataset.walk = ''
    showWalkSpinner(null)
    setWalkToggleMode(false)
    walkHint.classList.remove('visible')
  }

  // Desktop hint renders real keycap chips — the fastest-to-read control
  // idiom; touch keeps the plain zone sentence. Coarse pointer is the
  // touch-first test (a touchscreen laptop has maxTouchPoints > 0 but a
  // fine mouse); jsdom has no matchMedia and falls back to maxTouchPoints.
  const setWalkHint = () => {
    walkHint.replaceChildren()
    const coarse = window.matchMedia == null
      ? navigator.maxTouchPoints > 0
      : window.matchMedia('(pointer: coarse)').matches
    if (coarse) {
      walkHint.textContent = t('walkHintTouch')
      return
    }
    for (const key of ['W', 'A', 'S', 'D']) {
      const kbd = document.createElement('kbd')
      kbd.textContent = key
      walkHint.append(kbd)
    }
    const move = document.createElement('span')
    move.textContent = t('walkHintMove')
    const dot = document.createElement('i')
    dot.textContent = '·'
    const look = document.createElement('span')
    look.textContent = t('walkHintLook')
    walkHint.append(move, dot, look)
  }

  const enterWalk = () => {
    if (walkElement == null) return
    walkElement.setAttribute('walk', '')
    root.dataset.walk = 'entering'
    showWalkSpinner(t('walkIndexing'))
    setWalkToggleMode(true)
    setWalkHint()
    walkHint.classList.add('visible')
  }

  const exitWalk = () => {
    walkElement?.removeAttribute('walk')
    root.dataset.walk = ''
    showWalkSpinner(null)
    setWalkToggleMode(false)
    walkHint.classList.remove('visible')
  }

  // Both failure paths (fork walk-error, base-element webglcontextlost) land
  // here: back to orbit with the failure copy held until the next transition.
  // `no-walkable-floor` is not a malfunction — the model simply has nothing
  // to stand on — so the copy names that and the toggle hides for this mount
  // (clicking it again could only repeat the answer).
  let noFloorTimer = 0
  const failWalk = (message?: string) => {
    if (root.dataset.walk === '') return
    exitWalk()
    if (message === 'no-walkable-floor') {
      walkToggle.style.display = 'none'
      showWalkSpinner(t('walkNoFloor'))
      // Informational, not an error state — auto-dismiss like a toast (3 s:
      // the short-copy convention, Ant Design's default). The text latch
      // keeps the timer from clearing a newer transition's copy, and the
      // handle keeps back-to-back refusals from stacking timers.
      if (noFloorTimer !== 0) {
        window.clearTimeout(noFloorTimer)
      }
      noFloorTimer = window.setTimeout(() => {
        noFloorTimer = 0
        if (walkSpinner.textContent === t('walkNoFloor')) {
          showWalkSpinner(null)
        }
      }, 3000)
      return
    }
    showWalkSpinner(t('walkFailed'))
  }

  // The hint persists the whole walk session and retires on the first real
  // input only: a touch pointerdown anywhere on the viewer (joystick anchor
  // or look drag) on touch devices; a desktop drag retires it via the same
  // pointerdown path (pointer lock is no longer used on desktop).
  const hideWalkHint = () => {
    walkHint.classList.remove('visible')
  }
  const onWalkPointerDown = () => {
    if (root.dataset.walk === '') return
    hideWalkHint()
  }

  walkToggle.addEventListener('click', () => {
    if (walkElement == null) return
    if (root.dataset.walk === '') {
      enterWalk()
    } else {
      exitWalk()
    }
  })

  // Toggle visibility: GLB artifact open; ?walk-off is the kill-switch.
  const syncWalkToggle = (glTF: boolean) => {
    walkToggle.style.display = glTF && isWalkToggleEnabled(location.search) ? '' : 'none'
  }

  // The <model-viewer> element (our model-viewer fork) carries its own
  // loading/error UI — no overlay of ours on top of it.
  const mountModelViewer = (url: string) => {
    const el = document.createElement('model-viewer') as HTMLElement
    el.className = 'w-full h-full'
    el.setAttribute('src', url)
    el.setAttribute('camera-controls', '')
    el.setAttribute('tone-mapping', 'neutral')
    el.setAttribute('shadow-intensity', '1')
    el.setAttribute('touch-action', 'pan-y')
    // Walk events ride on the element itself so a remount starts clean.
    el.addEventListener('walk-indexed', () => {
      // Only the entering state accepts the event — a late event after an
      // exit (exit-during-indexing race) must change nothing.
      if (root.dataset.walk !== 'entering') return
      root.dataset.walk = 'active'
      showWalkSpinner(null)
    })
    el.addEventListener('walk-error', (event) => {
      failWalk((event as CustomEvent<{ message?: string }>).detail?.message)
    })
    // The base element re-dispatches WebGL context loss and load failure as
    // error events with detail.type — only those types are walk-relevant.
    el.addEventListener('error', (event) => {
      // The DOM types the element error event as ErrorEvent; the fork's
      // re-dispatches are CustomEvents carrying detail.
      const type = (event as unknown as CustomEvent<{ type?: string }>).detail?.type
      // A load failure while entering means walk-indexed never fires — fail
      // the walk instead of holding the indexing copy forever.
      if (type === 'webglcontextlost' || type === 'loadfailure') failWalk()
    })
    el.addEventListener('pointerdown', onWalkPointerDown)
    walkElement = el
    modelHost.replaceChildren(el)
    return el
  }

  // Height is state-driven, never measured: jsdom's getBoundingClientRect is
  // always 0, and the drag math needs the pre-drag pct as a number anyway.
  let heightPct = 0
  let opened = false
  let currentName = ''
  const setHeight = (pct: number) => {
    heightPct = pct
    root.style.height = pct > 0 ? `${Math.round(pct)}%` : '0px'
  }
  setHeight(0)

  // The sheet's 44px top bar in the plugin/VNC bar geometry (plugin_host.ts)
  // — ‹ back · file icon · name · meta · actions. A permanent first child on
  // every surface: the phone sheet carries the same band as the desktop pane,
  // the plugin and VNC sheets being the precedent, while the bottom handle
  // stays the phone's primary dismissal (‹ is the explicit fallback).
  const bar = createElement('div', 'flex items-center gap-[7px] px-3.5 h-11 text-[11px] text-t2')
  bar.setAttribute('data-artifact-bar', '')
  // Close lives top-left (左上=关闭自己), mirroring the plugin card's back
  // span; the window's top-right corner is reserved for the frameless shell's
  // min/max/close trio.
  const barBack = createElement('span', 'text-t2 cursor-pointer select-none -ml-1.5 flex items-center')
  barBack.setAttribute('data-artifact-back', '')
  barBack.append(renderIcon('chevron-left', { size: 16 }))
  // The one close every path shares: the shell's onSelfClose chain owns the
  // undock from here.
  barBack.addEventListener('click', () => close())
  const barIcon = createElement('span', 'flex shrink-0 items-center text-t3')
  barIcon.setAttribute('data-artifact-bar-icon', '')
  barIcon.append(renderIcon('file', { size: 15 }))
  const barName = createElement('span', 'min-w-0 truncate text-[13px] font-semibold text-t1')
  barName.setAttribute('data-artifact-name', '')
  // flex-1 pushes the actions right; the spinner and hint copy sit in it as
  // meta text right after the name. overflow-hidden clips the transient
  // chip/hint on narrow phones instead of bleeding into the actions.
  const barMeta = createElement('span', 'flex min-w-0 flex-1 items-center gap-2 overflow-hidden')
  barMeta.setAttribute('data-artifact-meta', '')
  const barActions = createElement('span', 'flex shrink-0 items-center gap-1')
  barActions.setAttribute('data-artifact-actions', '')
  bar.append(barBack, barIcon, barName, barMeta, barActions)
  // One home for the four controls on every surface: spinner/hint in the
  // meta slot, download/walk in actions — no re-stacking on re-host.
  barMeta.append(walkSpinner, walkHint)
  barActions.append(downloadBtn, walkToggle)
  root.prepend(bar)

  // pane-hosted on the root is the CSS anchor that hides the phone handle
  // and re-anchors the sheet into the desktop pane (index.css).
  const setHosted = (on: boolean) => {
    root.classList.toggle('pane-hosted', on)
  }

  const open = (name: string, opts: { hosted?: boolean } = {}) => {
    setHosted(opts.hosted === true)
    currentName = name
    barName.textContent = artifactDisplayName(name)
    // Games open as a game panel, not a file view: the bar carries the
    // game's own glyph and the download affordance hides (a built-in game
    // is not a downloadable product). Plain files keep the file icon and
    // the download chip on every re-open.
    const game = builtinGame(name)
    if (game) {
      barIcon.innerHTML = game.icon
      downloadBtn.classList.add('hidden')
      downloadName = ''
    } else {
      barIcon.replaceChildren(renderIcon('file', { size: 15 }))
      downloadBtn.classList.remove('hidden')
      downloadName = name
    }
    // Game titles carry a data-i18n anchor so a locale switch rewrites the
    // open sheet's title in place; plain file names have no key and must
    // NOT carry the attribute (retranslate would overwrite the name).
    const titleKey = GAME_TITLE_KEYS[name]
    if (titleKey !== undefined) barName.setAttribute('data-i18n', titleKey)
    else barName.removeAttribute('data-i18n')
    opened = true
    root.classList.remove('dragging')
    setHeight(SHEET_DEFAULT_H)
    if (isGLTFArtifactName(name)) {
      // about:blank unloads a previously-open HTML artifact — clearing the
      // attribute alone would leave its JS running in the frame.
      frame.src = 'about:blank'
      showFrame(false)
      // A fresh mount never carries the walk attribute, so the walk state
      // reset is explicit — the bar chrome survives the remount.
      resetWalkUi()
      syncWalkToggle(true)
      loadModelViewer()
        .then(() => {
          // Close clears currentName; a collapse (close) during the
          // multi-second bundle import must not mount afterwards.
          if (currentName !== name || !opened) return
          mountModelViewer(artifactURL(name))
        })
        .catch((err: unknown) => {
          if (currentName !== name || !opened) return
          console.error('glTF: model-viewer bundle failed to load', err)
        })
    } else {
      resetWalkUi()
      syncWalkToggle(false)
      // A non-glTF open retires any mounted model-viewer element.
      modelHost.replaceChildren()
      showFrame(true)
      frame.src = artifactURL(name)
    }
  }
  const current = () => currentName

  const close = () => {
    opened = false
    root.classList.remove('dragging')
    setHeight(0)
    // Unload the embedded page: a collapsed sheet keeps its iframe alive, and
    // the page's JS/WebGL would keep running at zero height (same idiom as
    // the glTF branch in open()).
    frame.src = 'about:blank'
    // Covers the drag-to-collapse path: the viewer must not keep GPU
    // resources or an in-flight fetch while collapsed.
    modelHost.replaceChildren()
    resetWalkUi()
    syncWalkToggle(false)
    // Disarm the chip against a stale click: the guard lives in the state
    // variable — the button itself stays mounted bar chrome.
    downloadName = ''
    // A closed sheet is phone-shaped: the hosted class leaves here, before
    // the shell reparents the root back home.
    setHosted(false)
    // The shell's undock hook: handle tap (slop path), drag-to-collapse, the
    // hosted bar's ‹ and shell teardown all run through this one close, so
    // one firing point covers them all.
    opts.onSelfClose?.()
  }

  let dragStartY = 0
  let dragStartH = 0
  let dragging = false
  let maybeDrag = false

  handle.addEventListener('pointerdown', (e) => {
    e.preventDefault()
    // jsdom has no pointer capture — optional chain keeps tests running.
    handle.setPointerCapture?.(e.pointerId)
    maybeDrag = true
    dragging = false
    dragStartY = e.clientY
    dragStartH = heightPct
  })

  handle.addEventListener('pointermove', (e) => {
    if (!maybeDrag) return
    const dy = e.clientY - dragStartY // downward positive → taller
    if (!dragging && Math.abs(dy) > SHEET_DRAG_SLOP) {
      dragging = true
      root.classList.add('dragging')
    }
    if (dragging) {
      const h = Math.max(
        SHEET_DRAG_FLOOR,
        Math.min(SHEET_MAX_H, dragStartH + (dy / window.innerHeight) * 100),
      )
      setHeight(h)
    }
  })

  const endDrag = () => {
    if (!maybeDrag) return
    maybeDrag = false
    if (!dragging) {
      close()
      return
    }
    dragging = false
    root.classList.remove('dragging')
    if (heightPct < SHEET_MIN_H) close()
  }
  handle.addEventListener('pointerup', endDrag)
  handle.addEventListener('pointercancel', endDrag)

  const reload = () => {
    // A collapsed sheet must not resurrect GPU work: without this guard a
    // reload() after close() on a glTF current would remount the model-viewer
    // into the 0px sheet.
    if (!opened) return
    if (isGLTFArtifactName(currentName)) {
      // Reload always lands in orbit: the fresh element mounts without the
      // walk attribute, and the bar chrome survives the remount — only this
      // explicit reset clears walk state.
      resetWalkUi()
      // Remounting the element refetches the model — that IS the reload
      // for the viewer (no frame src to self-assign).
      mountModelViewer(artifactURL(currentName))
      return
    }
    // Re-assigning src reloads the frame: the serve route is no-store with a
    // zero modtime, so the fetch cannot be satisfied from cache.
    // eslint-disable-next-line no-self-assign -- intentional reload idiom
    frame.src = frame.src
  }

  return { root, open, close, isOpen: () => opened, current, reload }
}

// Installers, archives and office/document types cannot render in the preview
// iframe (blank sheet at best, a WebView download at worst), so they take the
// confirm-then-download path instead of the sheet.
// Shared so the two memberships can never drift: an extension added to one
// list but not the other silently flips images to the confirm gate or drops
// their thumbnails.
const IMAGE_RE = /\.(png|jpe?g|webp|gif|svg)$/i
// centered confirm instead and go through a top-level anchor hit. glb/gltf
// stay out — the model-viewer path renders those. Images are inert members
// now that the bar's download chip no longer gates by type: they preview
// natively (thumbnail and sheet) and the confirm gate excludes them.
export function isDownloadableArtifact(name: string): boolean {
  return /\.(apk|zip|gz|tgz|xz|7z|rar|tar|deb|rpm|dmg|exe|iso|jar|csv|xlsx|xls|docx|doc|pptx|ppt|bin)$/i.test(name) || IMAGE_RE.test(name)
}

// isImageArtifact reports whether an artifact renders as an image in a frame
// (card thumbnail and sheet preview) — true even though the name also counts
// as a download type for the confirm gate.
export function isImageArtifact(name: string): boolean {
  return IMAGE_RE.test(name)
}

export function downloadArtifact(name: string): void {
  const a = createElement('a')
  a.href = artifactURL(name)
  a.download = name
  document.body.appendChild(a)
  a.click()
  a.remove()
}

// Only one confirm may be on screen: two rapid taps would stack two scrims.
// The newest request supersedes the open one, whose promise resolves false so
// its caller can never download the name the user did not settle on.
let activeConfirm: ((yes: boolean) => void) | null = null

// Centered glass confirm for download-type artifacts: file name, then
// cancel/download. A 68 MB accidental tap deserves an explicit yes.
// Resolves true only when the user picked download.
export function confirmArtifactDownload(name: string): Promise<boolean> {
  activeConfirm?.(false)
  return new Promise((resolve) => {
    const scrim = createElement('div', 'share-dl-scrim')
    const card = createElement('div', 'share-dl')

    const nameEl = createElement('div', 'share-dl-name')
    nameEl.textContent = name

    const actions = createElement('div', 'share-dl-actions')
    const cancel = createElement('button', 'share-dl-btn')
    cancel.textContent = t('shareDlCancel')
    const ok = createElement('button', 'share-dl-btn share-dl-ok')
    ok.textContent = t('shareDlOk')
    actions.append(cancel, ok)

    card.append(nameEl, actions)
    document.body.append(scrim, card)

    const done = (yes: boolean) => {
      activeConfirm = null
      scrim.remove()
      card.remove()
      window.removeEventListener('keydown', onKey, true)
      resolve(yes)
    }
    activeConfirm = done
    const onKey = (e: KeyboardEvent) => {
      if (isImeKeyEvent(e)) return
      if (e.key === 'Escape') {
        // Consume the event: this confirm is the topmost layer. The window-
        // capture phase runs before chat.ts's document-level layered-close listener
        // in BOTH real keypresses and synthetic dispatches — so the consumption
        // wins regardless of registration order; the surface underneath survives.
        e.stopImmediatePropagation()
        done(false)
      }
    }
    window.addEventListener('keydown', onKey, true)
    scrim.addEventListener('click', () => done(false))
    cancel.addEventListener('click', () => done(false))
    ok.addEventListener('click', () => done(true))
  })
}
