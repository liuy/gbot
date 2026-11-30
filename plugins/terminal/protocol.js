// Terminal plugin bridge: routes the card's JSON frames to the one bash
// session it spawns through host.spawn — one host channel for the plugin,
// one session at a time for the card's lifetime. The session exists from
// its open frame (proc still pending) until exit, error, kill or channel
// close; frames that need a session are dropped without one, and so is a
// second open while one is pending or live.
//
// pty output is binary and the channel carries JSON text, so bytes travel
// base64 inside out frames; input is text (xterm onData) and goes as-is.
// The card runs the show (resize, closing itself on exit): this file only
// keeps the session alive for as long as the card is mounted, and kills it
// when the channel closes — the card's ✕.
var ch = host.channel('terminal')
// The card's session: { proc } from its open frame until it ends; proc is
// null until the spawn resolves. s === null means nothing is going on.
var s = null
function send(o) {
  ch.send(JSON.stringify(o))
}
function open(cols, rows) {
  if (s) return
  var cur = { proc: null }
  s = cur
  host.spawn({ cmd: 'bash', pty: true, cols: cols, rows: rows }).then(
    function (h) {
      // The card may have closed (or killed) while the spawn was in flight.
      // The process exists and nothing else holds it: kill it here or it
      // leaks, and announce nothing to whoever binds next.
      if (s !== cur) {
        h.kill()
        return
      }
      cur.proc = h
      // Everything below is dropped once the session is over (s !== cur):
      // a closed card's late bytes or exit would otherwise land on the
      // next card to bind this channel.
      h.onData(function (b) {
        if (s === cur) send({ type: 'out', data: b.toString('base64') })
      })
      h.onExit(function (code) {
        if (s !== cur) return
        s = null
        send({ type: 'exit', code: code })
      })
      send({ type: 'ready', pty: h.pty === true })
    },
    function (e) {
      if (s !== cur) return
      s = null
      send({ type: 'error', error: String((e && e.message) || e) })
    },
  )
}
ch.onMessage(function (m) {
  var msg
  try {
    msg = JSON.parse(m)
  } catch (e) {
    return
  }
  if (!msg || typeof msg !== 'object') return
  if (msg.type === 'open') {
    open(msg.cols, msg.rows)
    return
  }
  // No session: nothing to act on.
  if (!s) return
  if (msg.type === 'kill') {
    // Ends the session at once, spawn pending or not — the resolve above
    // then kills the process instead of announcing ready — and no exit
    // follows: the card asked for the end and is done with it.
    var h = s.proc
    s = null
    if (h) h.kill()
    return
  }
  if (!s.proc) return
  if (msg.type === 'in') {
    if (typeof msg.data === 'string') s.proc.write(msg.data)
    return
  }
  if (msg.type === 'resize') {
    // A hidden or mid-layout card can measure 0; the pty has no such size.
    if (msg.cols > 0 && msg.rows > 0) s.proc.resize(msg.cols, msg.rows)
  }
})
ch.onClose(function () {
  // A closed channel is a dead card: kill what it left; the next client
  // starts from zero.
  if (!s) return
  var h = s.proc
  s = null
  if (h) h.kill()
})
