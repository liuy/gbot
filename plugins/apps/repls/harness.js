// apps.* — thin harness over this plugin's Open Connector MCP tools (server
// key "oc", mode:code — hidden from the LLM, reachable only through here).
//
// Deliberately thin: the only invariants this harness owns are (1) error
// visibility — every failure path throws into the js() loop, nothing is
// swallowed — and (2) envelope parsing. Business semantics (search ranking,
// action parameters, credential state) live inside Open Connector; when the
// service changes its mind, fix the skill doc, not this file.
//
// Three wire shapes arrive from tools[...]: valid-JSON results reach JS as
// real objects, non-JSON as strings (the engine mirrors JSON.parse), and
// some providers wrap the whole envelope as {text: "<json>"} — _unwrap
// accepts all three. Input-validation failures come back as plain text and
// surface verbatim; business failures carry {ok:false,error:{code,message}}
// and throw as "code: message". One deliberate non-throw: a prose payload
// inside a {text} wrapper passes through as the wrapper (see _unwrap).
//
// list() is the one method off the MCP tools: the usable-app set is the
// gateway's own /api/connections via the proxy port in the service's
// state.json — the proxy injects the admin bearer, so the GET is bare. Web
// would prefix a "[note]" line to the body on redirect, truncation or 204 —
// no longer JSON, so _unwrap throws it verbatim — but the bare 127.0.0.1
// proxy GET returns 200 with the list and triggers none of those.
//
// Defaults stay small (search 5, browse 20): results over 50k chars are
// persisted by the engine to a file-pointer string, which would strand a
// js() subtask loop with a pointer instead of data.
//
// Trust note: this file runs with full tools.* access, same trust level as
// the plugin's MCP server itself.
globalThis.apps = {
  PREFIX: "mcp__plugin_apps_oc__",

  _t(name) {
    const fn = tools[this.PREFIX + name];
    if (!fn) throw new Error("oc tool missing: " + name);
    return fn;
  },

  // Normalize one tool result to the envelope object. Plain-text (non-JSON)
  // results are thrown verbatim — they are the server's validation errors.
  //
  // The tool bridge can hand MCP text content back wrapped as {text:
  // "<json>"} instead of pre-parsed; unwrap that container first. Two honest
  // limits, both observed shapes: (1) when the boundary delivers the
  // combined {text, structuredContent} shape, structuredContent is dropped —
  // the harness has never consumed it; (2) a prose payload inside the
  // wrapper (its text field fails to parse) passes through as the wrapper
  // object rather than throwing — prose errors and prose results are
  // indistinguishable here, and passthrough beats swallowing.
  _unwrap(raw) {
    let v = raw;
    if (v && typeof v === "object" && typeof v.text === "string") {
      try {
        const inner = JSON.parse(v.text);
        if (inner && typeof inner === "object") v = inner;
      } catch (_) {
        // plain-text payload — keep the wrapper as-is
      }
    }
    if (typeof v === "string") {
      try {
        v = JSON.parse(v);
      } catch (_) {
        throw new Error(v);
      }
    }
    if (v && typeof v === "object" && v.ok === false) {
      throw new Error(v.error.code + ": " + v.error.message);
    }
    return v;
  },

  // Shared tail of every public method: unwrap the envelope, hand back its
  // data, and carry nextCursor on the returned array so the caller can page
  // without the harness owning pagination. Engine-bridged ARRAYS silently
  // drop property writes (bridged objects accept them), so when a cursor
  // must ride along an array it is re-wrapped natively first (same item
  // references, fresh container).
  async _call(name, args) {
    const v = this._unwrap(await this._t(name)(args));
    // Scalars and bare arrays (a result outside the {ok, data} envelope
    // contract) pass through untouched rather than collapsing to undefined.
    if (Array.isArray(v) || !v || typeof v !== "object") return v;
    // Not an envelope either (e.g. a provider payload like {text: "..."}):
    // reading .data here would silently collapse it to undefined.
    if (v.nextCursor === undefined && v.data === undefined) return v;
    const data = v.data;
    if (v.nextCursor === undefined || data === null || typeof data !== "object") return data;
    if (!Array.isArray(data)) {
      data.nextCursor = v.nextCursor;
      return data;
    }
    const out = data.slice();
    out.nextCursor = v.nextCursor;
    return out;
  },

  // Search actions across services; hits carry {id, description, available}.
  async search(query, service, limit = 5) {
    const args = { query, limit };
    if (service !== undefined) args.service = service;
    return this._call("search_actions", args);
  },

  // Action parameter guide: {capability, markdown}. The markdown is the
  // authority for apps.run inputs — never guess parameter shapes.
  async guide(actionId) {
    return this._call("get_action_guide", { actionId });
  },

  // Execute an action; input must follow the guide's markdown exactly.
  async run(actionId, input, connectionName) {
    // An omitted input must go as {} — the gateway's schema defaults only an
    // absent key, and the tool bridge serializes undefined as null.
    const args = { actionId, input: input === undefined ? {} : input };
    if (connectionName !== undefined) args.connectionName = connectionName;
    return this._call("execute_action", args);
  },

  // Usable apps — logged in (status "active") or no-login (virtual) — as
  // [{service, displayName}]. Every failure throws and the message says why
  // (service not ready, gateway unreachable, a malformed answer); there is
  // deliberately no fallback to the provider catalog.
  async list() {
    // Read and Web are built-ins, not oc tools, so they are checked the way
    // _t checks its tools: a missing one is an inventory problem and must not
    // be reported as "service not ready".
    const read = tools.Read;
    const web = tools.Web;
    if (!read) throw new Error("tool missing: Read");
    if (!web) throw new Error("tool missing: Web");
    let state;
    try {
      state = this._unwrap(await read({ file_path: "~/.gbot/plugins/data/apps/services/oc/state.json" }));
    } catch (e) {
      throw new Error("connector service not ready: " + (e.message || e));
    }
    if (!state || !state.proxyPort) throw new Error("connector service not ready");
    const conns = this._unwrap(
      await web({ query: "http://127.0.0.1:" + state.proxyPort + "/api/connections" }),
    );
    if (!Array.isArray(conns)) throw new Error("/api/connections returned no list: " + JSON.stringify(conns));
    return conns
      .filter((c) => c.virtual === true || c.status === "active")
      .map((c) => {
        const name = c.profile?.displayName || c.service;
        // The gateway names its virtual rows "<Provider> Public"; the card
        // drops the suffix, so the agent sees the same names.
        return { service: c.service, displayName: c.virtual === true ? name.replace(/\s+Public$/, "") : name };
      });
  },

  // Browse the full provider catalog (connected or not); long results carry
  // .nextCursor for paging.
  async browse(query, limit = 20) {
    const args = { limit };
    if (query !== undefined) args.query = query;
    return this._call("list_apps", args);
  },

  // Logged-in accounts for one service.
  async connections(service) {
    return this._call("list_connections", { service });
  },
};
