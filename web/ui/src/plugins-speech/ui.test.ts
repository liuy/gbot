// ui.js unit tests: the card's two views and every interaction the plan
// pins — chips and badge states, the decimal-GB size format (0.84 GB would
// be 0.78 on a 2^30 base, and this assertion catches exactly that), the
// backend availability gating and the Device row's 2+ devices rule, the PUT
// + config-frame mirror (and the failed-PUT hint with no frame), the model
// row click semantics (In use no-op, a downloaded row PUTs its task's
// model, the rest pull), the monitor's rows and table, and the 2s
// status poll while Monitor is visible.
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest'

interface ChannelStub {
  sendLog: Uint8Array[]
  send: (bytes: Uint8Array) => void
  setOnMessage: Mock
  setOnClose: Mock
  close: Mock
  message: ((data: Uint8Array) => void) | null
}

interface CtxStub {
  openChannel: Mock
  close: Mock
  headerSlot: Mock
  slot: HTMLSpanElement
}

const encoder = new TextEncoder()
const decoder = new TextDecoder()

function makeChannel(): ChannelStub {
  const channel: ChannelStub = {
    sendLog: [],
    send: (bytes: Uint8Array) => {
      channel.sendLog.push(bytes)
    },
    setOnMessage: vi.fn(),
    setOnClose: vi.fn(),
    close: vi.fn(),
    message: null,
  }
  channel.setOnMessage.mockImplementation((cb: (data: Uint8Array) => void) => {
    channel.message = cb
  })
  return channel
}

function makeCtx(channel: ChannelStub): CtxStub {
  // The host bar's flex-1 slot (plugin_host.ts): the module fills it.
  const slot = document.createElement('span')
  slot.className = 'flex items-center flex-1 min-w-0'
  // The host bar paints the status dot right before the slot; the card
  // finds it by the shape guard, so the stub bar carries one too.
  const barDot = document.createElement('span')
  barDot.className = 'h-[4px] w-[4px] shrink-0 rounded-full bg-t3'
  document.body.append(barDot, slot)
  return {
    openChannel: vi.fn(() => channel),
    close: vi.fn(),
    headerSlot: vi.fn(() => slot),
    slot,
    barDot,
  }
}

interface Mounted {
  container: HTMLDivElement
  slot: HTMLSpanElement
  barDot: HTMLSpanElement
  dot: HTMLSpanElement
  swCfg: HTMLButtonElement
  swMon: HTMLButtonElement
  pgCfg: HTMLDivElement
  pgMon: HTMLDivElement
  putHint: HTMLDivElement
  binHint: HTMLDivElement
  svcAddr: HTMLSpanElement
  svcHead: HTMLDivElement
  svcChev: HTMLSpanElement
  svcItems: HTMLDivElement
  modelsHead: HTMLDivElement
  modelsChev: HTMLSpanElement
  modelsItems: HTMLDivElement
  hostIn: HTMLInputElement
  portIn: HTMLInputElement
  backendRow: HTMLDivElement
  backendVal: HTMLSpanElement
  backendChev: HTMLSpanElement
  backendPanel: HTMLDivElement
  backendSeg: HTMLDivElement
  deviceRow: HTMLDivElement
  deviceVal: HTMLSpanElement
  devicePanel: HTMLDivElement
  deviceSeg: HTMLDivElement
    sttRow: HTMLDivElement
    sttSum: HTMLSpanElement
    sttPanel: HTMLDivElement
    sttChev: HTMLSpanElement
    skipSw: HTMLButtonElement
  noiseSw: HTMLButtonElement
  ttsRow: HTMLDivElement
  ttsSw: HTMLButtonElement
  hfRow: HTMLDivElement
  modelHint: HTMLDivElement
  chipRow: HTMLDivElement
  mlist: HTMLDivElement
  monBody: HTMLDivElement
  channel: ChannelStub
  ctx: CtxStub
  cleanup: () => void
}

const mounted: Mounted[] = []

const okFetch = async (): Promise<{ ok: boolean }> => ({ ok: true })

async function mountCard(): Promise<Mounted> {
  vi.resetModules()
  const channel = makeChannel()
  const ctx = makeCtx(channel)
  const container = document.createElement('div')
  document.body.append(container)
  const mod = await import('../../plugins-speech/ui.js')
  const cleanup = mod.mount(container, ctx)
  const root = container.children[0] as HTMLDivElement
  const pgCfg = root.children[0] as HTMLDivElement
  const pgMon = root.children[1] as HTMLDivElement
  const cfgBody = pgCfg.children[0] as HTMLDivElement
  const svcSec = cfgBody.children[2] as HTMLDivElement
  const svcItems = svcSec.children[1] as HTMLDivElement
  const svcHead = svcSec.children[0] as HTMLDivElement
  const svcChev = svcHead.children[2] as HTMLSpanElement
  const modelsSec = cfgBody.children[3] as HTMLDivElement
  const modelsItems = modelsSec.children[1] as HTMLDivElement
  const modelsHead = modelsSec.children[0] as HTMLDivElement
  const modelsChev = modelsHead.children[2] as HTMLSpanElement
  const m: Mounted = {
    container,
    slot: ctx.slot,
    barDot: ctx.barDot,
    dot: ctx.slot.children[0] as HTMLSpanElement,
    swCfg: ctx.slot.children[0] as HTMLButtonElement,
    swMon: ctx.slot.children[1] as HTMLButtonElement,
    pgCfg,
    pgMon,
    putHint: cfgBody.children[0] as HTMLDivElement,
    binHint: cfgBody.children[1] as HTMLDivElement,
    svcAddr: svcSec.children[0].children[1] as HTMLSpanElement,
    svcHead,
    svcChev,
    svcItems,
    modelsHead,
    modelsChev,
    modelsItems,
    addrVal: svcItems.children[0].children[1] as HTMLSpanElement,
    addrPanel: svcItems.children[0].children[3] as HTMLDivElement,
    hostIn: (svcItems.children[0].children[3].children[0].children[1]) as HTMLInputElement,
    portIn: (svcItems.children[0].children[3].children[0].children[3]) as HTMLInputElement,
    backendRow: svcItems.children[1] as HTMLDivElement,
    backendVal: svcItems.children[1].children[1] as HTMLSpanElement,
    backendChev: svcItems.children[1].children[2] as HTMLSpanElement,
    backendPanel: svcItems.children[1].children[3] as HTMLDivElement,
    backendSeg: svcItems.children[1].children[3].children[0] as HTMLDivElement,
    deviceRow: svcItems.children[2] as HTMLDivElement,
    deviceVal: svcItems.children[2].children[1] as HTMLSpanElement,
    devicePanel: svcItems.children[2].children[3] as HTMLDivElement,
    deviceSeg: svcItems.children[2].children[3].children[0] as HTMLDivElement,
    // children[3] is the STT fold: its row head carries the summary, the
    // panel below it the two switches.
    sttRow: svcItems.children[3] as HTMLDivElement,
    sttSum: svcItems.children[3].children[0].children[1].children[0] as HTMLSpanElement,
    sttPanel: svcItems.children[3].children[1] as HTMLDivElement,
    sttChev: svcItems.children[3].children[0].children[1].children[1] as HTMLSpanElement,
    skipSw: svcItems.children[3].children[1].children[0].children[1] as HTMLButtonElement,
    noiseSw: svcItems.children[3].children[1].children[1].children[1] as HTMLButtonElement,
    ttsRow: svcItems.children[4] as HTMLDivElement,
    ttsSw: svcItems.children[4].children[1] as HTMLButtonElement,
    hfRow: svcItems.children[5] as HTMLDivElement,
    modelHint: modelsItems.children[0] as HTMLDivElement,
    chipRow: modelsItems.children[1] as HTMLDivElement,
    mlist: modelsItems.children[2] as HTMLDivElement,
    monBody: pgMon.children[0] as HTMLDivElement,
    channel,
    ctx,
    cleanup,
  }
  mounted.push(m)
  return m
}

const tick = (): Promise<void> => new Promise<void>((resolve) => setImmediate(resolve))

async function feed(m: Mounted, frame: object): Promise<void> {
  if (!m.channel.message) throw new Error('channel.onMessage never registered')
  m.channel.message(encoder.encode(JSON.stringify(frame)))
  await tick()
}

function sentFrames(m: Mounted): Record<string, unknown>[] {
  return m.channel.sendLog.map((b) => JSON.parse(decoder.decode(b)) as Record<string, unknown>)
}

// A 3+2 model set: 1.7b is the config's model (In use), 0.6b downloaded,
// reazonspeech not downloaded, one downloaded TTS and one not.
const MODELS = [
  { name: 'qwen3-asr-0.6b', desc: '30 langs incl. zh · 22 dialects', task: 'recognition', sizeBytes: 840000000, quant: 'Q8_0', downloaded: true },
  { name: 'qwen3-asr-1.7b', desc: '30 langs incl. zh · 22 dialects', task: 'recognition', sizeBytes: 2180000000, quant: 'Q8_0', downloaded: true },
  { name: 'reazonspeech-v2', desc: 'ja', task: 'recognition', sizeBytes: 660000000, quant: 'Q8_0', downloaded: false },
  { name: 'qwen3-tts-0.6b', desc: '9 voices incl. zh dialects', task: 'synthesis', sizeBytes: 1210000000, quant: 'Q8_0', downloaded: true },
  { name: 'irodori-tts', desc: 'ja', task: 'synthesis', sizeBytes: null, quant: null, downloaded: false },
]
const DEVICES = [
  { name: 'CPU', description: 'Intel(R) Xeon(R) CPU E5-2696 v3 @ 2.30GHz', kind: 'cpu' },
  { name: 'CUDA0', description: 'NVIDIA GeForce RTX 4060 Ti', kind: 'gpu' },
  { name: 'CUDA1', description: 'Tesla P40', kind: 'gpu' },
]
const BASE_CONFIG = {
  host: '127.0.0.1',
  port: 8084,
  backend: 'auto',
  device: null,
  skipSilence: true,
  noiseRemoval: false,
  model: 'qwen3-asr-1.7b',
  ttsModel: '',
}

function stateFrame(over: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    type: 'state',
    config: BASE_CONFIG,
    binMissing: false,
    devices: DEVICES,
    models: MODELS,
    pulls: [],
    serve: { phase: 'ready', model: 'qwen3-asr-1.7b', device: 'auto', startedAt: 1, uptimeSec: 5, error: null },
    ...over,
  }
}

function modelRow(m: Mounted, name: string): HTMLElement {
  const rows = Array.from(m.mlist.children) as HTMLElement[]
  const row = rows.find((r) => (r.children[0] as HTMLElement).textContent === name)
  if (!row) throw new Error('no model row ' + name)
  return row
}
const badgeOf = (row: HTMLElement): HTMLElement => row.children[2] as HTMLElement

// The monitor's three cards, in order (an error row would sit before them).
function monCards(m: Mounted): HTMLElement[] {
  return Array.from(m.monBody.children).filter((c) => c.classList.contains('rounded-xl')) as HTMLElement[]
}

// The card's value column: Model, Device, Uptime.
function monRowValues(m: Mounted): string[] {
  return Array.from(monCards(m)[0].children).map((r) => (r.children[1] as HTMLElement).textContent || '')
}

beforeEach(() => {
  vi.stubGlobal('fetch', vi.fn(okFetch))
  // Fold persistence is real localStorage; a previous case's writes would
  // otherwise decide the next mount's defaults.
  localStorage.clear()
})
afterEach(() => {
  for (const m of mounted) m.cleanup()
  mounted.length = 0
  vi.unstubAllGlobals()
  vi.useRealTimers()
  document.body.innerHTML = ''
})

describe('speech card', () => {
  it('mounts the Settings view with the two header icons and asks for state', async () => {
    const m = await mountCard()
    expect(m.ctx.slot.children).toHaveLength(2) // two icon buttons; the status dot lives in the shell bar
    expect(m.swCfg.title).toBe('Settings')
    expect(m.swMon.title).toBe('Monitor')
    expect(m.pgCfg.classList.contains('hidden')).toBe(false)
    expect(m.pgMon.classList.contains('hidden')).toBe(true)
    expect(m.svcAddr.textContent).toBe('127.0.0.1:8084')
    expect(m.mlist.children).toHaveLength(0) // no models until the state frame
    expect(sentFrames(m)).toEqual([{ type: 'init' }])
  })

  it('switching views is exclusive and asks status when Monitor opens', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    m.swMon.click()
    expect(m.pgMon.classList.contains('hidden')).toBe(false)
    expect(m.pgCfg.classList.contains('hidden')).toBe(true)
    expect(sentFrames(m).at(-1)).toEqual({ type: 'status' })
    m.swCfg.click()
    expect(m.pgMon.classList.contains('hidden')).toBe(true)
    expect(m.pgCfg.classList.contains('hidden')).toBe(false)
  })

  it('state renders chips with live counts and the badge ladder; sizes are decimal GB', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    expect(m.chipRow.children[0].textContent).toBe('STT 3')
    expect(m.chipRow.children[1].textContent).toBe('TTS 2')
    expect(badgeOf(modelRow(m, 'qwen3-asr-0.6b')).textContent).toBe('Ready')
    expect(badgeOf(modelRow(m, 'qwen3-asr-1.7b')).textContent).toBe('Serving')
    expect(badgeOf(modelRow(m, 'reazonspeech-v2')).textContent).toBe('Download')
    // 840000000 / 1e9 = 0.84; a 2^30 base would render 0.78 here.
    expect((modelRow(m, 'qwen3-asr-0.6b').children[1] as HTMLElement).textContent).toBe('0.84 GB')
    // The synthesis tab carries its own rows and counts.
    ;(m.chipRow.children[1] as HTMLElement).click()
    expect(m.chipRow.children[1].textContent).toBe('TTS 2')
    expect((modelRow(m, 'qwen3-tts-0.6b').children[1] as HTMLElement).textContent).toBe('1.21 GB')
    expect((modelRow(m, 'irodori-tts').children[1] as HTMLElement).textContent).toBe('—')
  })

  it('backends without a device are disabled; the Device row needs 2+ devices', async () => {
    const m = await mountCard()
    await feed(m, stateFrame({ devices: [{ name: 'CPU', description: 'cpu', kind: 'cpu' }] }))
    const seg = Array.from(m.backendSeg.children) as HTMLButtonElement[]
    expect(seg.map((b) => b.textContent)).toEqual(['auto', 'cpu', 'cuda', 'vulkan'])
    expect(seg[0].disabled).toBe(false)
    expect(seg[1].disabled).toBe(false)
    expect(seg[2].disabled).toBe(true) // no CUDA
    expect(seg[3].disabled).toBe(true) // no Vulkan
    expect(m.deviceRow.classList.contains('hidden')).toBe(true)

    await feed(m, stateFrame({ config: { ...BASE_CONFIG, backend: 'cuda' } }))
    expect(m.deviceRow.classList.contains('hidden')).toBe(false)
    expect(Array.from(m.deviceSeg.children).map((b) => (b as HTMLElement).textContent)).toEqual(['CUDA0', 'CUDA1'])

    await feed(m, stateFrame({ config: { ...BASE_CONFIG, backend: 'cuda' }, devices: [{ name: 'CPU', description: 'cpu', kind: 'cpu' }, { name: 'CUDA0', description: 'one card', kind: 'gpu' }] }))
    expect(m.deviceRow.classList.contains('hidden')).toBe(true)
  })
  it('picker rows fold and unfold: value updates, chevron turns, panel collapses on pick', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    // the row carries label, current value, chevron; the panel starts folded
    expect(m.backendVal.textContent).toBe('auto')
    expect(m.backendPanel.classList.contains('hidden')).toBe(true)
    expect(m.backendChev.classList.contains('rotate-90')).toBe(false)
    // clicking the row unfolds the panel and turns the chevron
    m.backendRow.click()
    expect(m.backendPanel.classList.contains('hidden')).toBe(false)
    expect(m.backendChev.classList.contains('rotate-90')).toBe(true)
    // picking a value folds the panel, turns the chevron back, updates the value
    ;(m.backendSeg.children[1] as HTMLElement).click() // cpu
    expect(m.backendPanel.classList.contains('hidden')).toBe(true)
    expect(m.backendChev.classList.contains('rotate-90')).toBe(false)
    expect(m.backendVal.textContent).toBe('cpu')
    // the device row shows the selected device name, not an index
    await feed(m, stateFrame({ config: { ...BASE_CONFIG, backend: 'cuda', device: 1 } }))
    expect(m.deviceVal.textContent).toBe('CUDA1')
    m.deviceRow.click()
    expect(m.devicePanel.classList.contains('hidden')).toBe(false)
    ;(m.deviceSeg.children[0] as HTMLElement).click() // CUDA0
    expect(m.deviceVal.textContent).toBe('CUDA0')
    expect(m.devicePanel.classList.contains('hidden')).toBe(true)
  })

  it('clicking a downloaded ASR row PUTs the config and mirrors it as a frame', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    modelRow(m, 'qwen3-asr-0.6b').click()
    await tick()
    const calls = (globalThis as { fetch: Mock }).fetch.mock.calls
    expect(calls).toHaveLength(1)
    expect(calls[0][0]).toBe('/api/plugins/speech/config')
    expect(calls[0][1].method).toBe('PUT')
    expect(JSON.parse(calls[0][1].body).model).toBe('qwen3-asr-0.6b')
    const cfgFrames = sentFrames(m).filter((f) => f.type === 'config')
    expect(cfgFrames).toHaveLength(1)
    expect((cfgFrames[0].config as Record<string, unknown>).model).toBe('qwen3-asr-0.6b')
  })

  it('a rejected PUT shows the error and sends no frame', async () => {
    ;(globalThis as { fetch: Mock }).fetch.mockImplementationOnce(() => Promise.reject(new Error('network down')))
    const m = await mountCard()
    await feed(m, stateFrame())
    modelRow(m, 'qwen3-asr-0.6b').click()
    await tick()
    expect(m.putHint.classList.contains('hidden')).toBe(false)
    expect(m.putHint.textContent).toContain('network down')
    expect(sentFrames(m).filter((f) => f.type === 'config')).toEqual([])
  })

  it('a 500 PUT shows the status code and sends no frame', async () => {
    ;(globalThis as { fetch: Mock }).fetch.mockImplementationOnce(async () => ({ ok: false, status: 500 }))
    const m = await mountCard()
    await feed(m, stateFrame())
    modelRow(m, 'qwen3-asr-0.6b').click()
    await tick()
    expect(m.putHint.classList.contains('hidden')).toBe(false)
    expect(m.putHint.textContent).toContain('500')
    expect(sentFrames(m).filter((f) => f.type === 'config')).toEqual([])
  })

  it('the In use row is a no-op: no PUT, no frame', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    modelRow(m, 'qwen3-asr-1.7b').click()
    await tick()
    expect((globalThis as { fetch: Mock }).fetch).not.toHaveBeenCalled()
    expect(sentFrames(m)).toEqual([{ type: 'init' }])
  })

  it('a failed pull names its loss in the badge title', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    await feed(m, { type: 'pullDone', model: 'qwen3-asr-0.6b', ok: false, error: ['speech: catalog has no nemotron-3.5-transcribe'] })
    const b = badgeOf(modelRow(m, 'qwen3-asr-0.6b'))
    expect(b.textContent).toBe('Failed')
    expect(b.title).toContain('no nemotron-3.5-transcribe')
  })

  it('the HF endpoint row shows the probe result without the scheme', async () => {
    const m = await mountCard()
    await feed(m, stateFrame({ hfEndpoint: 'https://hf-mirror.com' }))
    const key = Array.from(m.pgCfg.querySelectorAll('span')).find((s) => s.textContent === 'HF Endpoint')
    expect(key).toBeTruthy()
    expect(key!.nextElementSibling!.textContent).toBe('hf-mirror.com')
  })

  it('clicking a downloaded synthesis row PUTs ttsModel and mirrors it as a frame', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    ;(m.chipRow.children[1] as HTMLElement).click() // the TTS tab
    modelRow(m, 'qwen3-tts-0.6b').click()
    await tick()
    const calls = (globalThis as { fetch: Mock }).fetch.mock.calls
    expect(calls).toHaveLength(1)
    expect(calls[0][0]).toBe('/api/plugins/speech/config')
    expect(calls[0][1].method).toBe('PUT')
    expect(JSON.parse(calls[0][1].body).ttsModel).toBe('qwen3-tts-0.6b')
    const cfgFrames = sentFrames(m).filter((f) => f.type === 'config')
    expect(cfgFrames).toHaveLength(1)
    expect((cfgFrames[0].config as Record<string, unknown>).ttsModel).toBe('qwen3-tts-0.6b')
    // the mounted row is now In use: clicking it again is a no-op
    modelRow(m, 'qwen3-tts-0.6b').click()
    await tick()
    expect((globalThis as { fetch: Mock }).fetch.mock.calls).toHaveLength(1)
  })

  it('a Download row pulls; progress and completion repaint the badge', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    modelRow(m, 'reazonspeech-v2').click()
    expect(sentFrames(m).filter((f) => f.type === 'pull')).toEqual([{ type: 'pull', model: 'reazonspeech-v2' }])
    expect((globalThis as { fetch: Mock }).fetch).not.toHaveBeenCalled()
    await feed(m, { type: 'pullProgress', model: 'reazonspeech-v2', pct: 12, rate: '1.2 MB/s' })
    expect(badgeOf(modelRow(m, 'reazonspeech-v2')).textContent).toBe('12% · 1.2 MB/s')
    await feed(m, {
      type: 'pullDone',
      model: 'reazonspeech-v2',
      ok: true,
      error: null,
      models: MODELS.map((mm) => (mm.name === 'reazonspeech-v2' ? { ...mm, downloaded: true } : mm)),
    })
    expect(badgeOf(modelRow(m, 'reazonspeech-v2')).textContent).toBe('Ready')
  })

  it('a failed pull marks the row Failed and clicking it retries', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    modelRow(m, 'reazonspeech-v2').click()
    await feed(m, { type: 'pullDone', model: 'reazonspeech-v2', ok: false, error: 'boom' })
    expect(badgeOf(modelRow(m, 'reazonspeech-v2')).textContent).toBe('Failed')
    modelRow(m, 'reazonspeech-v2').click()
    expect(sentFrames(m).filter((f) => f.type === 'pull')).toHaveLength(2)
  })

  it('the empty state and the missing-binary hints', async () => {
    const m = await mountCard()
    await feed(m, stateFrame({ config: { ...BASE_CONFIG, model: null }, binMissing: true }))
    expect(m.modelHint.classList.contains('hidden')).toBe(false)
    expect(m.modelHint.textContent).toBe('Select an STT model to start the server')
    expect(m.binHint.classList.contains('hidden')).toBe(false)
    expect(m.binHint.textContent).toBe('speech binary not found in ~/.gbot/bin')
    // The hint rows carry no rows-in-use state to hide.
    expect(badgeOf(modelRow(m, 'qwen3-asr-0.6b')).textContent).toBe('Ready')
  })

  it('typing updates the address label at once; the PUT waits for the blur', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    m.hostIn.value = '0.0.0.0'
    m.hostIn.dispatchEvent(new Event('input'))
    expect(m.svcAddr.textContent).toBe('0.0.0.0:8084')
    expect((globalThis as { fetch: Mock }).fetch).not.toHaveBeenCalled()
    m.hostIn.dispatchEvent(new Event('change'))
    await tick()
    const calls = (globalThis as { fetch: Mock }).fetch.mock.calls
    expect(calls).toHaveLength(1)
    expect(JSON.parse(calls[0][1].body).host).toBe('0.0.0.0')
  })

  it('segmented and switch edits PUT immediately', async () => {
    const m = await mountCard()
    await feed(m, stateFrame())
    ;(Array.from(m.backendSeg.children)[1] as HTMLButtonElement).click()
    await tick()
    let calls = (globalThis as { fetch: Mock }).fetch.mock.calls
    expect(calls).toHaveLength(1)
    expect(JSON.parse(calls[0][1].body).backend).toBe('cpu')
    m.skipSw.click()
    await tick()
    calls = (globalThis as { fetch: Mock }).fetch.mock.calls
    expect(calls).toHaveLength(2)
    expect(JSON.parse(calls[1][1].body).skipSilence).toBe(false)
    expect(m.skipSw.classList.contains('on')).toBe(false)
  })
  describe('server section', () => {
    it('fold states persist across remounts, defaults on first mount', async () => {
      const m = await mountCard()
      await feed(m, stateFrame())
      // First mount defaults: server and models open, STT folded.
      expect(m.svcItems.classList.contains('hidden')).toBe(false)
      expect(m.svcChev.classList.contains('rotate-90')).toBe(true)
      expect(m.modelsItems.classList.contains('hidden')).toBe(false)
      expect(m.modelsChev.classList.contains('rotate-90')).toBe(true)
      expect(m.sttPanel.classList.contains('hidden')).toBe(true)
      // Folding writes through.
      m.svcHead.click()
      m.modelsHead.click()
      m.sttRow.children[0].click()
      expect(localStorage.getItem('speech_server_open')).toBe('0')
      expect(localStorage.getItem('speech_models_open')).toBe('0')
      expect(localStorage.getItem('speech_stt_open')).toBe('1')
      // A remount restores all three.
      const m2 = await mountCard()
      await feed(m2, stateFrame())
      expect(m2.svcItems.classList.contains('hidden')).toBe(true)
      expect(m2.svcChev.classList.contains('rotate-90')).toBe(false)
      expect(m2.modelsItems.classList.contains('hidden')).toBe(true)
      expect(m2.modelsChev.classList.contains('rotate-90')).toBe(false)
      expect(m2.sttPanel.classList.contains('hidden')).toBe(false)
      expect(m2.sttChev.classList.contains('rotate-90')).toBe(true)
    })
    it('rows fold STT into the server section; the TTS row follows, HF last', async () => {
      const m = await mountCard()
      await feed(m, stateFrame())
      // auto backend hides the Device row, but it keeps its slot in order.
      expect(m.deviceRow.classList.contains('hidden')).toBe(true)
      expect(m.sttRow.children[0].children[0].textContent).toBe('STT')
      expect(m.ttsRow.children[0].textContent).toBe('TTS')
      expect(m.hfRow.children[0].textContent).toBe('HF Endpoint')
    })
    it('the STT head sums the enabled switches in their own words; folds its panel', async () => {
      const m = await mountCard()
      await feed(m, stateFrame())
      expect(m.sttSum.textContent).toBe('skip silence')
      m.noiseSw.click()
      await tick()
      expect(m.sttSum.textContent).toBe('skip silence · noise removal')
      m.skipSw.click()
      await tick()
      expect(m.sttSum.textContent).toBe('noise removal')
      m.noiseSw.click()
      await tick()
      expect(m.sttSum.textContent).toBe('')
      // The head folds the panel like every picker row: it starts folded
      // with an unrotated chevron glyph, and the chevron turns with it.
      expect(m.sttPanel.classList.contains('hidden')).toBe(true)
      expect(m.sttChev.textContent).toBe('›')
      expect(m.sttChev.classList.contains('rotate-90')).toBe(false)
      m.sttRow.children[0].click()
      expect(m.sttPanel.classList.contains('hidden')).toBe(false)
      expect(m.sttChev.classList.contains('rotate-90')).toBe(true)
      m.sttRow.children[0].click()
      expect(m.sttPanel.classList.contains('hidden')).toBe(true)
      expect(m.sttChev.classList.contains('rotate-90')).toBe(false)
    })
    it('the TTS switch defaults off and PUTs the field on toggle, deletes it on toggle off', async () => {
      const m = await mountCard()
      await feed(m, stateFrame())
      expect(m.ttsSw.classList.contains('on')).toBe(false)
      m.ttsSw.click()
      await tick()
      let calls = (globalThis as { fetch: Mock }).fetch.mock.calls
      expect(calls).toHaveLength(1)
      // The first downloaded synthesis model is what a bare on loads.
      expect(JSON.parse(calls[0][1].body).ttsModel).toBe('qwen3-tts-0.6b')
      expect(m.ttsSw.classList.contains('on')).toBe(true)
      m.ttsSw.click()
      await tick()
      calls = (globalThis as { fetch: Mock }).fetch.mock.calls
      expect(calls).toHaveLength(2)
      // Off deletes the field outright, not an empty string: the config has
      // no default semantics for it.
      expect('ttsModel' in JSON.parse(calls[1][1].body)).toBe(false)
      expect(m.ttsSw.classList.contains('on')).toBe(false)
    })
    it('the applied frame and the state frame both settle the switch', async () => {
      const m = await mountCard()
      await feed(m, stateFrame())
      // Models-row publication goes through the same field.
      ;(m.chipRow.children[1] as HTMLElement).click() // the TTS tab
      modelRow(m, 'qwen3-tts-0.6b').click()
      await tick()
      expect(m.ttsSw.classList.contains('on')).toBe(true)
      // The daemon's applied reply re-settles the switch (it is what lands
      // after every PUT, including a toggle off done elsewhere).
      await feed(m, { type: 'applied', config: { ...BASE_CONFIG, ttsModel: '' } })
      expect(m.ttsSw.classList.contains('on')).toBe(false)
      // A fresh state frame with no ttsModel field (server dropped it) keeps
      // the switch off too.
      const cfg = { ...BASE_CONFIG }
      delete cfg.ttsModel
      await feed(m, stateFrame({ config: cfg }))
      expect(m.ttsSw.classList.contains('on')).toBe(false)
    })
    it('the switch is a no-op with no downloaded synthesis model: nothing to load', async () => {
      const m = await mountCard()
      await feed(m, stateFrame({
        models: MODELS.map((mm) => (mm.task === 'synthesis' ? { ...mm, downloaded: false } : mm)),
      }))
      m.ttsSw.click()
      await tick()
      expect((globalThis as { fetch: Mock }).fetch).not.toHaveBeenCalled()
      expect(m.ttsSw.classList.contains('on')).toBe(false)
    })
  })

  describe('monitor', () => {
    const REQUESTS = [
      { time: '12:12:25', path: '/v1/audio/transcriptions', status: 200, kind: 'stt', audioSec: 7.76, tookSec: 3.472 },
      { time: '12:12:33', path: '/v1/audio/transcriptions', status: 200, kind: 'stt', audioSec: 7.76, tookSec: 0.264 },
      { time: '12:12:35', path: '/v1/audio/speech', status: 200, kind: 'tts', audioSec: 6.24, tookSec: 2.248 },
      // A row whose detail never parsed (error rows) carries no kind.
      { time: '12:12:40', path: '/v1/audio/speech', status: 500 },
    ]
    const STATUS = {
      type: 'status',
      serve: {
        phase: 'ready',
        model: 'qwen3-asr-1.7b',
        device: 'CUDA1',
        startedAt: 1,
        uptimeSec: 720,
        error: null,
      },
      requests: REQUESTS,
    }

    async function monitored(): Promise<Mounted> {
      const m = await mountCard()
      await feed(m, stateFrame({ config: { ...BASE_CONFIG, backend: 'cuda' } }))
      m.swMon.click()
      await feed(m, STATUS)
      // The shell bar's dot rides the serve phase: ready paints green.
      expect(m.barDot.style.background).toBe('var(--color-green)')
      return m
    }

    it('renders the three rows and the table from a status frame', async () => {
      const m = await monitored()
      expect(monRowValues(m)).toEqual(['qwen3-asr-1.7b (Q8_0)', 'Tesla P40', '12m'])
      const table = monCards(m)[1].querySelector('tbody') as HTMLTableSectionElement
      const head = (monCards(m)[1].querySelector('thead') as HTMLTableSectionElement).rows[0]
      expect(Array.from(head.cells).map((c) => c.textContent)).toEqual(['Time', 'Type', 'Audio', 'Took'])
      expect(table.rows).toHaveLength(4)
      expect(Array.from(table.rows[0].cells).map((c) => c.textContent)).toEqual(['12:12:25', 'STT', '7.76 s', '3.472 s'])
      expect(Array.from(table.rows[2].cells).map((c) => c.textContent)).toEqual(['12:12:35', 'TTS', '6.24 s', '2.248 s'])
      expect(Array.from(table.rows[3].cells).map((c) => c.textContent)).toEqual(['12:12:40', '—', '—', '—'])
    })

    it('the auto device reads auto', async () => {
      const m = await monitored()
      await feed(m, { ...STATUS, serve: { ...STATUS.serve, device: 'auto' } })
      expect(monRowValues(m)).toEqual(['qwen3-asr-1.7b (Q8_0)', 'auto', '12m'])
    })
    it('a cpu device name sheds its decorations: vendor stays, noise goes', async () => {
      const m = await monitored()
      await feed(m, { ...STATUS, serve: { ...STATUS.serve, device: 'CPU' } })
      expect(monRowValues(m)).toEqual(['qwen3-asr-1.7b (Q8_0)', 'Intel Xeon E5-2696 v3', '12m'])
    })
    it('an amd cpu name sheds its core-count tail', async () => {
      const m = await monitored()
      const devs = DEVICES.map((d) =>
        d.kind === 'cpu' ? { ...d, description: 'AMD Ryzen 9 7950X 16-Core Processor' } : d,
      )
      await feed(m, stateFrame({ devices: devs }))
      await feed(m, { ...STATUS, serve: { ...STATUS.serve, device: 'CPU' } })
      expect(monRowValues(m)).toEqual(['qwen3-asr-1.7b (Q8_0)', 'AMD Ryzen 9 7950X', '12m'])
    })
    it('a device name with no matching entry falls back to the raw name', async () => {
      const m = await monitored()
      await feed(m, { ...STATUS, serve: { ...STATUS.serve, device: 'CUDA9' } })
      expect(monRowValues(m)).toEqual(['qwen3-asr-1.7b (Q8_0)', 'CUDA9', '12m'])
    })

    it('an exited serve shows its error tail above the cards', async () => {
      const m = await monitored()
      await feed(m, { ...STATUS, serve: { ...STATUS.serve, phase: 'exited', uptimeSec: null, error: 'speech: io: cannot listen' } })
      const err = m.monBody.children[0] as HTMLElement
      expect(err.textContent).toContain('cannot listen')
      expect(monRowValues(m)[2]).toBe('—')
    })

    it('polls status every 2s while visible and stops at cleanup', async () => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
      const m = await mountCard()
      await feed(m, stateFrame())
      m.swMon.click()
      const statusCount = () => sentFrames(m).filter((f) => f.type === 'status').length
      expect(statusCount()).toBe(1) // one on activation
      await vi.advanceTimersByTimeAsync(2000)
      expect(statusCount()).toBe(2)
      await vi.advanceTimersByTimeAsync(6000)
      expect(statusCount()).toBe(5)
      m.cleanup()
      await vi.advanceTimersByTimeAsync(6000)
      expect(statusCount()).toBe(5)
    })
  })
})
