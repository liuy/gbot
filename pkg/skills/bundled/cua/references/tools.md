# cua API — exact surface (Repl global)

Rule 0: read this before any Repl call with `cua.*`. The global is native —
no imports, nothing to install. Every method is async — `await` every call —
except `cua.connect(url?)`'s returned handle construction `d.window(pid,
windowId)`, which is a synchronous constructor. Images (vision snapshots,
zoom crops) attach to the result automatically — nothing to save; they share
the Repl's 8-image per-execution cap.

## The invariant that governs everything

Actions resolve with `✅ …` text — **dispatched ≠ done**. That is evidence the
engine sent the operation, not proof of a UI effect. Verification is always a
fresh `w.tree()` / `w.vision()` re-read confirming the expected change
(SKILL.md behavior law 1); breaking it is the most common failure mode.

## Entry (cua.connect)

| method | returns |
| --- | --- |
| `await cua.connect()` | the local desktop handle `{name, status, host}` with the methods below — the machine's own desktop over the daemon's in-process engine. Memoized per binding: the same object every call. Gated platforms (no local engine) reject with `DESKTOP_UNREACHABLE: local cua unsupported on this platform`. Async — it dials |
| `await cua.connect(url)` | the same handle bound to a remote daemon's MCP streamable-HTTP endpoint: scheme + host from the url, path as given (default `/cua`), name = `host:port`. A dial failure rejects with `DESKTOP_UNREACHABLE` — re-connect; there is no auto-reconnect, no auth parameter |

## Desktop layer (d.*)

| method | returns |
| --- | --- |
| `await d.apps()` | running + installed apps: `[{pid, name, running, active, kind: "desktop"\|"uwp", launch_path?, last_used?}]` — `launch_path` is the canonical round-trip launch form |
| `await d.windows()` | `[{app, pid, title, window_id, on_screen, bounds{x, y, width, height}}]` — every top-level window, minimized included; the engine's own windows are omitted |
| `await d.start(target, opts?)` | **deterministic verdict** `{ok, pid, name, windows[], reason?, pid_redirected?, original_pid?}` — polls for the app's windows (default 20s) instead of returning a bare dispatch receipt; `ok:false` + `reason` when none appear. The returned `pid` is the real WINDOW OWNER's pid — Windows stubs hand off (System32\notepad.exe activates the packaged, single-instance Notepad) — and a handoff is reported as `pid_redirected:true` + `original_pid` (the pid the launch spawned); drive and stop THAT pid. Target: drive-letter/UNC path (`C:\…`, `\\…`) routes as `path`; otherwise `opts.aumid` → `opts.launchPath` → `opts.path` → the target as a bare name through Start Menu / `shell:AppsFolder` (can fuzzy-match packaged-app garbage — prefer paths). `opts`: `{args: […], startMinimized, expectWindow, resolveTimeoutMs, bundleID}` — `expectWindow:true` skips the wait but one immediate owner-resolution pass still runs: a launch owning no window at that instant is an honest `ok:false` (never `ok:true` with empty windows); default `false` waits for the windows |
| `await d.vision()` | full-screen PNG, attached automatically; resolves `undefined`. Orientation only — every action is window-scoped |
| `await d.cursor()` | the mouse pointer's position: `{x, y}` in screen points, origin top-left. Clicks/drag/wheel park-and-restore the pointer — this reads the system pointer, never your last action point |
| `await d.screenSize()` | the main display: `{width, height, scale_factor}` — physical pixels + scale; screenshots and pixel clicks speak this same physical-pixel space |
| `d.window(pid, windowId)` | a **CuaWindow** (below) — SYNC constructor, memoized per (desktop, pid, window_id); never reads on selection |
| `await d.stop(pid, mode?)` | default (`mode:"close"`): the user-clicks-X path — WM_CLOSE to every top-level window, then up to 5s for exit; the `✅` verdict text carries the window count and exit time (`{dispatched: true, detail}`). An unsaved-changes modal keeps the process alive → a refusal naming it; a windowless pid refuses with `no windows to close`. `mode:"kill"` force-terminates (`taskkill /F` equivalent — unsaved state is lost) and is the dispatched-≠-done case |

There is no sleep primitive on the cua object, on purpose: waiting is either
server-side (start resolves its windows) or a bounded poll loop with a plain
`setTimeout` promise as the interval. A blind `sleep(N)` never proves
anything — only a fresh observation does.

## Window layer (w.*)

| method | contract |
| --- | --- |
| `await w.tree(opts?)` | THE observation: header line (`window_id=… pid=… elements=… snapshot_id=sXXXXXXXX ui_tree_revision=R`) plus indexed Markdown rows (`- [12] Button "Save"`). `opts` `{query, maxElements, maxDepth}` narrow or lift budgets (defaults 250 elements / depth 25 / 1000 ms; a cut tree says so). Opts out of the screenshot — the cheap tier. Establishes the index binding; a new read replaces it and stales old indexes. Read-only — safe to poll. A freshly launched window's FIRST walk can come back sparse or empty (the app enables accessibility late) — walk again before concluding; the second read is the real one |
| `await w.vision()` | window screenshot, attached automatically; resolves `undefined`. Grabs no tree: rows and tokens of the current binding stay valid (the pixel frame refreshes). On a window never read with tree() it establishes the screenshot context but still no rows — element actions still need a tree(). Costs an image — verify with tree(), not vision() |
| `await w.click(target, opts?)` | target = element index (number from the latest tree()) or `{x, y}` delivered-screenshot pixels. `opts` `{button: "left"\|"right"\|"middle", count: 1–3 (2 = double), action: "expand"}`. Element clicks run the UIA ladder (Invoke → Toggle → Select → Expand — works occluded) then fall back to a SendInput click; `action:"expand"` is ExpandCollapse only. Returns `✅ …` text naming the route |
| `await w.type(target, text, opts?)` | element index: UIA SetFocus (real-click fallback) then SendInput typing into the bound window. Plain text goes to whatever holds focus. `opts` `{button}`. Line breaks are real Enter presses (`\r\n` collapses to one); batches of ≤16 key events. Returns `✅ Typed N char(s) …` |
| `await w.setValue(target, value)` | UIA ValuePattern write by index (RangeValue for numeric sliders — value parses as float). The reliable path for real input fields; combo boxes / check boxes / radio buttons: click instead. Returns `✅ Set AXValue on [N] …` |
| `await w.key(k, opts?)` | SendInput key press: a single character or a named key (enter, tab, escape, space, backspace, delete, insert, home, end, pageup, pagedown, up, down, left, right, f1–f12, capslock, numlock). `opts` `{modifiers: ["ctrl"\|"shift"\|"alt"\|"win"], element: N}` — element focuses first. Returns `✅ Sent <key> …` |
| `await w.hotkey(keys)` | chord in array order, modifiers first: `await w.hotkey(["ctrl", "s"])` — ≥2 keys. Returns `✅ Pressed …` |
| `await w.scroll(direction, amount?, opts?)` | direction up/down/left/right; amount in wheel detents, 1–50, default 3; `opts` `{by: "line"\|"page"` (page ×3), `element: N` (UIA ScrollPattern — works occluded) or `{x, y}` wheel point}. Returns `✅ Scrolled …` |
| `await w.zoom(x1, y1, x2, y2)` | native-resolution JPEG crop, attached automatically; corners, not a size. Region ≤500 px wide in delivered-screenshot pixels; 20% padding added per side. Needs a screenshot frame — a tree()-only history refuses with `NO_SCREENSHOT`; call `w.vision()` first. Returns summary text |
| `await w.drag(fromX, fromY, toX, toY, opts?)` | SendInput drag along the straight line, foreground delivery. Coordinates: delivered-screenshot pixels, same space as `w.click({x, y})` (the engine maps window-local→screen). `opts` `{durationMs (default 500, max 10000), steps (default 20, max 200), button: "left"\|"right"\|"middle", modifier: ["ctrl", …] (held press→release), fromZoom: true (coordinates are the last zoom crop's pixels)}`. A drag whose start point is covered by another window refuses with a "drag start not reachable" text and sends nothing. A caption/border drag moves or resizes the window itself. Returns `✅ Dragged …` |
| `await w.toFront()` | foreground the window (AttachThreadInput trick). Returns `✅ … now foreground` or a refusal when Windows kept foreground elsewhere. Recovery path only — minimized-window capture, focus-proxy surfaces; not part of the normal ladder |

## Errors

Rejections carry a stable code: `CODE: message` — the table with recovery
actions lives in SKILL.md behavior law 5. Engine refusal texts that carry no
code surface as `DRIVER_ERROR: <raw message>`; read the message: element
refusals ("refusing … IsEnabled=false …") mean re-snapshot and retry once the
element reports enabled; minimized-window refusals mean `await w.toFront()`
first.

## Behavior notes

- Read-only calls (`apps` / `windows` / `tree` / `vision` / `zoom`) replay
  once transparently if the engine restarts mid-call; mutating calls refuse
  with `ACTION_UNCERTAIN` instead — re-read state, never replay a partial
  action.
- Every call is deadline-bounded (default 180s); a wedge surfaces as
  `DRIVER_TIMEOUT`.
- Minimized windows refuse element clicks and screenshot capture (the Win32
  iconic sentinel is not a location) — `await w.toFront()` first. Off-screen
  but restored windows are fine for element actions (the engine scrolls the
  element into view).
- Windows requires no special permissions. There is no session to create,
  name, or end — isolation is the engine's invariant, not your concern.
