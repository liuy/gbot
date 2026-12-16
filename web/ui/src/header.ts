// @ts-expect-error fuzzysearch has no types
import fuzzysearch from 'fuzzysearch'
import { createPopupPanel, createPopupHost, createOutsideClick, formatTokenCount, isImeKeyEvent, placePopupAtTrigger, clearPopupPlacement, twoStepConfirm } from './utils'
import type { ContextBreakdownData, ContextCategoryData, PromptSectionData } from './types'
import { createElement, createNode, cx } from './dom'
import { createIconButton, createTextButton, createComboButton } from './buttons'
import { renderIcon } from './icons'
import { t } from './i18n'
import type { StaticKey } from './i18n'
import { createTargetStore } from './target_store'

export interface HeaderHandles {
  root: HTMLElement
  setStatus: (connected: boolean) => void
  setModel: (model: string) => void
  onHamburgerClick: (handler: () => void) => void
  setModels: (models: { provider: string; model: string; quota?: string }[], curProvider: string, curModel: string) => void
  setQuota: (provider: string, quota: string) => void
  setEngines: (engines: EngineEntry[], activeID: string) => void
  setContext: (used: number, total: number) => void
  setContextBreakdown: (data: ContextBreakdownData | null) => void
  hideContextBreakdown: () => void
  setStreaming: (streaming: boolean) => void
  // Esc layered close (chat.ts): closes the topmost open header popover
  // (context, target picker, engine, model — one per call), true when one
  // was open, false when none was.
  closeTopPopover: () => boolean
}

interface ModelEntry {
  provider: string
  model: string
  quota?: string
}

interface EngineEntry {
  id: string
  name: string
  model: string
  busy?: boolean
  system?: boolean
}

function createModelPicker(
  onSelect: (provider: string, model: string) => void,
  onRequestQuota?: () => void,
): { wrap: HTMLElement; setLabel: (text: string) => void; setModels: (models: ModelEntry[], curProvider: string, curModel: string) => void; setQuota: (provider: string, quota: string) => void; setStreaming: (s: boolean) => void; isOpen: () => boolean; close: () => void } {
  const searchWrap = createElement('div', 'flex items-center gap-2 mx-3 my-2 px-3 py-2 rounded-lg bg-ink3/40')
  searchWrap.appendChild(renderIcon('search', { size: 14, className: 'text-t3 shrink-0' }))
  const searchInput = createNode('textarea', {
    className:
      'flex-1 bg-transparent text-[13px] text-t1 placeholder-t3 outline-none resize-none',
    props: { rows: 1, placeholder: t('headerSearch'), spellcheck: false },
    attrs: { autocapitalize: 'off', autocorrect: 'off', 'data-i18n-placeholder': 'headerSearch' },
    style: { fontFamily: 'inherit' },
  })
  ;(searchInput.style as unknown as Record<string, string>).webkitAppearance = 'none'
  searchWrap.appendChild(searchInput)

  const listContainer = createElement('div', 'max-h-[50dvh] overflow-y-auto p-1')

  let allModels: ModelEntry[] = []
  let currentProvider = ''
  let currentModel = ''
  let streaming = false
  const quotaByProvider = new Map<string, string>()

  const renderList = () => {
    listContainer.innerHTML = ''
    const query = searchInput.value.trim()
    const filtered = allModels.filter(
      (m) => !query || fuzzysearch(query.toLowerCase(), (m.provider + '/' + m.model).toLowerCase()),
    )

    if (filtered.length === 0) {
      const empty = createElement('div', 'px-3 py-4 text-center text-[13px] text-t3')
      empty.textContent = t('headerNoModels')
      listContainer.appendChild(empty)
      return
    }

    let lastProvider = ''
    for (const entry of filtered) {
      if (entry.provider !== lastProvider) {
        lastProvider = entry.provider
        // Group titles follow the sidebar's 11px label language: a title
        // that outsizes its rows inverts the title-small/content-big rule.
        const header = createElement('div', 'px-3 pt-2 pb-1 text-[11px] text-t3 font-medium')
        header.textContent = entry.provider
        listContainer.appendChild(header)
      }
      const isActive = entry.provider === currentProvider && entry.model === currentModel
      const item = createElement(
        'button',
        cx(
          'w-full flex items-center gap-2 px-3 py-2 rounded-lg text-left transition-colors',
          streaming ? 'pointer-events-none' : 'hover:bg-ink3/30',
        ),
      )
      const dot = createElement('span', cx('h-2 w-2 rounded-full shrink-0', isActive ? 'bg-blue' : 'bg-t3/30'))
      item.appendChild(dot)
      const span = createElement('span', cx('text-[13px]', isActive ? 'text-blue' : streaming ? 'text-t3' : 'text-t2'))
      span.textContent = entry.model
      item.appendChild(span)
      const qText = entry.quota ?? quotaByProvider.get(entry.provider)
      if (qText) {
        const q = createElement('span', 'text-[10px] text-t3 ml-auto')
        q.textContent = qText
        item.appendChild(q)
      }
      item.addEventListener('click', () => {
        currentProvider = entry.provider
        currentModel = entry.model
        combo.setLabel(entry.model)
        onSelect(entry.provider, entry.model)
        combo.close()
      })
      listContainer.appendChild(item)
    }
  }

  searchInput.addEventListener('input', renderList)

  // Caller-tracked open flag replaces host.isOpen(): ComboButtonHandle does
  // not leak host internals (locked decision 6). setQuota re-renders the
  // list only while the popup is open so freshly fetched quotas show up
  // without a close/reopen.
  let open = false
  let panelSetup = false
  const combo = createComboButton({
    label: '',
    className: 'text-[15px]',
    anchorTrigger: true,
    onOpen: (panel) => {
      if (!panelSetup) {
        panel.appendChild(searchWrap)
        panel.appendChild(listContainer)
        panelSetup = true
      }
      open = true
      searchInput.value = ''
      renderList()
      // No autofocus: focusing the search box pops the soft keyboard over
      // the popup on Android, hiding half the model list. Users tap the
      // box when they want to filter.
      onRequestQuota?.()
    },
    onClose: () => {
      open = false
      searchInput.value = ''
    },
  })

  const setModels = (models: ModelEntry[], curProvider: string, curModel: string) => {
    allModels = models
    currentProvider = curProvider
    currentModel = curModel
    if (curModel) combo.setLabel(curModel)
  }

  const setQuota = (provider: string, quota: string) => {
    quotaByProvider.set(provider, quota)
    if (open) renderList()
  }

  const setStreaming = (s: boolean) => {
    streaming = s
    if (open) renderList()
  }

  return {
    wrap: combo.wrap,
    setLabel: combo.setLabel,
    setModels,
    setQuota,
    setStreaming,
    // Esc layered close (chat.ts) needs the popovers' state; the
    // ComboButtonHandle itself does not leak isOpen (locked decision 6),
    // so the caller-tracked flag and combo.close pass through here.
    isOpen: () => open,
    close: () => combo.close(),
  }
}

function createEnginePicker(
  onSwitch: (engineID: string) => void,
  onNew: () => void,
  onRename?: (engineID: string, name: string) => void,
  onDelete?: (engineID: string) => void,
  onRequestEngines?: () => void,
): { wrap: HTMLElement; setEngines: (engines: EngineEntry[], activeID: string) => void; isOpen: () => boolean; close: () => void } {
  const listContainer = createElement('div', 'max-h-[50dvh] overflow-y-auto p-1')

  let allEngines: EngineEntry[] = []
  let activeID = ''
  // Delete mode is popover-scoped and off by default: trash affordances
  // only exist while it is on, so the resting picker shows zero ways to
  // delete an engine. Reset on close (not on re-render) so a snapshot
  // re-pull mid-mode keeps the mode without resurrecting armed state —
  // rows are rebuilt un-armed either way.
  let delMode = false
  // The engine whose row is showing the inline rename input, or null. The
  // input replaces the row's name span (prototype renameCurrent); its
  // finalizers (Enter / Esc / blur / popup close) all funnel through
  // renamingID — clearing it first makes every later finalizer a no-op,
  // which is both the double-submit guard and the close-cancels rule.
  let renamingID: string | null = null

  // Delete affordance appears on deletable rows only, and only while
  // delete mode is on: the main engine is the boot anchor and system
  // engines (dream) run daemon loops — neither can be removed. A span,
  // not a button: rows are <button> and nested buttons are invalid HTML.
  const appendTrash = (item: HTMLElement, entry: EngineEntry) => {
    const deletable = onDelete !== undefined && entry.id !== 'main' && !entry.system
    if (!deletable || !delMode) return
    const trash = createElement(
      'span',
      'ml-auto shrink-0 p-1.5 rounded-lg cursor-pointer text-t3 transition-colors hover:bg-ink3/50',
    )
    trash.dataset.engineDelete = entry.id
    trash.setAttribute('aria-pressed', 'false')
    trash.setAttribute('role', 'button')
    trash.setAttribute('aria-label', t('engineDelete'))
    trash.appendChild(renderIcon('trash', { size: 14 }))
    // Two-tap confirm via the shared twoStepConfirm helper (same idiom as
    // the provider-delete row): first tap arms (inline red — utilities
    // resolve by stylesheet order, inline always wins), a 5s timer
    // disarms, the second tap in the window executes. The disarm timer
    // may outlive its row (re-render removes the DOM); firing on a
    // detached node is a harmless no-op, so no timer bookkeeping is kept.
    // The click is stopped in its own listener so the row button (which
    // switches the active engine) never sees it — stopPropagation must
    // not live inside the shared helper's listener.
    trash.addEventListener('click', (ev) => ev.stopPropagation())
    twoStepConfirm(trash, {
      arm: () => {
        trash.setAttribute('aria-pressed', 'true')
        trash.style.color = 'var(--color-danger)'
      },
      disarm: () => {
        trash.setAttribute('aria-pressed', 'false')
        trash.style.color = ''
      },
      confirm: () => {
        onDelete(entry.id)
        // Collapse animation bridges the optimistic removal and the
        // server's engine_list push: concrete start height so CSS can
        // interpolate max-height down to zero.
        item.style.overflow = 'hidden'
        item.style.maxHeight = item.offsetHeight + 'px'
        void item.offsetHeight
        item.style.transition = 'max-height .32s ease, opacity .32s ease, padding .32s ease'
        item.style.maxHeight = '0px'
        item.style.opacity = '0'
        item.style.paddingTop = '0'
        item.style.paddingBottom = '0'
        setTimeout(() => item.remove(), 320)
      },
    })
    item.appendChild(trash)
  }

  const buildEngineRow = (entry: EngineEntry): HTMLElement => {
    const isActive = entry.id === activeID
    const item = createElement(
      'button',
      cx(
        'w-full flex items-center gap-2 px-3 py-2 rounded-lg text-left transition-colors',
        'hover:bg-ink3/30',
      ),
    )
    item.dataset.engineId = entry.id
    const dot = createElement('span', cx('h-2 w-2 rounded-full shrink-0', isActive ? 'bg-blue' : 'bg-t3/30'))
    item.appendChild(dot)
    // Single busy state, pulled on open: busy = breathing green (the
    // ruled status green #3fb950/#1a7f37 via engine-busy, not the app-wide
    // --color-green token); it outranks the active blue because a busy
    // engine is the more urgent signal in the picker. Idle keeps current
    // colors — sub-second streaming/tool alternation was visual noise.
    let nameCls = isActive ? 'text-blue' : 'text-t2'
    if (entry.busy) nameCls = 'text-engine-busy breathe'
    const nameSpan = createElement('span', cx('text-[13px]', nameCls))
    nameSpan.textContent = entry.name || entry.id
    item.appendChild(nameSpan)
    const modelSpan = createElement('span', 'text-[12px] text-t3 ml-2')
    modelSpan.textContent = entry.model
    item.appendChild(modelSpan)
    appendTrash(item, entry)
    if (isActive) {
      item.addEventListener('click', () => combo.close())
    } else {
      item.addEventListener('click', () => {
        onSwitch(entry.id)
        combo.close()
      })
    }
    return item
  }

  const buildRenameRow = (entry: EngineEntry): HTMLElement => {
    const isActive = entry.id === activeID
    // Editing row is a div: it hosts the rename <input>, and
    // interactive content may not nest inside the row <button>.
    const item = createElement(
      'div',
      cx(
        'w-full flex items-center gap-2 px-3 py-2 rounded-lg text-left transition-colors',
        'hover:bg-ink3/30',
      ),
    )
    item.dataset.engineId = entry.id
    const dot = createElement('span', cx('h-2 w-2 rounded-full shrink-0', isActive ? 'bg-blue' : 'bg-t3/30'))
    item.appendChild(dot)
    const input = createNode('input', {
      className:
        'text-[13px] bg-ink3/60 border border-hairline rounded-md px-1.5 py-0.5 text-t1 outline-none',
      props: { value: entry.name || entry.id, spellcheck: false },
      attrs: { 'data-engine-rename': entry.id, 'aria-label': t('headerRenameEngine') },
      style: { width: '120px' },
    })
    // One-shot finalizer: the first of Enter/Esc/blur/close wins; the
    // rest (e.g. the blur trailing an Enter) see renamingID already
    // null and no-op. Empty-after-trim is a cancel, not a send.
    const finishRename = (submit: boolean) => {
      if (renamingID !== entry.id) return
      renamingID = null
      const v = input.value.trim()
      // Swap only this row, not the whole list: mousedown on a sibling
      // row blurs this input first, and a whole-list rebuild would yank
      // the very node that pending click is pressing (sidebar replaceWith
      // precedent). The name stays un-optimistic — the receipt's
      // engine_list lands it.
      item.replaceWith(buildEngineRow(entry))
      if (submit && v) onRename?.(entry.id, v)
    }
    input.addEventListener('keydown', (ev) => {
      // IME guard (sidebar rename precedent): the Enter/Escape that
      // confirm a composition candidate belong to the IME, not the
      // dialog — finalizing here would submit the half-composed name.
      if (isImeKeyEvent(ev)) return
      if (ev.key === 'Enter') {
        ev.preventDefault()
        finishRename(true)
      } else if (ev.key === 'Escape') {
        // The rename edit is its own topmost layer: cancel it and KEEP the
        // picker panel (delMode included) — the unified Esc layered-close
        // listener in chat.ts sits further up this event's bubble path.
        ev.stopPropagation()
        finishRename(false)
      }
    })
    input.addEventListener('blur', () => finishRename(true))
    item.appendChild(input)
    const modelSpan = createElement('span', 'text-[12px] text-t3 ml-2')
    modelSpan.textContent = entry.model
    item.appendChild(modelSpan)
    appendTrash(item, entry)
    return item
  }

  // Footer toolbar (left cluster): ＋ − ✏️ left-aligned under the list's
  // left baseline — the tools read as actions on the list above. Icon-only,
  // no borders, hover wash only. Each tool renders only when the host wires it.
  const appendFooter = () => {
    // size:'sm' 28px boxes (hover area back to the pre-M19 footprint — the
    // M19 36px hit compensation made the hover wash read oversized) with
    // the original hairline gap between the glyphs.
    const footer = createElement('div', 'flex items-center gap-0.5 border-t border-hairline mt-1 px-1 pt-1')
    const newBtn = createIconButton({
      icon: 'plus',
      label: t('headerNewEngine'),
      labelKey: 'headerNewEngine',
      variant: 'ghost',
      size: 'sm',
      iconSize: 16,
      className: 'rounded-lg hover:bg-ink3/50',
      onClick: () => {
        onNew()
        combo.close()
      },
    })
    footer.appendChild(newBtn)
    if (onDelete !== undefined) {
      const delToggle = createIconButton({
        icon: 'minus',
        label: t('headerDeleteEngines'),
        labelKey: 'headerDeleteEngines',
        variant: 'ghost',
        size: 'sm',
        iconSize: 16,
        className: 'rounded-lg hover:bg-ink3/50',
        onClick: () => {
          delMode = !delMode
          renderList()
        },
      })
      delToggle.setAttribute('aria-pressed', String(delMode))
      if (delMode) {
        // Inline always wins the cascade (same trick as the armed trash):
        // red + light wash mark the mode-active toggle.
        delToggle.style.color = 'var(--color-danger)'
        delToggle.style.backgroundColor = 'var(--color-ink3)'
      }
      footer.appendChild(delToggle)
    }
    if (onRename !== undefined) {
      const renameBtn = createIconButton({
        icon: 'pencil',
        label: t('headerRenameEngine'),
        labelKey: 'headerRenameEngine',
        variant: 'ghost',
        size: 'sm',
        // 14 vs the siblings' 16 is optical, not nominal: the pencil glyph
        // fills its whole 24×24 viewBox (coords 2..22) while +/− span 5..19,
        // so equal sizes render the pencil visibly larger.
        iconSize: 14,
        className: 'rounded-lg hover:bg-ink3/50',
        onClick: () => {
          // No-op while already editing (prototype renameCurrent) — the
          // second pencil tap must not reset the user's half-typed text.
          if (!activeID || renamingID === activeID) return
          renamingID = activeID
          renderList()
        },
      })
      footer.appendChild(renameBtn)
    }
    listContainer.appendChild(footer)
  }

  const renderList = () => {
    // A re-render while an edit is armed (engine_list push) must not
    // rebuild the live edit row: rebuilding clobbers the half-typed name
    // back to entry.name, and detaching the focused input would fire the
    // blur finalizer in browsers that run focus fixup on removed nodes.
    // The row therefore stays connected the whole time and is merely
    // re-positioned. When the edited engine vanished from the fresh
    // list, the edit is dropped AND disarmed — a detached input's late
    // blur must not rename a dead engine.
    const rid = renamingID
    let liveEditRow: HTMLElement | null = null
    if (rid !== null) {
      if (allEngines.some((e) => e.id === rid)) {
        for (const el of listContainer.children) {
          if (
            el instanceof HTMLElement &&
            el.dataset.engineId === rid &&
            el.querySelector('[data-engine-rename]') !== null
          ) {
            liveEditRow = el
            break
          }
        }
      } else {
        renamingID = null
      }
    }
    if (liveEditRow !== null && rid !== null) {
      for (const el of [...listContainer.children]) {
        if (el !== liveEditRow) el.remove()
      }
      const renamedIdx = allEngines.findIndex((e) => e.id === rid)
      for (let i = 0; i < allEngines.length; i++) {
        const entry = allEngines[i]
        if (entry.id === rid) continue
        const row = buildEngineRow(entry)
        if (i < renamedIdx) listContainer.insertBefore(row, liveEditRow)
        else listContainer.appendChild(row)
      }
      appendFooter()
      return
    }
    listContainer.innerHTML = ''
    for (const entry of allEngines) {
      const item = entry.id === renamingID ? buildRenameRow(entry) : buildEngineRow(entry)
      listContainer.appendChild(item)
      // Focus only after the row is in the document: focus() on a detached
      // node is a no-op. The panel is attached whenever the popover is open
      // (the host appends it before onOpen runs), so this lands on the very
      // render that arms the edit.
      if (entry.id === renamingID) {
        const input = item.querySelector('[data-engine-rename]') as HTMLInputElement
        input.focus()
        input.select()
      }
    }
    appendFooter()
  }

  let panelSetup = false
  // Caller-tracked open flag (same shape as the model picker): setEngines
  // re-renders the list only while the popup is open, so a fresh pull's
  // frame (picker open, action receipts) updates the visible rows without a
  // close/reopen.
  let open = false
  const combo = createComboButton({
    label: '',
    className: 'text-[15px]',
    anchorTrigger: true,
    onOpen: (panel) => {
      if (!panelSetup) {
        panel.dataset.testid = 'engine-picker-panel'
        panel.appendChild(listContainer)
        panelSetup = true
      }
      open = true
      // Pull model: the list shown is whatever the answer frame carries,
      // with busy computed server-side at this moment.
      onRequestEngines?.()
      renderList()
    },
    onClose: () => {
      open = false
      delMode = false
      // Close cancels a half-typed rename: clearing renamingID makes the
      // input's blur finalizer (browsers fire one when the panel hides) a
      // no-op, so nothing half-done is submitted.
      renamingID = null
    },
  })

  const setEngines = (engines: EngineEntry[], active: string) => {
    allEngines = engines
    activeID = active
    const cur = engines.find((e) => e.id === active)
    if (cur) combo.setLabel(cur.name || cur.id)
    if (open) renderList()
  }

  // isOpen/close: the Esc layered close in chat.ts (model picker mirror).
  return { wrap: combo.wrap, setEngines, isOpen: () => open, close: () => combo.close() }
}

const ANSI_TO_CSS: Record<string, string> = {
  '12': 'var(--color-blue)',
  '39': '#38BDF8',
  '33': '#22D3EE',
  '51': '#06B6D4',
  '201': 'var(--color-violet)',
  '220': 'var(--color-amber)',
  '45': '#14B8A6',
  '46': 'var(--color-green)',
  '22': '#15803D',
  '93': 'var(--color-violet)',
  '255': 'var(--color-t1)',
  '240': 'var(--color-t3)',
  '160': 'var(--color-red)',
}
function ansiToCss(code: string): string {
  // Subagents category ships a literal hex; pass hexes through so the server
  // can pick palette-external colors without a client-side table entry.
  if (code.startsWith('#')) return code
  return ANSI_TO_CSS[code] ?? 'var(--color-t3)'
}

function createSection(title: string): HTMLDivElement {
  const sec = createElement('div', 'pt-2 pb-1 px-4')
  const h = createNode('div', {
    className: 'mono text-[11px] text-t3 uppercase tracking-wider',
    text: title,
  })
  sec.appendChild(h)
  return sec
}

function createDetailRow(name: string, tokens: number): HTMLDivElement {
  const row = createElement('div', 'flex items-center justify-between px-4 py-1')
  const n = createElement('span', 'text-[13px] text-t2 truncate')
  n.textContent = name
  row.appendChild(n)
  const t = createElement('span', 'mono text-[12px] text-t3 ml-2 shrink-0')
  t.textContent = formatTokenCount(tokens)
  row.appendChild(t)
  return row
}

// Server category ids are stable semantic keys; the English name is only a
// fallback, so the rendering locale never depends on server-side wording.
const CATEGORY_I18N: Record<string, StaticKey> = {
  system_prompt: 'ctxCatSystemPrompt',
  base_prompt: 'ctxCatBasePrompt',
  memory_files: 'ctxCatMemoryFiles',
  system_tools: 'ctxCatSystemTools',
  subagents: 'ctxCatSubagents',
  mcp_tools: 'ctxCatMcpTools',
  messages: 'ctxCatMessages',
  free_space: 'ctxCatFreeSpace',
  autocompact_buffer: 'ctxCatAutocompactBuffer',
}

// Shared by category rows and system-prompt sub-rows: the server id is the
// stable semantic key, the English name only a fallback.
function idLabel(id: string | undefined, name: string): string {
  // A server older than this client sends no id, and a newer one may send an
  // id this build predates — both render the raw name rather than a missing
  // dictionary key.
  const key = id !== undefined ? CATEGORY_I18N[id] : undefined
  return key !== undefined ? t(key) : name
}

function categoryLabel(cat: ContextCategoryData): string {
  return idLabel(cat.id, cat.name)
}

// Segment-row labels inside an expanded category: the section id is the
// stable semantic key (system tool names are their own ids and fall through
// to the raw name).
const SEGMENT_I18N: Record<string, StaticKey> = {
  base: 'ctxCatBasePrompt',
  soul: 'ctxSegSoul',
  runtime: 'ctxSegRuntime',
  skills: 'ctxSegSkills',
  voice: 'ctxSegVoice',
  other: 'ctxSegOther',
  instructions: 'ctxSegMemoryInstructions',
  index: 'ctxSegMemoryIndex',
}

// Source badges: file-backed sections show the literal file name; semantic
// sources go through i18n.
const SOURCE_FILE_BADGE: Record<string, string> = {
  system_md: 'SYSTEM.md',
  soul_md: 'SOUL.md',
  memory_md: 'MEMORY.md',
}
function sourceBadge(source: string | undefined): string | null {
  if (!source) return null
  return SOURCE_FILE_BADGE[source] ?? null
}

// Sidebar artifact-tree chevron recipe, shared by category and segment rows.
const CHEV_ICON = 'shrink-0 text-t3 transition-transform duration-200'
// 14px placeholder keeping plain rows' dots aligned with chevron rows.
const ALIGN_PAD = 'w-3.5 shrink-0'

function renderBreakdownContent(panel: HTMLDivElement, data: ContextBreakdownData, onCompact?: () => void, streaming?: boolean) {
  panel.innerHTML = ''

  // The popup panel is itself the scroll container, so the header must stick —
  // otherwise the compact action scrolls out of reach exactly when the
  // breakdown is long enough to need scrolling.
  const head = createElement('div', 'sticky top-0 z-10 card-bg')
  const titleRow = createElement('div', 'flex items-center justify-between gap-3 px-4 pt-3')
  const title = createNode('div', {
    className: 'text-[14px] font-semibold text-t1',
    text: t('ctxTitle'),
  })
  titleRow.appendChild(title)
  const total = createElement('div', 'mono text-[12px] text-t3 px-4 pt-0.5')
  total.textContent =
    formatTokenCount(data.totalTokens) + ' / ' + formatTokenCount(data.contextWindow) +
    ' (' + data.percentage.toFixed(1) + '%)'
  if (onCompact) {
    // Same thresholds as the header meter (setBreakdown below): the signal and
    // the action change colour together, so a grey button never sits next to a
    // red percentage.
    const tone = streaming
      ? 'text-t3 border-t3/60'
      : data.percentage >= 90
        ? 'text-danger border-danger/60 hover:bg-danger/10'
        : data.percentage >= 80
          ? 'text-amber border-amber/60 hover:bg-amber/10'
          : 'text-blue border-blue/60 hover:bg-blue/10'
    const compactBtn = createTextButton({
      text: t('ctxCompact'),
      variant: 'link',
      className: 'text-[13px] shrink-0 rounded-md border px-2 py-px ' + tone +
        (streaming ? ' pointer-events-none' : ''),
    })
    compactBtn.dataset.testid = 'compact-btn'
    compactBtn.addEventListener('click', onCompact)
    titleRow.appendChild(compactBtn)
  }
  head.appendChild(titleRow)
  head.appendChild(total)
  panel.appendChild(head)

  const barWrap = createElement('div', 'px-4 pt-1.5 pb-2.5')
  const bar = createElement('div', 'flex h-2 rounded-full overflow-hidden bg-ink3/50')
  bar.dataset.testid = 'context-bar'
  for (const cat of data.categories) {
    if (cat.tokens === 0) continue
    const seg = createElement('div')
    seg.style.width = cat.percentage + '%'
    seg.style.backgroundColor = ansiToCss(cat.color)
    seg.dataset.testid = 'context-segment'
    seg.dataset.name = cat.name
    bar.appendChild(seg)
  }
  barWrap.appendChild(bar)
  head.appendChild(barWrap)

  // Accordion open-state is render-local: every data refresh rebuilds the
  // panel, so persisted open-state would not survive it (same contract as
  // the sidebar artifact tree). Bodies are pre-rendered (textContent written
  // once) and toggled purely via the hidden class.
  let openCat: { segs: HTMLElement; chev: Element } | null = null
  let openSeg: { body: HTMLElement; chev: Element } | null = null
  let openItem: { body: HTMLElement; chev: Element } | null = null
  const collapseCat = () => {
    if (!openCat) return
    openCat.segs.classList.add('hidden')
    openCat.chev.classList.remove('rotate-90')
    openCat = null
  }
  const collapseItem = () => {
    if (!openItem) return
    openItem.body.classList.add('hidden')
    openItem.chev.classList.remove('rotate-90')
    openItem = null
  }
  const collapseSeg = () => {
    if (!openSeg) return
    openSeg.body.classList.add('hidden')
    openSeg.chev.classList.remove('rotate-90')
    openSeg = null
    // Item bodies only exist inside a group's list; the group closing (or
    // being swapped for another segment) hides them, so their tracker must
    // reset too or a reopen would resurrect a stale open body.
    collapseItem()
  }

  // Sections behind a category row; undefined degrades the row to plain.
  const sectionsFor = (cat: ContextCategoryData): PromptSectionData[] | undefined => {
    if (cat.id === 'system_prompt' && data.systemPromptSections?.length) return data.systemPromptSections
    if (cat.id === 'memory_files' && data.memorySections?.length) return data.memorySections
    if (cat.id === 'system_tools' && data.systemTools.length > 0) {
      return data.systemTools.map((tool) => ({ id: tool.name, text: tool.text, tokens: tool.tokens }))
    }
    if (cat.id === 'subagents' && data.agents.length > 0) {
      return data.agents.map((a) => ({ id: a.agentType, text: a.line, tokens: a.tokens }))
    }
    return undefined
  }

  const listWrap = createElement('div', 'pb-1')
  for (const cat of data.categories) {
    const sections = sectionsFor(cat)
    const wrap = createElement('div')
    const row = createElement('div', 'flex items-center gap-2 px-4 py-1')
    if (sections) {
      row.classList.add('cursor-pointer', 'select-none')
      const chev = renderIcon('chevron-right', { size: 14, className: CHEV_ICON })
      row.appendChild(chev)
    } else {
      row.appendChild(createElement('span', ALIGN_PAD))
    }
    row.dataset.testid = 'ctx-category'
    if (cat.id !== undefined) row.dataset.cat = cat.id
    const dot = createElement('span', 'h-2 w-2 rounded-full shrink-0')
    dot.style.backgroundColor = ansiToCss(cat.color)
    row.appendChild(dot)
    const name = createElement('span', 'text-[13px] text-t2 flex-1 truncate')
    name.textContent = categoryLabel(cat)
    row.appendChild(name)
    const tok = createElement('span', 'mono text-[12px] text-t3')
    tok.textContent = formatTokenCount(cat.tokens)
    row.appendChild(tok)
    const pct = createElement('span', 'text-[11px] text-t3 w-10 text-right')
    pct.textContent = cat.percentage.toFixed(1) + '%'
    row.appendChild(pct)
    wrap.appendChild(row)

    if (sections) {
      const chev = row.children[0]
      const segs = createElement('div', 'hidden')
      segs.dataset.testid = 'ctx-cat-segments'
      segs.dataset.cat = cat.id ?? ''
      for (const seg of sections) {
        const segWrap = createElement('div')
        // A section with children is a group (the skills listing): its row
        // opens the child list instead of a text body. Children only ride on
        // newer servers; without them the plain-text recipe below holds.
        const kids = seg.children
        const isGroup = !!kids && kids.length > 0
        const hasBody = !isGroup && !!seg.text
        const segRow = createElement(
          'div',
          'flex items-center gap-2 px-6 py-1 rounded-lg' + (hasBody || isGroup ? ' cursor-pointer hover:bg-ink3/30 select-none' : ''),
        )
        segRow.dataset.testid = 'ctx-segment-row'
        segRow.dataset.seg = seg.id
        let segChev: Element | null = null
        if (hasBody || isGroup) {
          segChev = renderIcon('chevron-right', { size: 14, className: CHEV_ICON })
          segRow.appendChild(segChev)
        } else {
          segRow.appendChild(createElement('span', ALIGN_PAD))
        }
        const segName = createElement('span', 'text-[13px] text-t2 flex-1 truncate')
        const segKey = SEGMENT_I18N[seg.id]
        segName.textContent = segKey !== undefined ? t(segKey) : seg.id
        segRow.appendChild(segName)
        const badge = sourceBadge(seg.source)
        if (badge !== null) {
          const b = createElement('span', 'text-[10px] text-t3 border border-hairline rounded px-1 shrink-0')
          b.textContent = badge
          segRow.appendChild(b)
        }
        const segTok = createElement('span', 'mono text-[12px] text-t3')
        segTok.textContent = formatTokenCount(seg.tokens)
        segRow.appendChild(segTok)
        segWrap.appendChild(segRow)
        if (isGroup) {
          // Per-skill rows: the segment-row recipe one indent level deeper.
          const kidsBox = createElement('div', 'hidden')
          kidsBox.dataset.testid = 'ctx-item-list'
          kidsBox.dataset.seg = seg.id
          for (const kid of kids!) {
            const kidWrap = createElement('div')
            const kidRow = createElement(
              'div',
              'flex items-center gap-2 px-8 py-1 rounded-lg cursor-pointer hover:bg-ink3/30 select-none',
            )
            kidRow.dataset.testid = 'ctx-item-row'
            kidRow.dataset.seg = kid.id
            const kidChev = renderIcon('chevron-right', { size: 14, className: CHEV_ICON })
            kidRow.appendChild(kidChev)
            const kidName = createElement('span', 'text-[13px] text-t2 flex-1 truncate')
            kidName.textContent = kid.id
            kidRow.appendChild(kidName)
            const kidTok = createElement('span', 'mono text-[12px] text-t3')
            kidTok.textContent = formatTokenCount(kid.tokens)
            kidRow.appendChild(kidTok)
            kidWrap.appendChild(kidRow)
            const kidBody = createElement(
              'div',
              'hidden mx-8 my-1 max-h-[40dvh] overflow-y-auto rounded-md bg-ink3/30 px-3 py-2 mono text-[11px] text-t3 whitespace-pre-wrap break-words',
            )
            kidBody.dataset.testid = 'ctx-item-body'
            kidBody.dataset.seg = kid.id
            // Raw prompt text — textContent only, never innerHTML.
            kidBody.textContent = kid.text!
            kidWrap.appendChild(kidBody)
            kidRow.addEventListener('click', () => {
              if (openItem && openItem.body === kidBody) {
                collapseItem()
                return
              }
              collapseItem()
              kidBody.classList.remove('hidden')
              kidChev.classList.add('rotate-90')
              openItem = { body: kidBody, chev: kidChev }
            })
            kidsBox.appendChild(kidWrap)
          }
          segWrap.appendChild(kidsBox)
          const chevRef = segChev!
          segRow.addEventListener('click', () => {
            if (openSeg && openSeg.body === kidsBox) {
              collapseSeg()
              return
            }
            collapseSeg()
            kidsBox.classList.remove('hidden')
            chevRef.classList.add('rotate-90')
            openSeg = { body: kidsBox, chev: chevRef }
          })
        } else if (hasBody) {
          const body = createElement(
            'div',
            'hidden mx-6 my-1 max-h-[40dvh] overflow-y-auto rounded-md bg-ink3/30 px-3 py-2 mono text-[11px] text-t3 whitespace-pre-wrap break-words',
          )
          body.dataset.testid = 'ctx-segment-body'
          body.dataset.seg = seg.id
          // Raw prompt text — textContent only, never innerHTML.
          body.textContent = seg.text!
          segWrap.appendChild(body)
          const chevRef = segChev!
          // Segment rows sit in the segs container, a sibling of catRow —
          // clicks bubble to wrap, never through catRow's listener.
          segRow.addEventListener('click', () => {
            if (openSeg && openSeg.body === body) {
              collapseSeg()
              return
            }
            collapseSeg()
            body.classList.remove('hidden')
            chevRef.classList.add('rotate-90')
            openSeg = { body, chev: chevRef }
          })
        }
        segs.appendChild(segWrap)
      }
      wrap.appendChild(segs)
      row.addEventListener('click', () => {
        if (openCat && openCat.segs === segs) {
          collapseCat()
          collapseSeg()
          return
        }
        collapseCat()
        collapseSeg()
        segs.classList.remove('hidden')
        chev.classList.add('rotate-90')
        openCat = { segs, chev }
      })
    }
    listWrap.appendChild(wrap)
  }
  panel.appendChild(listWrap)

  if (data.messageBreakdown) {
    const mb = data.messageBreakdown
    const sec = createSection(t('ctxMsgBreakdown'))
    panel.appendChild(sec)
    panel.appendChild(createDetailRow(t('ctxToolCalls'), mb.toolCallTokens))
    panel.appendChild(createDetailRow(t('ctxToolResults'), mb.toolResultTokens))
    panel.appendChild(createDetailRow(t('ctxAttachments'), mb.attachmentTokens))
    panel.appendChild(createDetailRow(t('ctxAssistantText'), mb.assistantTextTokens))
    panel.appendChild(createDetailRow(t('ctxUserText'), mb.userTextTokens))
    if (mb.toolCallsByType.length > 0) {
      const subSec = createSection(t('ctxTopTools'))
      panel.appendChild(subSec)
      for (const tc of mb.toolCallsByType) {
        panel.appendChild(createDetailRow(tc.name, tc.callTokens + tc.resultTokens))
      }
    }
  }

  // The systemTools detail section is retired: the system_tools category
  // accordion (one segment per tool, full request text) replaces it.

  if (data.mcpToolsLoaded.length > 0) {
    const sec = createSection(t('ctxMcpLoaded'))
    panel.appendChild(sec)
    for (const t of data.mcpToolsLoaded) {
      panel.appendChild(createDetailRow(t.name + ' (' + t.serverName + ')', t.tokens))
    }
  }

  if (data.mcpToolsDeferred.length > 0) {
    const sec = createSection(t('ctxMcpDeferred'))
    panel.appendChild(sec)
    for (const t of data.mcpToolsDeferred) {
      const row = createElement('div', 'flex items-center justify-between px-4 py-1')
      const n = createElement('span', 'text-[13px] text-t2 truncate')
      n.textContent = t.name + ' (' + t.serverName + ')'
      row.appendChild(n)
      panel.appendChild(row)
    }
  }

  // The agents/skills flat sections are retired: subagents render as the
  // subagents category's accordion (one segment per agent, its prompt line
  // as body), skills as the system-prompt listing's group with per-skill
  // children.
}

function createContextPopover(onRequest: () => void, onCompact?: () => void): {
  trigger: HTMLButtonElement
  setBreakdown: (data: ContextBreakdownData | null) => void
  hide: () => void
  isOpen: () => boolean
  setStreaming: (streaming: boolean) => void
} {
  // contextPopover keeps its own 3-state click handler (close-if-open /
  // show-loading / show-panel) instead of going through createComboButton —
  // the popover may need to display a Loading placeholder before the
  // breakdown data arrives, which createPopupHost's open/close model does
  // not express. link variant gives us text-t2/hover:text-t1; the className
  // option layers on mono / text-[14px] / cursor-pointer / hidden.
  const trigger = createTextButton({
    text: '',
    variant: 'link',
    className: 'text-[15px] cursor-pointer hidden',
  })
  trigger.dataset.testid = 'context-trigger'

  const panel = createPopupPanel({ className: 'max-h-[60dvh] overflow-y-auto max-w-md' })

  let breakdown: ContextBreakdownData | null = null
  let dataReceived = false
  let open = false
  let streaming = false

  const outsideClick = createOutsideClick(trigger, panel, () => {
    open = false
    panel.classList.add('hidden')
    clearPopupPlacement(panel)
  })

  const showPanel = () => {
    open = true
    if (!panel.parentElement) document.body.appendChild(panel)
    panel.classList.remove('hidden')
    placePopupAtTrigger(panel, trigger)
    panel.innerHTML = ''
    if (breakdown) {
      renderBreakdownContent(panel, breakdown, onCompact, streaming)
    } else {
      panel.appendChild(createNode('div', {
        className: 'px-4 py-6 text-center text-[13px] text-t3',
        text: t('ctxEmpty'),
      }))
    }
  }

  const showLoading = () => {
    open = true
    if (!panel.parentElement) document.body.appendChild(panel)
    panel.classList.remove('hidden')
    placePopupAtTrigger(panel, trigger)
    panel.innerHTML = ''
    panel.appendChild(createNode('div', {
      className: 'px-4 py-6 text-center text-[13px] text-t3',
      text: t('ctxLoading'),
    }))
  }

  const closePanel = () => {
    open = false
    panel.classList.add('hidden')
    clearPopupPlacement(panel)
    outsideClick.remove()
  }

  trigger.addEventListener('click', () => {
    onRequest()
    if (open) {
      closePanel()
      return
    }
    if (dataReceived) {
      showPanel()
    } else {
      showLoading()
    }
    outsideClick.add()
  })

  const setBreakdown = (data: ContextBreakdownData | null) => {
    breakdown = data
    dataReceived = true
    if (open) {
      if (data) {
        renderBreakdownContent(panel, data, onCompact, streaming)
      } else {
        panel.innerHTML = ''
        panel.appendChild(createNode('div', {
          className: 'px-4 py-6 text-center text-[13px] text-t3',
          text: t('ctxEmpty'),
        }))
      }
    }
  }

  const setStreaming = (s: boolean) => {
    streaming = s
    if (open && breakdown) {
      renderBreakdownContent(panel, breakdown, onCompact, streaming)
    }
  }

  return { trigger, setBreakdown, hide: closePanel, isOpen: () => open, setStreaming }
}

export function createHeader(opts: {
  onModelSelect: (provider: string, model: string) => void
  onEngineSwitch: (engineID: string) => void
  onEngineNew: () => void
  onEngineRename?: (engineID: string, name: string) => void
  onEngineDelete?: (engineID: string) => void
  onEngineListRequest?: () => void
  onContextRequest?: () => void
  onContextCompact?: () => void
  onRequestQuota?: () => void
}): HeaderHandles {
  const root = createElement('header', 'sticky top-0 z-30 card-bg')
  root.style.paddingTop = 'env(safe-area-inset-top)'

  // header-col is the stable hook the desktop shell CSS widens with the chat
  // column (index.css); without the shell the max-w-2xl utility stays
  // the phone cap.
  const inner = createElement('div', 'header-col flex items-center gap-2 px-4 h-11 max-w-2xl mx-auto')

  const hamburgerHandler = { fn: () => {} }
  // size=sm (w-7 h-7) widens the click target from the menu SVG's intrinsic
  // 18×18 to 28×28 — friendlier on touch screens. rounded-full adds no
  // visible effect because the variant carries no background color.
  const hamburgerWrap = createIconButton({
    icon: 'menu',
    label: t('headerMenu'),
    labelKey: 'headerMenu',
    variant: 'ghost',
    size: 'auto',
    iconSize: 18,
    // p-2 -m-2: touch target 18→34px, visual footprint unchanged.
    className: 'p-2 -m-2',
    onClick: () => hamburgerHandler.fn(),
  })

  // GBot wordmark — brand only. The hidden debug log panel that used to
  // open on double-tap moved into the settings page's logs card (wui tab),
  // which reads the same ring buffer via log.ts.
  const gbotWrap = createTextButton({
    text: '',
    variant: 'link',
    className: 'group flex items-center p-2 -m-2',
  })
  const wordmark = createElement(
    'span',
    'text-[15px] font-semibold tracking-tight text-t3 transition-colors group-hover:text-blue',
  )
  gbotWrap.appendChild(wordmark)
  gbotWrap.dataset.testid = 'gbot-wordmark'

  // Local/remote target switch. The store hides where endpoints live: the
  // Android shell (GBotNative → Kotlin prefs, state injected through
  // window.__gbotApplyTarget after every page load) or a browser (this
  // origin's localStorage, navigation by location.assign and a
  // #from= return path). The wordmark is the brand at home and the current
  // target elsewhere; a click rebuilds the popup from the store so freshly
  // saved endpoints appear without a reload.
  const store = createTargetStore()
  const renderTargetWordmark = () => {
    wordmark.textContent = store.wordmark()
  }
  renderTargetWordmark()
  if (store.backend === 'bridge') {
    // Only the Kotlin shell injects state; a web page derives it from location.
    Object.assign(window, {
      __gbotApplyTarget: (payloadJson: string) => {
        store.applyTarget(payloadJson)
        renderTargetWordmark()
      },
    })
  }

  const targetPanel = createPopupPanel({ className: 'min-w-[220px]' })
  targetPanel.dataset.testid = 'target-picker-panel'

  // Row recipe mirrors the model rows above: a dot marks the active
  // entry — no bold, no check glyph.
  const targetRow = (testid: string, label: string, active: boolean, name?: string, addr?: string) => {
    const item = createElement(
      'button',
      cx(
        'w-full flex items-center gap-2 px-3 py-2 rounded-lg text-left transition-colors hover:bg-ink3/30',
      ),
    )
    item.dataset.testid = testid
    if (name !== undefined) item.dataset.targetName = name
    const dot = createElement('span', cx('h-2 w-2 rounded-full shrink-0', active ? 'bg-blue' : 'bg-t3/30'))
    item.appendChild(dot)
    const span = createElement('span', cx('text-[13px] truncate', active ? 'text-blue' : 'text-t2'))
    span.textContent = label
    item.appendChild(span)
    // Remote rows echo their address (same info the settings cards show);
    // the local row is this device — nothing to echo, except on a remote page
    // where it carries the home address the click returns to.
    if (addr) {
      const addrSpan = createElement('span', 'ml-2 text-[10px] text-t3 font-mono shrink-0 whitespace-nowrap')
      addrSpan.textContent = addr
      item.appendChild(addrSpan)
    }
    return item
  }

  const targetMenu = createPopupHost({ trigger: gbotWrap, panel: targetPanel, anchorTrigger: true })
  const renderTargetRows = (): number => {
    targetPanel.innerHTML = ''
    const model = store.picker()
    if (model.local) {
      const localRow = targetRow('target-local', t('targetLocal'), model.local.active)
      localRow.addEventListener('click', () => {
        store.switchTo('local')
        targetMenu.close()
      })
      targetPanel.appendChild(localRow)
    }
    for (const { entry, active } of model.remotes) {
      const r = targetRow('target-entry', entry.name, active, entry.name, `${entry.host}:${entry.port}`)
      r.addEventListener('click', () => {
        store.switchTo(entry.name)
        targetMenu.close()
      })
      targetPanel.appendChild(r)
    }
    return (model.local ? 1 : 0) + model.remotes.length
  }
  gbotWrap.addEventListener('click', () => {
    // A close click must not reach the bridge: master read getRemoteTargets
    // in onOpen alone, and the Kotlin side is pinned to zero bridge change.
    if (targetMenu.isOpen()) {
      targetMenu.close()
      return
    }
    if (renderTargetRows() === 0) return
    targetMenu.toggle()
  })

  const modelPicker = createModelPicker(opts.onModelSelect, opts.onRequestQuota)
  const enginePicker = createEnginePicker(opts.onEngineSwitch, opts.onEngineNew, opts.onEngineRename, opts.onEngineDelete, opts.onEngineListRequest)
  // Same touch-target trick for the picker combos (text is small).
  for (const w of [enginePicker.wrap, modelPicker.wrap]) {
    w.style.padding = '8px'
    w.style.margin = '-8px'
  }

  const sep = () => {
    const s = createNode('span', {
      className: 'text-t3 text-[15px]',
      text: '\u203a',
    })
    return s
  }

  const breadcrumb = createNode('div', {
    className: 'flex items-center gap-1.5',
    style: { lineHeight: '14px' },
  })
  breadcrumb.appendChild(enginePicker.wrap)
  breadcrumb.appendChild(sep())
  breadcrumb.appendChild(modelPicker.wrap)

  inner.appendChild(hamburgerWrap)
  inner.appendChild(gbotWrap)
  inner.appendChild(breadcrumb)

  const spacer = createElement('div', 'flex-1')
  inner.appendChild(spacer)

  const ctxPopover = createContextPopover(
    () => opts.onContextRequest?.(),
    opts.onContextCompact,
  )
  // Same touch-target trick via inline style: the recipe's px-0 py-0 would
  // fight utility classes, but inline style always wins the cascade.
  ctxPopover.trigger.style.padding = '8px'
  ctxPopover.trigger.style.margin = '-8px'
  inner.appendChild(ctxPopover.trigger)

  root.appendChild(inner)

  const setStatus = (connected: boolean) => {
    wordmark.className =
      'text-[15px] font-semibold tracking-tight transition-colors group-hover:text-blue ' +
      (connected ? 'text-blue pulse' : 'text-t3')
  }

  const setModel = (model: string) => {
    if (model) modelPicker.setLabel(model)
  }

  const onHamburgerClick = (handler: () => void) => {
    hamburgerHandler.fn = handler
  }

  const setModels = (models: { provider: string; model: string }[], curProvider: string, curModel: string) => {
    modelPicker.setModels(models, curProvider, curModel)
  }

  const setEngines = (engines: EngineEntry[], activeID: string) => {
    enginePicker.setEngines(engines, activeID)
  }

  const setContext = (used: number, total: number) => {
    if (total <= 0) {
      ctxPopover.trigger.classList.add('hidden')
      return
    }
    ctxPopover.trigger.classList.remove('hidden')
    const pct = used * 100 / total
    // Toggle color classes in-place instead of replacing className wholesale
    // — the trigger was created via createTextButton which composes the
    // link variant + compoundVariants (px-0 py-0), and a full replace would
    // drop the padding reset and inflate the trigger.
    ctxPopover.trigger.classList.remove('text-t2', 'text-danger', 'text-amber')
    let color = 'text-t2'
    if (pct >= 90) color = 'text-danger'
    else if (pct >= 80) color = 'text-amber'
    ctxPopover.trigger.classList.add(color)
    ctxPopover.trigger.textContent = formatTokenCount(used) + '/' + formatTokenCount(total)
  }

  const setStreaming = (s: boolean) => {
    ctxPopover.setStreaming(s)
    modelPicker.setStreaming(s)
  }

  const closeTopPopover = (): boolean => {
    if (ctxPopover.isOpen()) {
      ctxPopover.hide()
      return true
    }
    if (targetMenu.isOpen()) {
      targetMenu.close()
      return true
    }
    if (enginePicker.isOpen()) {
      enginePicker.close()
      return true
    }
    if (modelPicker.isOpen()) {
      modelPicker.close()
      return true
    }
    return false
  }

  return { root, setStatus, setModel, onHamburgerClick, setModels, setQuota: modelPicker.setQuota, setEngines, setContext, setContextBreakdown: ctxPopover.setBreakdown, hideContextBreakdown: ctxPopover.hide, setStreaming, closeTopPopover }
}
