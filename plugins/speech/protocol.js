// speech plugin bridge: reads the daemon-managed serve from the host. The
// process itself is the Manager's (pkg/plugins): spawn, health wait, group
// teardown on daemon exit — no orphans — and restarts driven by the config
// route's args file. This module keeps no process: serveState mirrors
// host.serviceState, the Monitor's request rows come from
// host.serviceLogTail read incrementally, and host.spawn runs only the
// short-lived query processes (devices, models, pulls), which is all a
// module should ever spawn. Config frames only refresh the in-memory copy:
// the write path is the card's PUT, whose Go route renders the args file and
// hands the Manager the restart.
//
// The service log is speech's stdout+stderr merged by the Manager, so every
// line parser here tolerates foreign lines: request rows are matched by
// shape and everything else is dropped. JSON queries are collected to exit
// and extracted from the first `{` line, because ggml prints a noise line
// ahead of the JSON.
var ch = host.channel('speech')

// The one service plugin.json declares; state and log reads go by this id.
var SERVICE_ID = 'speech'

// ---- config schema: defaults and normalization (display copy; the args
// twin of this lives in the Go config route, which renders the args file)

var BACKENDS = ['auto', 'cpu', 'cuda', 'vulkan']

function deviceName(cfg) {
  if (cfg.backend === 'cpu') return 'cpu'
  if (cfg.backend === 'cuda') return 'CUDA' + (cfg.device == null ? 0 : cfg.device)
  if (cfg.backend === 'vulkan') return 'Vulkan' + (cfg.device == null ? 0 : cfg.device)
  return 'auto'
}

// ---- the model catalog (names + descs fixed; sizes/status from speech)

// CATALOG is the display list: 21 rows from the plugin's prototype. Rows the
// models JSON does not know (a future catalog, a stale binary) stay with
// sizeBytes/quant null and downloaded false rather than being hidden.
var CATALOG = [
  { name: 'qwen3-asr-0.6b', desc: '30 langs incl. zh · 22 dialects', task: 'recognition' },
  { name: 'qwen3-asr-1.7b', desc: '30 langs incl. zh · 22 dialects', task: 'recognition' },
  { name: 'nemotron-3.5-asr-streaming-0.6b', desc: '28 langs · streaming delta', task: 'recognition' },
  { name: 'nemotron-3.5-transcribe', desc: '40 langs · 30B-A4B MoE', task: 'recognition' },
  { name: 'cohere-transcribe-2.0-nano', desc: '14 langs', task: 'recognition' },
  { name: 'cohere-transcribe-2.0', desc: '14 langs', task: 'recognition' },
  { name: 'parakeet-tdt-0.6b-v3', desc: '25 European langs', task: 'recognition' },
  { name: 'reazonspeech-v2', desc: 'ja', task: 'recognition' },
  { name: 'parakeet-tdt_ctc-0.6b-ja', desc: 'ja', task: 'recognition' },
  { name: 'haas-ja-v1.0', desc: 'ja · custom vocab', task: 'recognition' },
  { name: 'haas-ja-v1.0-dialogue', desc: 'ja', task: 'recognition' },
  { name: 'klab-asr-v1.0', desc: 'ja · non-commercial', task: 'recognition' },
  { name: 'kanaria-v1.0', desc: 'ja · smallest', task: 'recognition' },
  { name: 'qwen3-tts-0.6b', desc: '9 voices incl. zh dialects', task: 'synthesis' },
  { name: 'qwen3-tts-1.7b', desc: '9 voices incl. zh dialects', task: 'synthesis' },
  { name: 'irodori-tts-v5', desc: 'ja · voice cloning', task: 'synthesis' },
  { name: 'irodori-tts-v5-mf', desc: 'ja · MF pair', task: 'synthesis' },
  { name: 'irodori-tts', desc: 'ja', task: 'synthesis' },
  { name: 'irodori-tts-mf', desc: 'ja', task: 'synthesis' },
  { name: 'irodori-tts-large', desc: 'ja · 3.4B', task: 'synthesis' },
  { name: 'drama-3', desc: '83 langs · Fish Audio', task: 'synthesis' },
]

function inCatalog(name) {
  for (var i = 0; i < CATALOG.length; i++) {
    if (CATALOG[i].name === name) return true
  }
  return false
}

// normalizeConfig repairs a stored config into the schema. Unknown keys ride
// along untouched (the card round-trips them); port/backend get their
// fallbacks; a model the catalog does not know is dropped with a log line —
// a typo must not be shown as the model in use. device is left as the number
// it is (or null): backend auto ignores it, and an out-of-range index is
// deliberately not pre-validated — serve's own startup error is the error
// surface for that, not a daemon-side guess. ttsModel is not catalog-checked
// (any synthesis name passes through; the serve aborts on a name it cannot
// load, same error surface as an unknown STT model).
function normalizeConfig(raw) {
  var c = raw && typeof raw === 'object' ? raw : {}
  var out = {}
  for (var k in c) out[k] = c[k]
  out.host = typeof c.host === 'string' && c.host ? c.host : '127.0.0.1'
  out.port =
    typeof c.port === 'number' && c.port >= 1 && c.port <= 65535 && c.port === Math.floor(c.port)
      ? c.port
      : 8084
  out.backend = BACKENDS.indexOf(c.backend) >= 0 ? c.backend : 'auto'
  out.device =
    typeof c.device === 'number' && c.device === Math.floor(c.device) && c.device >= 0
      ? c.device
      : null
  out.skipSilence = typeof c.skipSilence === 'boolean' ? c.skipSilence : true
  out.noiseRemoval = typeof c.noiseRemoval === 'boolean' ? c.noiseRemoval : false
  var m = typeof c.model === 'string' ? c.model : null
  if (m != null && !inCatalog(m)) {
    host.log('speech: unknown model ' + m + ', treating as none')
    m = null
  }
  out.model = m
  out.ttsModel = typeof c.ttsModel === 'string' ? c.ttsModel.trim() : ''
  return out
}

// ---- serve state, mirrored from the Manager

// serve is the card's view: phase off|starting|ready|exited, the model/device
// the args file runs as, the live process's start stamp, the last crash's
// error. poll points: module load, every status frame, every service frame —
// the daemon pushes service frames on each Manager state change, and the
// card's own 2s status poll drives the monitor.
var config = normalizeConfig(host.config)

// Which HF endpoint the pulls should use, or null when the probe has not
// answered yet or nothing answered. Purely in-memory: re-probed on every
// daemon start, never persisted, HF_ENDPOINT (if the user exports one)
// is deliberately not consulted here - the probe result is the decision.
var hfEndpoint = null
function probeHf() {
  var bases = ['https://huggingface.co', 'https://hf-mirror.com']
  var results = []
  var pending = bases.length
  bases.forEach(function (base) {
    var started = Date.now()
    var settled = false
    function settle(ok) {
      if (settled) return
      settled = true
      results.push({ base: base, ok: ok, ms: Date.now() - started })
      if (--pending === 0) {
        var good = results.filter(function (r) { return r.ok })
        if (!good.length) return
        good.sort(function (a, b) { return a.ms - b.ms })
        // Official wins ties: the sort is stable and it is first in bases.
        hfEndpoint = good[0].base
        // Beyond the pulls this module spawns itself, the serve fetches
        // models inside its own process (the VAD on first mount); Manager
        // children merge os.Environ(), so publishing the probe result as a
        // real environment variable makes every download honor it.
        host.setenv('HF_ENDPOINT', hfEndpoint)
      }
    }
    host.spawn({ cmd: 'curl', args: ['-m', '3', '-sI', base + '/api/models'] }).then(
      function (h) { h.onExit(function (code) { settle(code === 0) }) },
      function () { settle(false) },
    )
  })
}
probeHf()
var serve = { phase: 'off', model: null, ttsModel: null, device: null, loadedDevice: null, startedAt: null, uptimeSec: null, error: null }

// requests: the transcription rows parsed from the service log, arrival
// order, capped at 200; status frames carry the newest 20.
var requests = []
var REQUESTS_MAX = 200

// The log tail read position and a trailing partial line: nextOffset only
// ever moves forward, so a poll re-parses nothing it already saw (a rotation
// rewinds it Go-side, and the fallback tail may then repeat rows the card
// already has — rows are timestamped and capped, so that is cosmetic).
var tailOffset = 0
var tailBuf = ''

// pulls: model → {pct, rate}, the in-flight downloads (a done pull leaves).
var pulls = {}

function reply(obj) {
  ch.send(JSON.stringify(obj))
}

// serveStateOf maps one Manager state to the card's serve view. The phases
// keep their card meanings (ready green, starting amber, exited red); a
// missing binary surfaces as exited with the Manager's error, and compose
// words (pulling/no-docker/no-compose) cannot occur for this binary-shaped
// service. model/device come from the config — the args file was rendered
// from exactly it — and only while a serve is up or coming.
function serveStateOf(st) {
  var phase = 'off'
  if (st.state === 'starting' || st.state === 'pulling') phase = 'starting'
  else if (st.state === 'ready') phase = 'ready'
  else if (st.state === 'crashed' || st.state === 'missing') phase = 'exited'
  var model = null
  var ttsModel = null
  var device = null
  var startedAt = null
  if (phase === 'starting' || phase === 'ready') {
    model = config.model
    ttsModel = config.ttsModel
    device = deviceName(config)
    if (typeof st.startedAt === 'number') startedAt = st.startedAt
  }
  var up = null
  if (startedAt != null) up = Math.max(0, Math.round(Date.now() / 1000 - startedAt))
  return {
    phase: phase,
    model: model,
    ttsModel: ttsModel,
    device: device,
    loadedDevice: phase === 'starting' || phase === 'ready' ? serve.loadedDevice : null,
    startedAt: startedAt,
    uptimeSec: up,
    error: typeof st.error === 'string' ? st.error : null,
  }
}

// refreshServe re-reads the Manager's state through the host and moves the
// view; true when the view changed and a serveState push is due. An unwired
// host (tests, or the Manager gone) leaves the view untouched.
function refreshServe() {
  var st = host.serviceState(SERVICE_ID)
  if (!st || typeof st !== 'object') return false
  var next = serveStateOf(st)
  var changed = JSON.stringify(next) !== JSON.stringify(serve)
  serve = next
  return changed
}

function pushServeState() {
  reply({ type: 'serveState', serve: serve })
}

// pollLog reads the service log from where the last read stopped and parses
// the complete lines; a trailing partial line waits in the buffer for the
// rest of itself.
function pollLog() {
  var res = host.serviceLogTail(SERVICE_ID, tailOffset)
  if (!res || typeof res !== 'object') return
  if (typeof res.nextOffset === 'number') tailOffset = res.nextOffset
  tailBuf += typeof res.data === 'string' ? res.data : ''
  var i
  while ((i = tailBuf.indexOf('\n')) >= 0) {
    var line = tailBuf.slice(0, i)
    tailBuf = tailBuf.slice(i + 1)
    // Windows CRT text mode: the serve writes \r\n into the log.
    if (line.charCodeAt(line.length - 1) === 13) line = line.slice(0, -1)
    handleServeLine(line)
  }
}

// ---- service log parsing (line shapes from real 0.20.0 output)

// Request row: "17:01:13  POST /v1/audio/transcriptions    200     1.09 s of audio at …".
// GET and POST alike match; only POST /v1/audio/* rows are kept.
var REQ = /^(\d{2}:\d{2}:\d{2})\s+(GET|POST|PUT|DELETE)\s+(\S+)\s+(\d{3})(?:\s+(.*))?$/
// Transcription detail, regions optional.
var DET = /^([\d.]+) s of audio at (\d+) Hz: waited ([\d.]+) s(?:, (\d+) regions)?, (\d+) bytes of text in ([\d.]+) s$/
// Synthesis detail: "voice aiden, seed 7467155683952739: waited 0.000 s, time to first audio 0.046 s, 6.24 s of audio in 2.248 s".
var SYN = /^voice (\S+), seed (\d+): waited ([\d.]+) s, time to first audio ([\d.]+) s, ([\d.]+) s of audio in ([\d.]+) s$/
// Pull progress: "    5 MB of 39 MB, 12%, 1.2 MB/s".
var PROG = /^\s*([\d.]+) (\w+) of ([\d.]+) (\w+), (\d+)%, ([\d.]+ \w+\/s)$/
// The load banner: "  Qwen3-ASR-0.6B  recognition  CUDA1  1.22 s" — the
// device column is what --device auto actually picked, straight from the
// serve's own mouth.
var LOADED = /^\s*(\S+)\s+(recognition|synthesis|detection)\s+(\S+)\s+([\d.]+) s$/

function handleServeLine(line) {
  var l = LOADED.exec(line)
  if (l) {
    // detection is the VAD model, always on the CPU — it must not overwrite
    // the recognition/synthesis device the card is about.
    if (l[2] !== 'detection') serve.loadedDevice = l[3]
    return
  }
  var r = REQ.exec(line)
  if (!r) return
  if (r[2] === 'POST' && r[3].indexOf('/v1/audio/') === 0) {
    var req = { time: r[1], path: r[3], status: Number(r[4]) }
    var d = r[5] ? DET.exec(r[5]) : null
    if (d) {
      req.kind = 'stt'
      req.audioSec = Number(d[1])
      req.tookSec = Number(d[6])
    } else if (r[5]) {
      var s = SYN.exec(r[5])
      if (s) {
        req.kind = 'tts'
        req.audioSec = Number(s[5])
        req.tookSec = Number(s[6])
      }
    }
    requests.push(req)
    if (requests.length > REQUESTS_MAX) requests.shift()
  }
  // the health-check GET and friends are noise
}

// ---- JSON queries (devices, models) and pulls

// runQuery runs one subcommand to exit and resolves {out, code}; a missing
// binary or failed exec resolves null (the caller treats that as empty).
// The model dir the serve reads; every spawned speech child gets it too,
// so a finished pull lands where serve can use it with no symlink bridge.
function modelSpawnEnv() {
  var env = { SPEECH_MODEL_DIR: host.dataDir + '/models' }
  if (hfEndpoint) env.HF_ENDPOINT = hfEndpoint
  return { env: env }
}

function runQuery(args) {
  var bin = host.bin('speech')
  if (!bin) return Promise.resolve(null)
  return host.spawn({ cmd: bin, args: args, env: modelSpawnEnv().env }).then(
    function (h) {
      var out = ''
      h.onData(function (b) {
        out += b.toString()
      })
      return new Promise(function (resolve) {
        h.onExit(function (code) {
          resolve({ out: out, code: code })
        })
      })
    },
    function () {
      return null
    },
  )
}

// extractJSON takes the output collected to exit and returns the parsed JSON
// from the first line that starts with `{` — everything before it is ggml
// noise, and the JSON itself is one line.
function extractJSON(out) {
  var lines = out.split('\n')
  for (var i = 0; i < lines.length; i++) {
    if (lines[i].replace(/^\s+/, '').charAt(0) === '{') {
      try {
        return JSON.parse(lines.slice(i).join('\n'))
      } catch (e) {
        return null
      }
    }
  }
  return null
}

function queryDevices() {
  return runQuery(['devices', '--json']).then(function (res) {
    if (!res || res.code !== 0) {
      host.log('speech: devices query failed')
      return []
    }
    var data = extractJSON(res.out)
    if (!data || !Array.isArray(data.devices)) {
      host.log('speech: devices query: no JSON')
      return []
    }
    var out = []
    for (var i = 0; i < data.devices.length; i++) {
      var d = data.devices[i]
      if (!d || typeof d.name !== 'string') continue
      out.push({
        name: d.name,
        description: typeof d.description === 'string' ? d.description : '',
        kind: typeof d.kind === 'string' ? d.kind : '',
      })
    }
    return out
  })
}

// mergeModels joins the catalog with the models JSON by name: sizeBytes and
// downloaded come from the file whose type equals the model's (the models
// JSON's `type` names the one file that is "the model"), falling back to the
// first file; quant is that type uppercased. Rows outside the catalog are
// not shown — the catalog is the display list.
function mergeModels(list) {
  var byName = {}
  for (var i = 0; i < list.length; i++) {
    var m = list[i]
    if (m && typeof m.name === 'string') byName[m.name] = m
  }
  var out = []
  for (var j = 0; j < CATALOG.length; j++) {
    var c = CATALOG[j]
    var row = { name: c.name, desc: c.desc, task: c.task, sizeBytes: null, quant: null, downloaded: false }
    var m2 = byName[c.name]
    if (m2) {
      var files = Array.isArray(m2.files) ? m2.files : []
      var f = null
      for (var k = 0; k < files.length; k++) {
        if (files[k] && files[k].type === m2.type) {
          f = files[k]
          break
        }
      }
      if (!f && files.length) f = files[0]
      if (f) {
        if (typeof f.size === 'number') row.sizeBytes = f.size
        row.downloaded = f.fetched === true
      }
      if (typeof m2.type === 'string') row.quant = m2.type.toUpperCase()
    }
    out.push(row)
  }
  return out
}

function queryModels() {
  return runQuery(['models', '--json']).then(function (res) {
    if (!res || res.code !== 0) {
      host.log('speech: models query failed')
      return []
    }
    var data = extractJSON(res.out)
    if (!data || !Array.isArray(data.models)) {
      host.log('speech: models query: no JSON')
      return []
    }
    return mergeModels(data.models)
  })
}

// startPull downloads one model and streams its progress. A second pull for
// the same model while one runs is ignored (speech would only race itself).
function startPull(name) {
  if (pulls[name]) return
  var bin = host.bin('speech')
  if (!bin) {
    // An optimistic 0% badge with no process behind it hangs forever; the
    // done frame clears it and names the loss instead.
    reply({ type: 'pullDone', model: name, ok: false, error: 'the speech binary is missing' })
    return
  }
  pulls[name] = { pct: 0, rate: '' }
  host.spawn({ cmd: bin, args: ['pull', name], env: modelSpawnEnv().env }).then(
    function (h) {
      var buf = ''
      var out = ''
      h.onData(function (b) {
        var s = b.toString()
        out += s
        buf += s
        var i
        while ((i = buf.indexOf('\n')) >= 0) {
          var line = buf.slice(0, i)
          buf = buf.slice(i + 1)
          // A Windows CRT in text mode turns the exe's \n into \r\n; the
          // line readers below match line ends exactly, so drop the \r.
          if (line.charCodeAt(line.length - 1) === 13) line = line.slice(0, -1)
          var m = PROG.exec(line)
          if (m) {
            pulls[name] = { pct: Number(m[5]), rate: m[6] }
            reply({ type: 'pullProgress', model: name, pct: Number(m[5]), rate: m[6] })
          }
        }
      })
      h.onExit(function (code) {
        delete pulls[name]
        if (code === 0) {
          queryModels().then(function (models) {
            reply({ type: 'pullDone', model: name, ok: true, error: null, models: models })
          })
        } else {
          reply({ type: 'pullDone', model: name, ok: false, error: tailLines(out) })
        }
      })
    },
    function (e) {
      delete pulls[name]
      reply({ type: 'pullDone', model: name, ok: false, error: String((e && e.message) || e) })
    },
  )
}

// tailLines quotes the last non-empty lines of an output for an error frame.
function tailLines(out) {
  var lines = []
  var split = out.split('\n')
  for (var i = 0; i < split.length; i++) {
    var t = split[i].replace(/^\s+/, '')
    if (t) lines.push(t)
  }
  return lines.slice(-5).join('\n')
}

function pullsList() {
  var out = []
  for (var k in pulls) {
    out.push({ model: k, pct: pulls[k].pct, rate: pulls[k].rate })
  }
  return out
}

// ---- frame handlers

function sendState() {
  pollLog()
  refreshServe()
  Promise.all([queryDevices(), queryModels()]).then(function (res) {
    reply({
      type: 'state',
      config: config,
      binMissing: host.bin('speech') == null,
      devices: res[0],
      models: res[1],
      pulls: pullsList(),
      serve: serve,
      hfEndpoint: hfEndpoint,
    })
  })
}

function sendStatus() {
  pollLog()
  refreshServe()
  var reqs = requests.slice(-20)
  reply({ type: 'status', serve: serve, requests: reqs, hfEndpoint: hfEndpoint })
}

// A daemon push: the Manager moved the service. The view updates from the
// frame (it is the same shape host.serviceState answers) and the log is
// pumped, because a state change usually means lines landed with it.
function onServiceFrame(req) {
  if (!req.service || typeof req.service !== 'object') return
  var next = serveStateOf(req.service)
  var changed = JSON.stringify(next) !== JSON.stringify(serve)
  serve = next
  pollLog()
  if (changed) pushServeState()
}

// applyConfig refreshes the display copy. The write path is the card's PUT:
// its Go route renders the args file and hands the Manager the restart, so
// there is nothing to spawn or kill here — the serve view follows the
// Manager's state on the next service frame or poll.
function applyConfig(raw) {
  config = normalizeConfig(raw)
  refreshServe()
  reply({ type: 'applied', config: config, serve: serve })
}

ch.onMessage(function (m) {
  var msg
  try {
    msg = JSON.parse(m)
  } catch (e) {
    return
  }
  if (!msg || typeof msg !== 'object') return
  if (msg.type === 'init') {
    sendState()
  } else if (msg.type === 'status') {
    sendStatus()
  } else if (msg.type === 'pull') {
    if (typeof msg.model === 'string') startPull(msg.model)
  } else if (msg.type === 'config') {
    if (msg.config && typeof msg.config === 'object') applyConfig(msg.config)
  } else if (msg.type === 'service') {
    onServiceFrame(msg)
  }
})

// The load-time refresh: the Manager may have brought the serve up before
// this module booted (a daemon restart registering its own process), and the
// view must not wait for a card to open to say so.
refreshServe()
if (serve.phase !== 'off') pushServeState()
