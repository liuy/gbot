import type { ServerMessage } from './types'
import { createTransportClient, type Channel, type TransportClient } from './transport'

type Listener = (msg: ServerMessage) => void

export type ConnState = 'connected' | 'reconnecting' | 'disconnected' | 'upgrading'

export interface WebSocketConnection {
  subscribe: (listener: Listener) => () => void
  send: (payload: object) => void
  sendBinary: (data: ArrayBuffer | Uint8Array) => void
  connected: boolean
  onStateChange: (cb: (state: ConnState) => void) => void
  reconnect: () => void
  openChannel: (name: string) => Channel
}

interface InternalState {
  listeners: Set<Listener>
  stateCbs: Set<(s: ConnState) => void>
  ws: WebSocket | null
  hub: TransportClient
  connected: boolean
  reconnectCount: number
  reconnectTimer: ReturnType<typeof setTimeout> | null
  disposed: boolean
  disableReconnect: boolean
  upgrading: boolean
  upgradeStartedAt: number
}

let state: InternalState | null = null

function createState(): InternalState {
  const s: InternalState = {
    listeners: new Set(),
    stateCbs: new Set(),
    ws: null,
    hub: null as unknown as TransportClient,
    connected: false,
    reconnectCount: 0,
    reconnectTimer: null,
    disposed: false,
    disableReconnect: false,
    upgrading: false,
    upgradeStartedAt: 0,
  }
  // The hub routes channel frames through whatever socket is current; the
  // closures read s.ws at send time like every other path here.
  s.hub = createTransportClient({
    sendText: (obj) => {
      const ws = s.ws
      if (ws && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(obj))
    },
    sendBinary: (data) => {
      const ws = s.ws
      if (ws && ws.readyState === WebSocket.OPEN) ws.send(data)
    },
  })
  return s
}

function notifyState(s: InternalState, cs: ConnState) {
  s.stateCbs.forEach(cb => cb(cs))
}

function scheduleReconnect(s: InternalState, wsUrl: string) {
  s.connected = false
  if (s.disposed) return
  if (s.reconnectTimer) clearTimeout(s.reconnectTimer)
  s.reconnectCount++
  if (s.reconnectCount > 5) {
    if (s.ws) s.ws.onclose = null
    notifyState(s, 'disconnected')
    return
  }
  notifyState(s, 'reconnecting')
  s.reconnectTimer = setTimeout(() => {
    connect(s, wsUrl)
  }, 1000)
}

// 250 ms cadence, no 5-try cap: the child inherits the port so reconnects
// succeed as soon as it serves; a hard 90 s cap bounds a daemon that is
// gone for good (rollback keeps the old process answering, so this only
// fires when there is truly nothing to come back to).
function scheduleUpgradeReconnect(s: InternalState, wsUrl: string) {
  s.connected = false
  if (s.disposed) return
  if (s.reconnectTimer) clearTimeout(s.reconnectTimer)
  if (Date.now() - s.upgradeStartedAt > 90_000) {
    s.upgrading = false
    console.info('[ws] upgrade gave up after 90s — falling back to manual retry')
    notifyState(s, 'disconnected')
    return
  }
  notifyState(s, 'upgrading')
  s.reconnectTimer = setTimeout(() => {
    connect(s, wsUrl)
  }, 250)
}

function enterUpgrade(s: InternalState) {
  if (s.upgrading) return
  s.upgrading = true
  s.upgradeStartedAt = Date.now()
  notifyState(s, 'upgrading')
}

function beginUpgrade(s: InternalState, wsUrl: string) {
  // Inline flag+timestamp without enterUpgrade's notify — the single
  // 'upgrading' notification comes from scheduleUpgradeReconnect below
  // (enterUpgrade + schedule would notify twice).
  s.upgrading = true
  s.upgradeStartedAt = Date.now()
  scheduleUpgradeReconnect(s, wsUrl)
}

function connect(s: InternalState, wsUrl: string) {
  if (s.disposed) return
  if (s.ws) {
    s.ws.onclose = null
    s.ws.onerror = null
    s.ws.onmessage = null
    try { s.ws.close() } catch { /* socket already closed */ }
  }
  const ws = new WebSocket(wsUrl)
  ws.binaryType = 'arraybuffer'
  s.ws = ws

  ws.onopen = () => {
    s.reconnectCount = 0
    if (s.upgrading) console.info('[ws] upgrade socket reconnected '
      + `after ${Math.round(Date.now() - s.upgradeStartedAt)}ms`)
    s.upgrading = false
    s.connected = true
    notifyState(s, 'connected')
  }

  ws.onclose = (ev: CloseEvent) => {
    // Channels are bound to THIS connection server-side; none survive any
    // close. Tear them down before reconnect bookkeeping so renderer
    // onclose handlers run exactly once per connection.
    s.hub.reset()
    // 1012 = service restart: enter upgrading mode (fast reconnect, no
    // error visuals) BEFORE the taken_over check — during handover a
    // reconnect may briefly land on the still-draining old process, whose
    // takeover close must not strand the client.
    if (!s.upgrading && ev.code === 1012) {
      beginUpgrade(s, wsUrl)
      return
    }
    if (s.upgrading) {
      scheduleUpgradeReconnect(s, wsUrl)
      return
    }
    // Server sends close frame with code 1000 + reason "taken_over" when
    // another client takes over this session. We must NOT auto-reconnect,
    // otherwise the two clients ping-pong fighting for the slot. Any
    // other close (1006 abnormal, etc.) is a real disconnect — reconnect.
    if (ev.code === 1000 && ev.reason === 'taken_over') {
      s.disableReconnect = true
      s.connected = false
      notifyState(s, 'disconnected')
      return
    }
    if (s.disableReconnect) return
    scheduleReconnect(s, wsUrl)
  }

  ws.onerror = () => {
    // onclose will follow and trigger reconnect.
  }

  ws.onmessage = (ev: MessageEvent) => {
    // Inbound binary frames are channel payloads ([id][bytes]); nothing
    // else consumes binary client-side.
    if (ev.data instanceof ArrayBuffer) {
      s.hub.handleServerBinary(ev.data)
      return
    }
    let msg: ServerMessage
    try {
      msg = JSON.parse(ev.data) as ServerMessage
    } catch {
      return
    }
    if (s.hub.handleServerText(msg)) return
    s.listeners.forEach((fn) => fn(msg))
  }
}

// https pages must open wss (browsers block ws:// as mixed content), e.g.
// when the wui is served through `tailscale serve` with a real certificate.
const chatWsUrl = () =>
  `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/ws/chat`

export function getConnection(): WebSocketConnection {
  if (state) return connFromState(state)
  const s = createState()
  state = s
  connect(s, chatWsUrl())
  return connFromState(s)
}

function manualReconnect() {
  if (!state) return
  state.reconnectCount = 0
  state.disableReconnect = false  // reset takeover guard — user explicitly wants back
  state.upgrading = false
  const wsUrl = chatWsUrl()
  connect(state, wsUrl)
}

// Arms upgrade mode from the settings page right after a 202, before the
// 1012 close arrives — the capsule and fast-reconnect are then already
// in place when the socket drops.
export function markUpgrading() {
  if (!state) return
  enterUpgrade(state)
}
// Exits upgrade mode without a handover: the daemon reported the attempt
// failed and keeps serving on the same socket, so the capsule must stop
// claiming "upgrading" and the page returns to its prior connection state
// (a pending reconnect timer is still a reconnect, not a disconnect).
export function failUpgrade(): void {
  if (!state || !state.upgrading) return
  state.upgrading = false
  notifyState(state, state.connected ? 'connected' : state.reconnectTimer ? 'reconnecting' : 'disconnected')
}

function connFromState(s: InternalState): WebSocketConnection {
  return {
    subscribe: (listener: Listener) => {
      s.listeners.add(listener)
      return () => {
        s.listeners.delete(listener)
      }
    },
    send: (payload: object) => {
      const ws = s.ws
      if (ws && ws.readyState === WebSocket.OPEN) {
        ws.send(JSON.stringify(payload))
      }
    },
    sendBinary: (data: ArrayBuffer | Uint8Array) => {
      const ws = s.ws
      if (ws && ws.readyState === WebSocket.OPEN) {
        ws.send(data)
      }
    },
    get connected() {
      return s.connected
    },
    onStateChange: (cb: (cs: ConnState) => void) => {
      s.stateCbs.add(cb)
    },
    reconnect: manualReconnect,
    openChannel: (name: string) => s.hub.openChannel(name),
  }
}
