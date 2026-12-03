// Apps plugin bridge: the card asks for Open Connector status, this module
// answers from the admin API and normalizes it: the one /api/connections
// list split on its virtual flag, the way the agent's apps.list() splits it
// (connected = the user's credential connections, "ok" exactly on
// status:"active" and "reauth" for any other — the card shows Active only
// where the agent would use the app; noauth = the auto-generated virtual
// entries). Card and agent agree by construction.
// The gateway is the daemon's managed service: every status reads its state
// from host.serviceState, and its admin token and address exist only once the
// process is up (the token from the service env, the address from its port).
// The third-party icon catalog is single-flighted and cached
// per daemon lifetime (a failure is not cached); icons never hold or fail a
// status. host.config only pins the catalog URL and the icon wait. env never
// leaves the module; the token reaches no frame and no host.log line.
// toolsNewEnginesOnly is echoed once seen and never cleared: engines built
// before the late MCP registration keep nil for good, so a hint that went
// away would suggest /clear suffices.
var ch = host.channel('apps')

// The one service plugin.json declares; state lookups go by this id.
var SERVICE_ID = 'oc'
// The env key carrying the admin token the gateway was started with.
var SERVICE_TOKEN = 'OOMOL_CONNECT_ADMIN_TOKEN'

// The gateway's address and bearer, set from the ready service on every
// status: neither exists before the process is up.
var adminToken = null
var apiBase = ''
var catalogUrl = 'https://connector.oomol.com/public/v1/apps'
// How long a status waits for the icon catalog before answering without
// icons. The catalog is a third-party host that may be slow or blocked;
// the status must never hang on it.
var iconWaitMs = 1500
if (host.config) {
  if (typeof host.config.catalogUrl === 'string' && host.config.catalogUrl) catalogUrl = host.config.catalogUrl
  if (typeof host.config.iconWaitMs === 'number' && host.config.iconWaitMs >= 0) iconWaitMs = host.config.iconWaitMs
}

// Set by a daemon service frame when the MCP servers were registered only
// after the live engines were built; sticky for the module's lifetime (header).
var toolsNewEnginesOnly = false

function checkStatus(r, what) {
  if (r.status !== 200) throw new Error(what + ' status ' + r.status)
}

// iconUrls: service → iconUrl distilled from the public catalog. Entries
// without a usable service/iconUrl pair (the catalog has some) are skipped,
// so a row without an icon simply carries no iconUrl.
var iconUrls = null
var iconsInFlight = null
// Set when a status had to answer before the catalog landed (the rows went
// out without icons); the catalog's arrival then pushes one fresh status so
// the card repaints with them instead of waiting for the next open. A status
// still in flight when the catalog lands will carry the icons itself, so
// the push waits for no status to be in flight (statusInFlight) — a timer
// cannot do this: the in-flight status is parked on its own connections
// fetch, which the timer does not wait for.
var iconsMissed = false
var statusInFlight = 0

// normalizeName folds a catalog name to what a match is made on: the catalog's
// aliases are written by hand, so case and inner spacing ("AIFin Market") are
// noise around the one name the gateway uses.
function normalizeName(s) {
  return s.trim().toLowerCase().replace(/\s+/g, '')
}

// loadIconUrls returns the service → iconUrl map from a fresh catalog
// fetch. No Authorization header: public endpoint on a third-party host.
function loadIconUrls() {
  return host
    .fetch(catalogUrl)
    .then(function (r) {
      if (r.status !== 200) throw new Error('catalog status ' + r.status)
      var data = JSON.parse(r.body)
      // Anything but {data: [...]} is not the catalog (an error page that
      // parsed, a changed contract): fail, so it is retried rather than
      // cached as "no icons" for the daemon's lifetime.
      if (!data || !Array.isArray(data.data)) throw new Error('catalog shape: data is not an array')
      var items = data.data
      // Null-prototype: a gateway whose service is "constructor" or
      // "toString" must not inherit a function and ship it as an icon URL.
      var map = Object.create(null)
      for (var i = 0; i < items.length; i++) {
        var it = items[i]
        if (!it || typeof it.service !== 'string' || typeof it.iconUrl !== 'string' || !it.iconUrl) continue
        map[it.service] = it.iconUrl
      }
      // The upstream console matches a row to its entry by name and alias
      // too, and some gateways name the connection after the provider
      // rather than the catalog service (Wind's entry is "wind", its
      // connection "aifinmarket"), so a service-only lookup misses the
      // icon. Aliases restore that match under a prefixed key, and only as
      // a fallback: the service key is the authority. Aliases are written in
      // a second pass so that guard sees every service key regardless of
      // catalog order; an alias that lands on a service key, or on an alias
      // an earlier entry already claimed, is dropped.
      for (var i2 = 0; i2 < items.length; i2++) {
        var it2 = items[i2]
        if (!it2 || typeof it2.service !== 'string' || typeof it2.iconUrl !== 'string' || !it2.iconUrl) continue
        if (!Array.isArray(it2.searchAliases)) continue
        for (var j = 0; j < it2.searchAliases.length; j++) {
          var alias = it2.searchAliases[j]
          if (typeof alias !== 'string') continue
          var name = normalizeName(alias)
          if (map['alias:' + name] || map[name]) continue
          map['alias:' + name] = it2.iconUrl
        }
      }
      return map
    })
}

// iconsOnce is the single-flight+cache for the icon catalog: concurrent
// status frames share one fetch; after a success every later status reads the
// cache for free. It rejects on failure like any fetch; whether that matters
// is the caller's call (for the status path it never does).
function iconsOnce() {
  if (iconUrls) return Promise.resolve(iconUrls)
  if (!iconsInFlight) {
    iconsInFlight = loadIconUrls()
      .then(function (map) {
        iconUrls = map
        iconsInFlight = null
        if (iconsMissed && statusInFlight === 0 && Object.keys(map).length) {
          iconsMissed = false
          sendStatus()
        }
        return map
      })
      .catch(function (e) {
        iconsInFlight = null
        throw e
      })
  }
  return iconsInFlight
}

// withIcon copies the catalog's iconUrl onto a row when it has one. Rows
// are fresh objects, and a row without an icon carries no iconUrl key at
// all — the card branches on its presence. The service key is tried exact
// first and the normalized alias only after it, so a row is never pulled
// onto another entry's icon by a name that merely resembles its service.
function withIcon(item, icons) {
  if (!icons) return item
  var url = icons[item.service] || icons['alias:' + normalizeName(item.service)]
  if (url) item.iconUrl = url
  return item
}

function reply(obj) {
  ch.send(JSON.stringify(obj))
}

// refreshService reads the managed service's current state from the host.
// Unwired or untracked reads as starting: the Manager reports the same for a
// service it has not heard of yet, and either way the answer is "wait".
function refreshService() {
  var s = host.serviceState(SERVICE_ID)
  if (!s || typeof s !== 'object') return { id: SERVICE_ID, state: 'starting' }
  return s
}

// cardView is the service as the card may see it: env stays here, it holds
// the admin token. Zero ports and an empty error are omitted like on the Go side.
function cardView(s) {
  var v = { id: s.id || SERVICE_ID, state: s.state }
  if (s.hostPort) v.hostPort = s.hostPort
  if (s.proxyPort) v.proxyPort = s.proxyPort
  if (s.error) v.error = s.error
  return v
}

// serviceError names the card's state for a managed service that is not
// ready: the daemon will bring the pending ones up by itself, the others
// need the user.
function serviceError(state) {
  if (state === 'crashed' || state === 'no-docker' || state === 'no-compose') return 'service_unavailable'
  if (state === 'missing') return 'service_missing'
  return 'service_pending'
}

// replyStatus stamps a status answer with what places it — the service as
// the card may see it — and the sticky tools flag.
function replyStatus(obj, service) {
  var out = { type: 'status', service: cardView(service) }
  Object.assign(out, obj)
  if (toolsNewEnginesOnly) out.toolsNewEnginesOnly = true
  reply(out)
}

function sendStatus() {
  statusInFlight++
  var done = function (obj, service) {
    statusInFlight--
    replyStatus(obj, service)
  }
  var service = refreshService()
  if (service.state !== 'ready') {
    done({ error: serviceError(service.state) }, service)
    return
  }
  var frame = {}
  var env = service.env || {}
  adminToken = env[SERVICE_TOKEN]
  apiBase = 'http://127.0.0.1:' + service.hostPort
  // No console URL on the wire: the card derives the console address from
  // service.proxyPort and the page's own host (the proxy listens on every
  // interface, so a loopback literal would be wrong for a remote browser).
  var headers = { Authorization: 'Bearer ' + adminToken }
  var connections = host
    .fetch(apiBase + '/api/connections', { headers: headers })
    .then(function (r) {
      checkStatus(r, 'connections')
      return JSON.parse(r.body)
    })
  Promise.all([
    connections,
    // Decoration only, and never on the critical path: a slow or blocked
    // catalog resolves to "no icons" after iconWaitMs while its fetch keeps
    // running — a success still fills the cache, so the next status carries
    // the icons; a failure leaves the cache empty for the retry.
    Promise.race([
      iconsOnce(),
      new Promise(function (resolve) {
        setTimeout(function () { resolve(null) }, iconWaitMs)
      }),
    ]).catch(function (e) {
      host.log('apps icon catalog failed: ' + e)
      return null
    }),
  ])
    .then(function (res) {
      var connected = []
      var noauth = []
      var entries = res[0]
      // The race may have timed out just before the catalog landed: the
      // cache is good enough, no need to answer bare and push again.
      var icons = res[1] || iconUrls
      // A 200 that is not the list (an error envelope, a proxy page) is an
      // outage, not "nothing connected": the catch below names it so.
      if (!Array.isArray(entries)) throw new Error('/api/connections returned no list')
      for (var i = 0; i < entries.length; i++) {
        var e = entries[i]
        if (!e || typeof e.service !== 'string') continue
        var name = (e.profile && e.profile.displayName) || e.service
        // Virtual entries (no_auth defaults, marketplace) are auto-generated
        // by Open Connector: they are the no-login group. Everything else is
        // one of the user's credential connections. The gateway names its
        // virtual rows "<Provider> Public"; the group header already says
        // no-login, so the suffix is dropped here.
        if (e.virtual === true) {
          noauth.push(
            withIcon({ service: e.service, name: name.replace(/\s+Public$/, '') }, icons)
          )
          continue
        }
        connected.push(
          withIcon(
            {
              service: e.service,
              name: name,
              state: e.status === 'active' ? 'ok' : 'reauth',
            },
            icons
          )
        )
      }
      frame.connected = connected
      frame.noauth = noauth
      iconsMissed = !icons && (connected.length + noauth.length > 0)
      done(frame, service)
    })
    .catch(function (e) {
      host.log('apps status failed: ' + e)
      done(Object.assign({}, frame, { error: 'gateway_unreachable' }), service)
    })
}

// A daemon push: the service moved. ready is answered like a status request
// (the frame carries no env, so the state is re-read); anything else is the
// pending answer straight away, so the card repaints while the pull runs.
function onServiceFrame(req) {
  if (req.toolsNewEnginesOnly) toolsNewEnginesOnly = true
  if (!req.service || typeof req.service !== 'object') return
  if (req.service.state === 'ready') sendStatus()
  else replyStatus({ error: serviceError(req.service.state) }, req.service)
}

ch.onMessage(function (m) {
  var req
  try {
    req = JSON.parse(m)
  } catch (e) {
    return
  }
  if (!req) return
  if (req.type === 'status') sendStatus()
  else if (req.type === 'service') onServiceFrame(req)
})
