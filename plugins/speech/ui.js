// speech plugin card (plain ESM, zero dependencies, live-editable). Contract
// (web/ui/src/plugin_host.ts): export function mount(container, ctx) →
// optional cleanup. The card is the prototype
// artifacts/speech-plugin-proto.html ported to the wui's theme tokens — the
// prototype owns layout and interaction, the tokens own colour (the wui's
// own theme switch owns the theme, so the prototype's theme button is the
// one piece not ported).
//
// Two views behind the header icons: Settings (the Server fold with the
// six config rows, the Models fold with chips + rows) and Monitor (four-row
// serve card, response-time chart, requests table). Every config change is
// PUT to /api/plugins/speech/config and, only on success, mirrored to the
// daemon as a config frame — the frame is the immediate-apply channel and a
// failed PUT must not pretend it applied. Text rows PUT on change (blur),
// not on every keystroke: a serve restart per keypress is the thing to
// avoid. The Monitor polls status every 2s while it is the visible view.

const GEAR_SVG =
  '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z"/></svg>'
const MONITOR_SVG =
  '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="3" width="20" height="14" rx="2"/><line x1="8" y1="21" x2="16" y2="21"/><line x1="12" y1="17" x2="12" y2="21"/></svg>'

// Decimal GB everywhere: the Models rows' 0.84 GB and the Monitor's 2.6 GB
// share the 1e9 base on purpose — a 2^30 base would print 0.78 and 2.42.
function fmtGB(bytes) {
  return (bytes / 1e9).toFixed(2) + ' GB'
}
function fmtUptime(sec) {
  if (sec == null) return '—'
  if (sec < 60) return sec + 's'
  if (sec < 3600) return Math.floor(sec / 60) + 'm'
  return Math.floor(sec / 3600) + 'h' + String(Math.floor((sec % 3600) / 60)).padStart(2, '0') + 'm'
}

function el(tag, className) {
  const e = document.createElement(tag)
  if (className) e.className = className
  return e
}

// The header's icon pair (34×30 like the prototype's icontab): the on-state
// is bright text on the raised block.
const SW_BASE = 'grid place-items-center w-[34px] h-[30px] rounded-lg cursor-pointer select-none shrink-0'
const SW_ON = SW_BASE + ' text-t1 bg-ink3'
const SW_OFF = SW_BASE + ' text-t3 hover:text-t2'

function iconButton(svg, title) {
  const b = el('button', SW_OFF)
  b.type = 'button'
  b.title = title
  b.setAttribute('aria-label', title)
  b.innerHTML = svg
  return b
}

// One badge state per model row, from the frame data: In use (the config's
// recognition model), pull progress, a failed pull (click retries),
// downloaded, or plain download.
// Badge palette follows the usual status hierarchy: active is green,
// ready-but-idle is neutral gray, a plain download is an outline, a failure
// is red, progress is blue. (GitHub/Linear/Datadog convention.)
function badgeOf(m, config, pulls, failedPulls, servePhase, serveTTSModel) {
  const W = 'min-w-[60px] text-center'
  const serving =
    config &&
    servePhase === 'ready' &&
    ((m.task === 'recognition' && config.model === m.name) ||
      (m.task === 'synthesis' && config.ttsModel === m.name && config.ttsModel === serveTTSModel))
  if (serving) {
    return { cls: 'text-green bg-green/10 border-green/40 ' + W, text: 'Serving' }
  }
  const p = pulls[m.name]
  if (p) {
    return { cls: 'text-blue bg-blue/10 border-blue/40 min-w-[118px] text-center tabular-nums', text: p.pct + '%' + (p.rate ? ' · ' + p.rate : '') }
  }
  if (failedPulls[m.name]) {
    const e = failedPulls[m.name]
    return { cls: 'text-red bg-red/10 border-red/40 ' + W, text: 'Failed', title: typeof e === 'string' ? e : '' }
  }
  if (m.downloaded) {
    return { cls: 'text-t2 bg-ink3 border-transparent ' + W, text: 'Ready' }
  }
  return { cls: 'text-t3 bg-transparent border-hairline ' + W, text: 'Download' }
}

export function mount(container, ctx) {
  container.innerHTML = ''
  const root = el('div', 'flex flex-col h-full')

  // ---- state (the frames own it; the card only mirrors)
  let config = { host: '127.0.0.1', port: 8084, backend: 'auto', device: null, skipSilence: true, noiseRemoval: false, model: null, ttsModel: '' }
  let devices = []
  let models = []
  let pulls = {}
  let failedPulls = {}
  let serve = { phase: 'off', model: null, device: null, startedAt: null, uptimeSec: null, error: null }
  let requests = []
  let hfEndpoint = null
  let binMissing = false
  let putErr = null
  let disposed = false
  let view = 'settings'

  const encoder = new TextEncoder()
  const decoder = new TextDecoder()
  const channel = ctx.openChannel('speech')
  function send(frame) {
    channel.send(encoder.encode(JSON.stringify(frame)))
  }

  // ---- header: the host bar's status dot (the slot's previous sibling,
  // shape-guarded like terminal/apps) + Settings/Monitor icons
  const slot = ctx.headerSlot()
  slot.classList.add('gap-1')
  const swCfg = iconButton(GEAR_SVG, 'Settings')
  const swMon = iconButton(MONITOR_SVG, 'Monitor')
  slot.append(swCfg, swMon)
  const dotEl = slot.previousElementSibling
  const dot = dotEl && dotEl.classList.contains('rounded-full') ? dotEl : null

  function renderDot() {
    if (!dot) return
    const color = serve.phase === 'ready' ? 'var(--color-green)' : serve.phase === 'starting' ? 'var(--color-amber)' : serve.phase === 'exited' ? 'var(--color-red)' : 'var(--color-t3)'
    dot.style.background = color
    dot.title = serve.phase
  }

  // ---- Settings view
  const pgCfg = el('div', 'flex-1 min-h-0 overflow-y-auto')
  const cfgBody = el('div', 'pb-3')
  pgCfg.append(cfgBody)

  const putHint = el('div', 'hidden px-1 py-2 text-[12px] text-red')
  const binHint = el('div', 'hidden px-1 py-2 text-[12px] text-red')
  binHint.textContent = 'speech binary not found in ~/.gbot/bin'

  // Server fold: the head carries the live host:port, the six rows below.
  const svcSec = el('div', 'border-t border-hairline')
  const svcHead = el('div', 'flex items-center gap-1.5 py-2.5 px-1 cursor-pointer select-none')
  const svcTitle = el('span', 'text-[12px] text-t2')
  svcTitle.textContent = 'Server'
  const svcAddr = el('span', 'ml-auto text-[12px] text-t2 font-mono')
  const CHEV_CLS = 'text-t3 text-[15px] leading-none transition-transform duration-200'
  const svcChev = el('span', CHEV_CLS)
  svcChev.textContent = '›'
  svcHead.append(svcTitle, svcAddr, svcChev)
  const svcItems = el('div', 'px-2.5 pb-2.5 divide-y divide-hairline')
  svcSec.append(svcHead, svcItems)

  function frow(key) {
    // Fixed height: a default line-height lets a descender ("Skip silence"
    // has a p) make one row a pixel taller than its descender-free sibling.
    const row = el('div', 'flex items-start justify-between h-8 px-1')
    // Inline, not a utility class: .pt-[7px] existed in the sheet yet the
    // computed padding stayed 0 (layer/override order), and a padding class
    // losing silently is worse than style="padding-top:7px".
    row.style.paddingTop = '7px'
    const k = el('span', 'text-t3 text-[12px] leading-[18px]')
    k.textContent = key
    row.append(k)
    return row
  }
  const textInput = (width) => {
    const i = el('input', 'bg-ink3 text-t1 border border-hairline rounded-md px-2 py-1 text-[12px] font-mono outline-none ' + width)
    i.type = 'text'
    i.spellcheck = false
    return i
  }

  // Address is one collapsed row (value + chevron); the inputs unfold in
  // the panel so the card never shows naked text fields.
  const addrPick = pickerRow('Address')
  const addrVal = addrPick.val
  const hostIn = textInput('w-[120px]')
  const portIn = textInput('w-[60px]')
  for (const i of [hostIn, portIn]) i.addEventListener('click', (e) => e.stopPropagation())
  const addrLab = (t) => { const s = el('span', 'text-t3 text-[11px]'); s.textContent = t; return s }
  const addrWrap = el('div', 'flex items-center gap-2')
  addrWrap.append(addrLab('Host'), hostIn, addrLab('Port'), portIn)
  addrPick.panel.append(addrWrap)

  // Backend / Device pickers follow the prototype's pickerrow: the row shows
  // label + current value + chevron; clicking the row unfolds an inline panel
  // that carries the segmented control; picking a value folds it back.
  // settings.ts segBtnStyle, same name and signature: the Tailwind class
  // string is the shared contract across the plugin boundary (no import
  // path exists). Shape base + one exclusive color tail; a color in the
  // base would fight the tail in CSS declaration order (text-t2 declared
  // after text-blue wins) — how the selected backend once rendered gray.
  // px-2.5/font-mono are the card's own density, deliberate differences.
  const SEG_SHAPE = 'flex-1 px-2.5 py-1.5 text-[10px] font-mono rounded-lg cursor-pointer border'
  function segBtnStyle(b, selected) {
    b.className =
      SEG_SHAPE +
      (selected ? ' text-blue border-blue/40 bg-blue/10' : ' bg-ink3 text-t2 border-transparent')
  }

  function pickerRow(key) {
    const row = el('div', 'flex flex-wrap items-start gap-2 min-h-8 px-1 cursor-pointer rounded-md')
    row.style.paddingTop = '7px'
    const k = el('span', 'text-t3 text-[12px] leading-[18px] flex-1')
    k.textContent = key
    const val = el('span', 'text-[12px] text-t2 font-mono leading-[18px]')
    // settings.ts idiom: the › glyph runs small, so it renders one size up
    // with a tightened line; the nudge centers it against the 18px row.
    const chev = el('span', CHEV_CLS)
    // Inline nudge: arbitrary-value margin classes kept missing the sheet.
    chev.style.marginTop = '1.5px'
    chev.textContent = '›'
    const panel = el('div', 'hidden w-full pt-1 pb-2.5')
    row.append(k, val, chev, panel)
    row.addEventListener('click', () => {
      const open = panel.classList.toggle('hidden')
      chev.classList.toggle('rotate-90', !open)
    })
    return { row, val, chev, panel }
  }

  const backendPick = pickerRow('Backend')
  const backendRow = backendPick.row
  const backendVal = backendPick.val
  const backendChev = backendPick.chev
  const backendSeg = el('div', 'flex gap-1')
  backendPick.panel.append(backendSeg)
  const backendFold = () => { backendPick.panel.classList.add('hidden'); backendChev.classList.remove('rotate-90') }

  const devicePick = pickerRow('Device')
  const deviceRow = devicePick.row
  const deviceVal = devicePick.val
  const deviceChev = devicePick.chev
  const deviceSeg = el('div', 'flex gap-1')
  devicePick.panel.append(deviceSeg)
  const deviceFold = () => { devicePick.panel.classList.add('hidden'); deviceChev.classList.remove('rotate-90') }

  // The STT fold: a picker-shaped row (label + summary + chevron) whose
  // panel carries the two recognition switches. The summary names the
  // enabled ones in their own words; a disabled switch simply does not
  // appear in it.
  const sttPanel = el('div', '')
  const skipRow = frow('Skip silence')
  const skipSw = el('button', 'plugin-switch')
  skipSw.type = 'button'
  skipRow.append(skipSw)
  const noiseRow = frow('Noise removal')
  const noiseSw = el('button', 'plugin-switch')
  noiseSw.type = 'button'
  noiseRow.append(noiseSw)
  sttPanel.append(skipRow, noiseRow)
  const sttHead = frow('STT')
  sttHead.style.cursor = 'pointer'
  const sttSum = el('span', 'text-[12px] text-t2 font-mono leading-[18px]')
  const sttChev = el('span', CHEV_CLS)
  sttChev.textContent = '›'
  sttChev.style.marginTop = '1.5px'
  // The summary and chevron group on the right (label left), the shape every
  // picker row uses; a bare three-child frow would spread the summary to
  // the row's middle.
  const sttTail = el('span', 'flex items-center gap-1.5')
  sttTail.append(sttSum, sttChev)
  sttHead.append(sttTail)
  const sttGroup = el('div')
  sttGroup.append(sttHead, sttPanel)
  // The TTS row is one switch, no summary: which model loads is the Models
  // section's fact (the TTS tab), this row only says whether one loads at
  // all. The serve restart that follows rides the card's status dot.
  const ttsRow = frow('TTS')
  const ttsSw = el('button', 'plugin-switch')
  ttsSw.type = 'button'
  ttsRow.append(ttsSw)

  const hfRow = frow('HF Endpoint')
  const hfVal = el('span', 'text-[12px] text-t2 font-mono leading-[18px]')
  hfRow.append(hfVal)
  svcItems.append(addrPick.row, backendRow, deviceRow, sttGroup, ttsRow, hfRow)

  // Models fold: chips + the row list.
  const modelsSec = el('div', 'border-t border-hairline')
  const modelsHead = el('div', 'flex items-center gap-1.5 py-2.5 px-1 cursor-pointer select-none')
  const modelsTitle = el('span', 'text-[12px] text-t2')
  modelsTitle.textContent = 'Models'
  const modelsCount = el('span', 'ml-auto text-[12px] text-t2 font-mono')
  const modelsChev = el('span', CHEV_CLS)
  modelsChev.textContent = '›'
  modelsHead.append(modelsTitle, modelsCount, modelsChev)
  const modelsItems = el('div', 'px-2.5 pb-2.5')
  const modelHint = el('div', 'hidden px-1 py-2 text-[12px] text-amber')
  modelHint.textContent = 'Select an STT model to start the server'
  const chipRow = el('div', 'flex gap-1 py-1.5')
  const chips = {}
  const taskLabels = { recognition: 'STT', synthesis: 'TTS' }
  for (const [id, label] of Object.entries(taskLabels)) {
    const c = el('button', 'px-3 py-1.5 text-[12px] rounded-lg text-t3 cursor-pointer')
    c.type = 'button'
    c.textContent = label
    chipRow.append(c)
    chips[id] = c
    c.addEventListener('click', () => {
      tab = id
      renderModels()
    })
  }
  const mlist = el('div', 'divide-y divide-hairline')
  modelsItems.append(modelHint, chipRow, mlist)
  modelsSec.append(modelsHead, modelsItems)
  cfgBody.append(putHint, binHint, svcSec, modelsSec)

  let tab = 'recognition'

  // ---- Monitor view
  const pgMon = el('div', 'flex-1 min-h-0 overflow-y-auto')
  const monBody = el('div', 'pb-3')
  pgMon.append(monBody)

  root.append(pgCfg, pgMon)
  container.append(root)

  // ---- persistence: the PUT and its mirror frame
  function putConfig() {
    fetch('/api/plugins/speech/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(config),
    })
      .then((res) => {
        if (!res.ok) throw new Error('PUT failed: ' + res.status)
        putErr = null
        renderHints()
        send({ type: 'config', config: config })
      })
      .catch((e) => {
        // A failed PUT must not look applied: the hint stays until the next
        // success, and no config frame went out.
        putErr = String((e && e.message) || e)
        renderHints()
      })
  }

  function renderHints() {
    putHint.classList.toggle('hidden', !putErr)
    if (putErr) putHint.textContent = putErr
    binHint.classList.toggle('hidden', !binMissing)
    modelHint.classList.toggle('hidden', !(config && config.model == null))
  }

  function avail() {
    const a = { auto: true, cpu: false, cuda: false, vulkan: false }
    for (const d of devices) {
      if (d.name === 'CPU') a.cpu = true
      else if (typeof d.name === 'string' && d.name.indexOf('CUDA') === 0) a.cuda = true
      else if (typeof d.name === 'string' && d.name.indexOf('Vulkan') === 0) a.vulkan = true
    }
    return a
  }
  function devicesFor(backend) {
    const prefix = backend === 'cuda' ? 'CUDA' : backend === 'vulkan' ? 'Vulkan' : null
    if (!prefix) return []
    return devices.filter((d) => typeof d.name === 'string' && d.name.indexOf(prefix) === 0)
  }

  // ---- Settings rendering (values only; the skeleton is built once so the
  // focused input survives every rebuild of the model list)
  function renderSettings() {
    hfVal.textContent = hfEndpoint == null ? '—' : hfEndpoint.replace('https://', '')
    svcAddr.textContent = config.host + ':' + config.port
    addrVal.textContent = config.host + ':' + config.port
    hostIn.value = config.host
    portIn.value = String(config.port)

    const a = avail()
    backendVal.textContent = config.backend
    backendSeg.replaceChildren()
    for (const v of ['auto', 'cpu', 'cuda', 'vulkan']) {
      const b = el('button', '')
      b.type = 'button'
      b.textContent = v
      segBtnStyle(b, config.backend === v)
      if (!a[v]) {
        b.className = SEG_SHAPE + ' text-t3 bg-transparent cursor-not-allowed opacity-45'
        b.disabled = true
        b.title = 'no such device'
      }
      b.addEventListener('click', (e) => {
        e.stopPropagation()
        config.backend = v
        backendFold()
        renderSettings()
        putConfig()
      })
      backendSeg.append(b)
    }

    // The Device row exists only where a choice exists (2+ devices); the
    // buttons carry the device names, the description rides in the title.
    const devs = devicesFor(config.backend)
    if (devs.length >= 2) {
      deviceRow.classList.remove('hidden')
      const selIdx = config.device == null ? 0 : config.device
      deviceVal.textContent = devs[Math.min(selIdx, devs.length - 1)].name
      deviceSeg.replaceChildren()
      devs.forEach((d, i) => {
        const b = el('button', '')
        b.type = 'button'
        segBtnStyle(b, selIdx === i)
        b.textContent = d.name
        b.title = d.description || d.name
        b.addEventListener('click', (e) => {
          e.stopPropagation()
          config.device = i
          deviceFold()
          renderSettings()
          putConfig()
        })
        deviceSeg.append(b)
      })
    } else {
      deviceRow.classList.add('hidden')
    }

    skipSw.classList.toggle('on', config.skipSilence === true)
    noiseSw.classList.toggle('on', config.noiseRemoval === true)
    syncSttSum()
    syncTtsSw()
    modelsCount.textContent = String(models.length)
    renderModels()
    renderHints()
    renderDot()
  }

  function renderModels() {
    for (const id of Object.keys(chips)) {
      chips[id].className =
        'px-3 py-1.5 text-[12px] rounded-lg cursor-pointer ' + (tab === id ? 'bg-ink3 text-t1 font-medium' : 'text-t3')
      chips[id].textContent = taskLabels[id] + ' ' + models.filter((m) => m.task === id).length
    }
    mlist.replaceChildren()
    for (const m of models) {
      if (m.task !== tab) continue
      const inUse =
        config &&
        ((m.task === 'recognition' && config.model === m.name) ||
          (m.task === 'synthesis' && config.ttsModel === m.name))
      const row = el(
        'div',
        'flex items-center gap-2.5 py-1.5 px-1 cursor-pointer' +
          (inUse ? ' bg-blue/10' : ' hover:bg-ink3'),
      )
      const name = el('span', 'font-mono text-[12px] flex-1 min-w-0 truncate')
      name.textContent = m.name
      if (m.desc) row.title = m.name + ' — ' + m.desc
      const size = el('span', 'font-mono text-[11px] text-t3 w-[62px] text-right flex-none')
      size.textContent = typeof m.sizeBytes === 'number' ? fmtGB(m.sizeBytes) : '—'
      const badge = badgeOf(m, config, pulls, failedPulls, serve.phase, serve.ttsModel)
      const b = el('span', 'text-[10px] px-1.5 py-px rounded-lg flex-none border ' + badge.cls)
      b.textContent = badge.text
      if (badge.title) b.title = badge.title
      row.append(name, size, b)
      row.addEventListener('click', () => onModelRow(m))
      mlist.append(row)
    }
  }

  // Click semantics (the plan's): the In use row is a no-op (no PUT, no
  // restart); a downloaded recognition row switches the serve's STT model,
  // a downloaded synthesis row its TTS model; any Download or Failed row
  // pulls (a failed pull retries).
  function onModelRow(m) {
    const mounted = m.task === 'recognition' ? config.model : config.ttsModel
    if (config && mounted === m.name) return
    if (pulls[m.name]) return
    if (failedPulls[m.name]) {
      delete failedPulls[m.name]
      send({ type: 'pull', model: m.name })
      return
    }
    if (m.downloaded) {
      const field = m.task === 'recognition' ? 'model' : 'ttsModel'
      config = Object.assign({}, config, { [field]: m.name })
      renderSettings()
      putConfig()
      return
    }
    // Immediate local feedback: the spawned pull's first progress frame
    // lags the download start (HF connect), and a click with no visible
    // change reads as dead.
    pulls[m.name] = { pct: 0, rate: '' }
    renderModels()
    send({ type: 'pull', model: m.name })
  }

  // ---- Monitor rendering
  // CPU names arrive decorated ("Intel(R) Xeon(R) CPU E5-2696 v3 @ 2.30GHz",
  // "AMD Ryzen 9 7950X 16-Core Processor"); the markers, the CPU infix and
  // the tail decorations are noise that wraps the row. Vendor stays; GPUs
  // are already short and pass through untouched. Unmatched shapes return
  // unchanged.
  function shortCpuName(desc) {
    const s = desc
      .replace(/\((?:R|TM)\)/g, '')
      .replace(/\s+CPU\s+/g, ' ')
      .replace(/\s+@\s+.*$/, '')
      .replace(/\s+\d+-Core Processor$/i, '')
      .replace(/\s{2,}/g, ' ')
      .trim()
    return s || desc
  }
  function devRowText() {
    const d = serve.loadedDevice || serve.device
    if (d == null || d === 'auto') return d == null ? '—' : 'auto'
    const dev = devices.find((x) => x.name === d)
    if (!dev || !dev.description) return d
    return dev.kind === 'cpu' ? shortCpuName(dev.description) : dev.description
  }

  function monCard() {
    const card = el('div', 'rounded-xl border border-hairline px-3.5 py-3 mb-2.5')
    const row = (k, v) => {
      const r = el('div', 'flex justify-between py-1.5 text-[12px] border-b border-hairline')
      const key = el('span', 'text-t3')
      key.textContent = k
      const val = el('span', 'font-mono text-[12px]')
      val.textContent = v
      r.append(key, val)
      return r
    }
    let quant = null
    if (serve.model != null) {
      const m = models.find((x) => x.name === serve.model)
      if (m && m.quant) quant = m.quant
    }
    card.append(
      row('Model', serve.model == null ? '—' : serve.model + (quant ? ' (' + quant + ')' : '')),
      row('Device', devRowText()),
      row('Uptime', fmtUptime(serve.uptimeSec)),
    )
    return card
  }

  function requestsCard() {
    const card = el('div', 'rounded-xl border border-hairline px-3.5 py-3')
    const h = el('h2', 'text-[11px] tracking-wider text-t3 font-semibold uppercase mb-2')
    h.textContent = 'Recent requests'
    card.append(h)
    const table = el('table', 'w-full border-collapse text-[12px]')
    const thead = el('thead')
    const hrow = el('tr')
    for (const w of ['Time', 'Type', 'Audio', 'Took']) {
      const th = el('th', 'text-left text-t3 text-[10px] tracking-wider font-medium px-1.5 py-1 border-b border-hairline')
      th.textContent = w
      hrow.append(th)
    }
    thead.append(hrow)
    const tbody = el('tbody', 'divide-y divide-hairline')
    for (const r of requests.slice(-20)) {
      const tr = el('tr')
      const cells = [
        r.time || '—',
        r.kind ? r.kind.toUpperCase() : '—',
        typeof r.audioSec === 'number' ? r.audioSec + ' s' : '—',
        typeof r.tookSec === 'number' ? r.tookSec + ' s' : '—',
      ]
      for (const c of cells) {
        const td = el('td', 'px-1.5 py-1.5 font-mono text-[11px] tabular-nums')
        td.textContent = c
        tr.append(td)
      }
      tbody.append(tr)
    }
    table.append(thead, tbody)
    card.append(table)
    return card
  }

  function renderMonitor() {
    monBody.replaceChildren()
    if (serve.phase === 'exited' && serve.error) {
      const err = el('div', 'px-1 py-2 text-[12px] text-red whitespace-pre-line')
      err.textContent = serve.error
      monBody.append(err)
    }
    monBody.append(monCard(), requestsCard())
  }

  // ---- view switching + the 2s status poll while Monitor is visible
  let poll = null
  function setView(name) {
    view = name
    swCfg.className = name === 'settings' ? SW_ON : SW_OFF
    swMon.className = name === 'monitor' ? SW_ON : SW_OFF
    pgCfg.classList.toggle('hidden', name !== 'settings')
    pgMon.classList.toggle('hidden', name !== 'monitor')
    if (name === 'monitor') {
      renderMonitor()
      send({ type: 'status' })
      if (!poll) poll = setInterval(() => { if (!disposed) send({ type: 'status' }) }, 2000)
    } else if (poll) {
      clearInterval(poll)
      poll = null
    }
  }
  swCfg.addEventListener('click', () => setView('settings'))
  swMon.addEventListener('click', () => setView('monitor'))

  // ---- config edits: label follows typing, the PUT follows the blur
  function syncAddr() {
    svcAddr.textContent = hostIn.value + ':' + portIn.value
    addrVal.textContent = hostIn.value + ':' + portIn.value
  }
  hostIn.addEventListener('input', syncAddr)
  portIn.addEventListener('input', syncAddr)
  function commitText() {
    const p = Number(portIn.value)
    config = Object.assign({}, config, { host: hostIn.value, port: Number.isFinite(p) ? p : null })
    syncAddr()
    putConfig()
  }
  hostIn.addEventListener('change', commitText)
  portIn.addEventListener('change', commitText)

  // The switches toggle their own class immediately and PUT right away.
  function switchToggle(key, sw, after) {
    return () => {
      config = Object.assign({}, config, { [key]: !config[key] })
      sw.classList.toggle('on', config[key] === true)
      if (after) after()
      putConfig()
    }
  }
  function syncSttSum() {
    const on = []
    if (config.skipSilence === true) on.push('skip silence')
    if (config.noiseRemoval === true) on.push('noise removal')
    sttSum.textContent = on.join(' · ')
  }
  function syncTtsSw() {
    ttsSw.classList.toggle('on', !!config.ttsModel)
  }
  skipSw.addEventListener('click', switchToggle('skipSilence', skipSw, syncSttSum))
  noiseSw.addEventListener('click', switchToggle('noiseRemoval', noiseSw, syncSttSum))
  ttsSw.addEventListener('click', () => {
    if (config.ttsModel) {
      // Off deletes the field outright: the config has no default semantics
      // for it, and an empty string would just be a second spelling of off.
      const next = Object.assign({}, config)
      delete next.ttsModel
      config = next
    } else {
      // A bare on must point somewhere: the first downloaded synthesis
      // model. The Models section's TTS tab stays the model's fact source.
      const first = models.find((m) => m.task === 'synthesis' && m.downloaded && m.name)
      if (!first) return
      config = Object.assign({}, config, { ttsModel: first.name })
    }
    syncTtsSw()
    putConfig()
  })

  // Fold states persist per device (the apps plugin's convention): read once
  // at mount, written on every toggle. The default rules only the first
  // visit; after that the stored value is the whole truth.
  function bindFold(head, items, chev, key, defaultOpen) {
    const stored = localStorage.getItem(key)
    let open = stored == null ? defaultOpen : stored === '1'
    const apply = () => {
      items.classList.toggle('hidden', !open)
      chev.classList.toggle('rotate-90', open)
    }
    apply()
    head.addEventListener('click', () => {
      open = !open
      localStorage.setItem(key, open ? '1' : '0')
      apply()
    })
  }
  bindFold(svcHead, svcItems, svcChev, 'speech_server_open', true)
  bindFold(modelsHead, modelsItems, modelsChev, 'speech_models_open', true)
  bindFold(sttHead, sttPanel, sttChev, 'speech_stt_open', false)

  // ---- frames
  channel.setOnMessage((data) => {
    let msg
    try {
      msg = JSON.parse(decoder.decode(data))
    } catch {
      return
    }
    if (!msg || typeof msg !== 'object') return
    if (msg.type === 'state') {
      config = msg.config || config
      binMissing = msg.binMissing === true
      devices = Array.isArray(msg.devices) ? msg.devices : []
      models = Array.isArray(msg.models) ? msg.models : []
      pulls = {}
      for (const p of Array.isArray(msg.pulls) ? msg.pulls : []) pulls[p.model] = p
      hfEndpoint = typeof msg.hfEndpoint === 'string' ? msg.hfEndpoint : null
      if (msg.serve) serve = msg.serve
      renderSettings()
    } else if (msg.type === 'applied') {
      // The daemon's normalization is the truth: what it stored is what the
      // next reload runs.
      if (msg.config) config = msg.config
      if (msg.serve) serve = msg.serve
      renderSettings()
    } else if (msg.type === 'status') {
      if (msg.serve) serve = msg.serve
      requests = Array.isArray(msg.requests) ? msg.requests : []
      // The probe finishes after the state frame: later statuses carry the
      // endpoint, and the row updates alone (a full renderSettings here
      // would rebuild the Server section under a focused input).
      if (typeof msg.hfEndpoint === 'string') {
        hfEndpoint = msg.hfEndpoint
        hfVal.textContent = hfEndpoint.replace('https://', '')
      }
      renderDot()
      if (view === 'monitor') renderMonitor()
    } else if (msg.type === 'serveState') {
      if (msg.serve) serve = msg.serve
      renderDot()
      if (view === 'monitor') renderMonitor()
    } else if (msg.type === 'pullProgress') {
      if (typeof msg.model === 'string') {
        pulls[msg.model] = { pct: msg.pct, rate: msg.rate }
        delete failedPulls[msg.model]
        renderModels()
      }
    } else if (msg.type === 'pullDone') {
      if (typeof msg.model === 'string') {
        delete pulls[msg.model]
        if (msg.ok) {
          delete failedPulls[msg.model]
          if (Array.isArray(msg.models)) models = msg.models
        } else {
          // The tail rides in the badge's title: "Failed" alone sends the
          // user to the daemon log, which the card exists to spare them.
          const e = msg.error
          failedPulls[msg.model] = Array.isArray(e) ? e.join('\n') : e || true
        }
      }
      renderModels()
    }
  })

  renderSettings()
  setView('settings')
  send({ type: 'init' })

  return () => {
    disposed = true
    if (poll) clearInterval(poll)
    channel.close()
  }
}
