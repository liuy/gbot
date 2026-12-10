---
name: cua
description: Windows desktop automation from Repl calls via the native `cua` global — drive apps, windows, keyboard, mouse and vision on the local machine or a remote daemon.
---
# Windows Desktop Control

Operate a Windows desktop from Repl calls through the native `cua` global
(no imports; installed only when the daemon mounts a desktop engine).
`await cua.connect()` binds the machine's own desktop; `await
cua.connect("http://host:8765")` binds a remote daemon's MCP streamable-HTTP
endpoint (path defaults to `/cua`). A failed connect rejects with a coded
error — re-connect from fresh state; there is no auto-reconnect and no auth
parameter. Every method is async: `await` each call. One Repl call = one
complete subtask — the loop runs locally and only the summary returns.
State across Repl calls lives on `globalThis` (window handles included:
`globalThis.w = d.window(pid, wid)` survives). Long waits: cap with
`// @timeout: 120000` as the first line.

## Behavior laws

1. **dispatched ≠ done.** Every action (`w.click/type/setValue/key/hotkey/scroll/drag`,
   `d.stop`) resolves with a `✅ …` text — evidence the engine SENT the
   operation, never proof of a UI effect. The only verification is a fresh re-read: `await w.tree()` after
   acting and confirm the expected change.
2. **Act only on your latest observation.** Element indexes bind to exactly
   one read: your most recent `w.tree()` of that window. A new tree() read
   replaces the binding and stales the old indexes (`STALE_ELEMENT`);
   `w.vision()` does not — it refreshes the screenshot frame while rows and
   tokens stay valid. After ANY action or outside interference, re-read
   before the next index action.
3. **Start is a verdict; other waits are bounded observation loops.**
   `d.start` never returns an ambiguous receipt: it polls until the app's
   windows appear (`ok:true` + `windows[]`) or the budget expires
   (`ok:false` + `reason`) — the caller never polls after launch. The
   returned `pid` is the real window owner (stubs hand off — see the
   d.start row). For OTHER wait-worthy changes (a dialog rendering after a
   click), poll observations in a bounded loop:
   ```js
   let ready = null;
   for (let i = 0; i < 20 && !ready; i++) {
     await new Promise((resolve) => setTimeout(resolve, 500));
     ready = (await d.windows()).find((x) => /Untitled - Notepad/.test(x.title));
   }
   ```
4. **Cost ladder — climb only when needed.**
   `w.tree()` first: indexed text, no screenshot, and the element indexes
   you act on. `w.vision()` only for two reasons: (a) the surface is
   canvas/custom-drawn and tree rows are missing or useless, or (b) you
   need pixel coordinates — tree grabs no screenshot, so `w.click({x, y})`,
   `w.drag` and `w.zoom` refuse with `NO_SCREENSHOT` until a vision()
   establishes the frame. `w.zoom(...)` reads small text inside that frame
   (native-resolution crop). Verify with a `w.tree()` re-read when the
   surface has rows; canvas surfaces verify with a fresh `w.vision()`.
5. **Error codes → recovery** (action failures reject with a `CODE: message`; argument-shape errors are plain text):

   | code | meaning | recovery |
   | --- | --- | --- |
   | `DESKTOP_UNREACHABLE` | no reachable desktop: unsupported platform (local connect), dial failed, or the connection died mid-call | `await cua.connect()` again; restart the whole subtask from a fresh observation — never replay a partial action |
   | `STALE_ELEMENT` | the snapshot behind your index was replaced | `await w.tree()` again, retry with a fresh index |
   | `WINDOW_GONE` | the window was closed | `await d.windows()`, re-select with `d.window(pid, wid)` |
   | `NO_OBSERVATION` | element action before any `tree()` of that window | call `await w.tree()` first |
   | `NO_SCREENSHOT` | coordinate action with no screenshot frame (tree() grabs none) | `await w.vision()` first |
   | `FOREGROUND_UNAVAILABLE` | Windows did not confirm keyboard focus on the element; nothing was sent | re-read, retry; `await w.toFront()` for focus-hungry surfaces |
   | `UIPI_BLOCKED` | the target runs at higher integrity (elevated/admin app) | cannot be automated — drive a non-elevated instance |
   | `DRIVER_TIMEOUT` | the call exceeded its 180s deadline (engine may be wedged) | retry once, then restart the gbot daemon on that machine |
   | `ACTION_UNCERTAIN` | a mutating action was in flight when the engine dropped its session; it may or may not have applied | re-read state and decide from fresh evidence; never blind-retry |
   | `DRIVER_ERROR` | anything else; raw message verbatim | read the message: "refusing … IsEnabled=false" → re-snapshot, retry once enabled; "…minimized…" → `await w.toFront()` |

## API surface

### Entry (cua.connect)

| method | returns |
| --- | --- |
| `await cua.connect()` | the local desktop handle `{name, status, host}` — the machine's own desktop over the daemon's in-process engine. Memoized per binding. Gated platforms reject with `DESKTOP_UNREACHABLE: local cua unsupported on this platform`. Async — it dials |
| `await cua.connect(url)` | the same handle bound to a remote daemon's MCP streamable-HTTP endpoint: scheme + host from the url, path as given (default `/cua`), name = `host:port`. A dial failure rejects with `DESKTOP_UNREACHABLE` — re-connect; no auto-reconnect, no auth parameter |

### Desktop layer (d.*)

| method | returns |
| --- | --- |
| `await d.apps()` | running + installed apps: `[{pid, name, running, active, kind: "desktop"\|"uwp", launch_path?, bundle_id?, last_used?}]` — `launch_path` is the canonical round-trip launch form |
| `await d.windows()` | `[{app, pid, title, window_id, on_screen, bounds{x, y, width, height}}]` — every top-level window, minimized included; the engine's own windows are omitted |
| `await d.start(target, opts?)` | **deterministic verdict** `{ok, pid, name, windows[], reason?, pid_redirected?, original_pid?}` — polls for the app's windows (default 20s) instead of returning a bare dispatch receipt; `ok:false` + `reason` when none appear. The returned `pid` is the real WINDOW OWNER's pid — Windows stubs hand off — and a handoff is reported as `pid_redirected:true` + `original_pid` (the pid the launch spawned); drive and stop THAT pid. Target: drive-letter/UNC path (`C:\…`, `\\…`) routes as `path`; otherwise `opts.aumid` → `opts.launchPath` → `opts.path` → the target as a bare name through Start Menu / `shell:AppsFolder` (can fuzzy-match packaged-app garbage — prefer paths). `opts`: `{args: […], startMinimized, expectWindow, resolveTimeoutMs, bundleID}` — `expectWindow:true` skips the wait but one immediate owner-resolution pass still runs: a launch owning no window at that instant is an honest `ok:false` (never `ok:true` with empty windows); default `false` waits for the windows. `windows[]` rows are list_windows-shaped (pid, window_id, title, bounds, …) |
| `await d.vision()` | full-screen PNG, attached automatically; resolves `undefined`. Orientation only — every action is window-scoped |
| `await d.cursor()` | the mouse pointer's position: `{x, y}` in screen points, origin top-left. Clicks/drag/wheel park-and-restore the pointer — this reads the system pointer, never your last action point |
| `await d.screenSize()` | the main display: `{width, height, scale_factor}` — physical pixels + scale; screenshots and pixel clicks speak this same physical-pixel space |
| `d.window(pid, windowId)` | a **CuaWindow** (below) — SYNC constructor, memoized per (desktop, pid, window_id); never reads on selection |
| `await d.stop(pid, mode?)` | default (`mode:"close"`): the user-clicks-X path — WM_CLOSE to every top-level window, then up to 5s for exit; the `✅` verdict text carries the window count and exit time (`{dispatched: true, detail}`). An unsaved-changes modal keeps the process alive → a refusal naming it; a windowless pid refuses with `no windows to close`. `mode:"kill"` force-terminates (`taskkill /F` equivalent — unsaved state is lost) and is the dispatched-≠-done case |

### Window layer (w.*)

| method | contract |
| --- | --- |
| `await w.tree(opts?)` | THE observation: header line (`window_id=… pid=… elements=… snapshot_id=sXXXXXXXX ui_tree_revision=R`) plus indexed Markdown rows (`- [12] Button "Save"`). `opts` `{query, maxElements, maxDepth}` narrow or lift budgets (defaults 250 elements / depth 25 / 1000 ms; a cut tree says so); `{query}` returns matching rows plus their ancestors with indexes preserved. Password `Edit` rows are marked. Opts out of the screenshot — the cheap tier. Establishes the index binding; a new read replaces it and stales old indexes. Read-only — safe to poll. A freshly launched window's FIRST walk can come back sparse or empty (the app enables accessibility late) — walk again before concluding; the second read is the real one |
| `await w.vision()` | window screenshot, attached automatically; resolves `undefined`. Window-local frame — moved/resized/maximized geometry never shows here, verify that with `d.vision()`. Grabs no tree: rows and tokens of the current binding stay valid (the pixel frame refreshes). On a window never read with tree() it establishes the screenshot context but still no rows — element actions still need a tree(). Costs an image — verify with tree(), not vision() |
| `await w.click(target, opts?)` | target = element index (number from the latest tree()) or `{x, y}` delivered-screenshot pixels. `opts` `{button: "left"\|"right"\|"middle", count: 1–3 (2 = double), action: "expand"}`. Element clicks run the UIA ladder (Invoke → Toggle → Select → Expand — works while the element is occluded) then fall back to a real click at the element's screen point; the ladder covers left/middle single clicks only — right-click and count 2–3 go straight to SendInput and hit whatever is on top. A real click parks-and-restores the pointer around the transaction. Returns `✅ …` text naming the route |
| `await w.type(target, text, opts?)` | element index: one full real click at the element (focus by click), then SendInput typing into the bound window. Plain text goes to whatever holds focus. `opts` `{button}`. Line breaks are real Enter presses (`\r\n` collapses to one); batches of ≤16 key events. Returns `✅ Typed N char(s) …` |
| `await w.setValue(target, value)` | UIA ValuePattern write by index (RangeValue for numeric sliders — value parses as float). The reliable path for real input fields; combo boxes / check boxes / radio buttons: click instead. Returns `✅ Set AXValue on [N] …` |
| `await w.key(k, opts?)` | SendInput key press: a single character or a named key (enter, tab, escape, space, backspace, delete, insert, home, end, pageup, pagedown, up, down, left, right, f1–f12, capslock, numlock). `opts` `{modifiers: ["ctrl"\|"shift"\|"alt"\|"win"], element: N}` — element focuses first. Returns `✅ Sent <key> …` |
| `await w.hotkey(keys)` | chord in array order, modifiers first: `await w.hotkey(["ctrl", "s"])` — ≥2 keys. Returns `✅ Pressed …` |
| `await w.scroll(direction, amount?, opts?)` | direction up/down/left/right; amount in wheel detents, 1–50, default 3; `opts` `{by: "line"\|"page"` (page ×3), `element: N` (UIA ScrollPattern — works occluded) or `{x, y}` wheel point}. Returns `✅ Scrolled …` |
| `await w.zoom(x1, y1, x2, y2)` | native-resolution JPEG crop, attached automatically; corners, not a size. Region ≤500 px wide in delivered-screenshot pixels; 20% padding added per side. Crop pixels are at native resolution — never reuse them as click coordinates. Needs a screenshot frame — a tree()-only history refuses with `NO_SCREENSHOT`; call `w.vision()` first. Returns summary text |
| `await w.drag(fromX, fromY, toX, toY, opts?)` | SendInput drag along the straight line, foreground delivery. Coordinates: delivered-screenshot pixels, same space as `w.click({x, y})` (the engine maps window-local→screen). `opts` `{durationMs (default 500, max 10000), steps (default 20, max 200), button: "left"\|"right"\|"middle", modifier: ["ctrl", …] (held press→release), fromZoom: true (coordinates are the last zoom crop's pixels)}`. A drag whose start point is covered by another window refuses with a "drag start not reachable" text and sends nothing. A caption/border drag moves or resizes the window itself (a maximized window restores); dragging a browser tab tears it off. Returns `✅ Dragged …` |
| `await w.toFront()` | foreground the window (AttachThreadInput trick). Minimized windows refuse element clicks AND screenshot capture until fronted — this is the recovery path (also for focus-proxy surfaces), not part of the normal ladder. Returns `✅ … now foreground` or a refusal when Windows kept foreground elsewhere |

## Skeletons

Setup → observe → act → verify, one complete subtask per Repl call:

```js
// Setup — connect, discover the window, bind a handle
const d = await cua.connect();
const rec = (await d.windows()).find((x) => /Notepad/.test(x.title));
if (!rec) throw new Error("notepad window not found");
const w = d.window(rec.pid, rec.window_id);   // sync constructor (handles survive on globalThis across calls)
// Observe — tree() is the cheap observation tier (vision() is the pixel tier)
const tree = await w.tree();                   // rows like: - [12] Edit "editor" …
// Act — pick the index from THIS read, dispatch
const m = /\[(\d+)\] Edit "editor"/.exec(tree);
if (!m) throw new Error("no editor row in tree:\n" + tree);
await w.setValue(Number(m[1]), "hello world");
// Verify — a fresh observation proves the effect (dispatched ≠ done)
const after = await w.tree();
if (!after.includes("hello world")) throw new Error("setValue did not land:\n" + after);
console.log("done — verified by re-read");
```

Start → deterministic verdict:

```js
const d = await cua.connect();
const r = await d.start("C:\\Windows\\notepad.exe");
if (!r.ok) throw new Error("launch failed: " + r.reason);
const rec = r.windows[0];
console.log("pid=" + rec.pid + " window_id=" + rec.window_id);
```

Canvas / custom-drawn surface (tree sees nothing useful):

```js
const d = await cua.connect();
const w = d.window(4321, 777);
await w.vision();                      // screenshot attached automatically
await w.click({x: 312, y: 188});       // coordinates from THAT image
await w.zoom(280, 160, 420, 220);      // native-resolution crop to read small text
await w.vision();                      // verify with a fresh observation
```
