---
description: "Windows desktop automation via the cua global in Repl: connect once, observe with tree(), act by element index, verify by re-reading. Per-method API reference appended below."
---
# Windows Desktop Control

Operate a Windows desktop from Repl calls through the native `cua` global
(no imports; installed only when the daemon mounted a desktop engine).
`await cua.connect()` binds the machine's own desktop; `await
cua.connect("http://host:8765")` binds a remote daemon's MCP streamable-HTTP
endpoint (path defaults to `/cua`). A failed connect rejects with a coded
error — re-connect from fresh state; there is no auto-reconnect and no auth
parameter. Every method is async: `await` each call. One Repl call = one
complete subtask — the loop runs locally and only the summary returns. State
across Repl calls lives on `globalThis` (window handles included:
`globalThis.w = d.window(pid, wid)` survives). Long waits: cap with
`// @timeout: 120000` as the first line.

## Behavior laws (always)

1. **dispatched ≠ done.** Every action (`w.click/type/setValue/key/hotkey/scroll/drag`,
   `d.stop`) resolves with a `✅ …` text — evidence the engine SENT the
   operation (`effect: "unverifiable"` says the same), never proof of a UI
   effect. The only verification is a fresh re-read: `await w.tree()` after
   acting and confirm the change you expected. No exception, no shortcuts.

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
   returned `pid` is the real window owner, not necessarily the process the
   launch spawned: Windows stubs hand off (System32\notepad.exe activates
   the packaged, single-instance Notepad), and a handoff is reported as
   `pid_redirected:true` + `original_pid` — drive and stop THAT pid.
   `{expectWindow:true}` skips the wait but one immediate owner-resolution
   pass still runs: a launch owning no window at that instant is an honest
   `ok:false`, so it is not a fire-and-forget switch for windowless
   processes (daemons). For OTHER wait-worthy changes (a dialog rendering
   after a click), poll observations in a bounded loop — cua has no sleep
   primitive on purpose:

   ```js
   let ready = null;
   for (let i = 0; i < 20 && !ready; i++) {
     await new Promise((resolve) => setTimeout(resolve, 500));
     ready = (await d.windows()).find((x) => /Untitled - Notepad/.test(x.title));
   }
   ```

4. **Cost ladder** — climb only when needed. `w.tree()` is the free tier
   (indexed text, no screenshot). `w.vision()` costs one image but sees
   canvas/custom surfaces tree misses. `w.zoom(...)` crops at native
   resolution for small text. Coordinate `w.click({x, y})` is the last
   resort for what no tree row shows.

5. **Error codes → recovery** (rejections are `CODE: message`; memorize the
   table):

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

## Short name → engine tool

The handle methods are sugar over the engine's MCP tools — same machine, one
connection. The names you call and the names in a raw MCP tools/list:

| handle method | engine tool | note |
| --- | --- | --- |
| `cua.connect(url?)` | initialize (then everything below) | no arg = local in-process; url = remote streamable-HTTP endpoint |
| `d.apps()` | `list_apps` | |
| `d.windows()` | `list_windows` | |
| `d.start(target, opts?)` | `start_app` | deterministic window verdict |
| `d.vision()` | `get_desktop_state` | full-screen screenshot read |
| `d.cursor()` | `get_cursor_position` | mouse pointer `{x, y}` |
| `d.screenSize()` | `get_screen_size` | `{width, height, scale_factor}` |
| `d.stop(pid, mode?)` | `stop_app` | |
| `d.window(pid, wid)` | — | sync constructor, no engine call |
| `w.toFront()` | `bring_to_front` | |
| `w.tree(opts?)` | `get_window_state` | the cheap tier: tree read, no screenshot |
| `w.vision()` | `get_window_state` | the same tool, screenshot read |
| `w.click(t, opts?)` | `click` | |
| `w.type(t, text)` | `type_text` (element: a focusing `click` first) | |
| `w.setValue(t, v)` | `set_value` | |
| `w.key(k, opts?)` | `press_key` | |
| `w.hotkey(keys)` | `hotkey` | |
| `w.scroll(dir, n?, opts?)` | `scroll` | |
| `w.zoom(x1, y1, x2, y2)` | `zoom` | |
| `w.drag(fx, fy, tx, ty, opts?)` | `drag` | coordinates = `w.click({x, y})` pixels |

## Windows specifics

- **Element addressing**: rows render `- [12] Button "Save"`. The number is
  the target: `await w.click(12)`. The host binds your index to the snapshot
  it came from (`element_token <snapshot_id>:N` + `ui_tree_revision` are
  handled server-side) — you never handle tokens.
- **Tree reads**: the first header line carries
  `snapshot_id=sXXXXXXXX ui_tree_revision=R`. A cut tree says so (default
  budgets: 250 elements / depth 25 / 1000 ms). Narrow with
  `{query: "Save"}` (matching rows plus ancestors, indexes preserved) or lift
  `{maxElements: 500}`. `Edit` rows mark password fields with `password`.
- **Coordinates** (`{x, y}` clicks, scroll `{x, y}`, zoom regions, drag
  from/to) are pixels of the latest delivered screenshot. `w.tree()` opts
  out of the screenshot — a tree()-only history refuses coordinate calls
  with `NO_SCREENSHOT`; call `w.vision()` first and take coordinates from
  that image. Zoom regions are max 500 px wide in that space (20% padding
  added); never derive click coordinates from inside a zoom crop (different
  resolution).
- **Input delivery is foreground SendInput**: typing, keys, and wheel front
  the target window for the transaction and restore the previous foreground
  afterwards. Element clicks try the UIA pattern ladder first (Invoke →
  Toggle → Select → Expand; works while the element is occluded) and fall
  back to a real click at the element's screen point. `w.setValue(target,
  value)` writes the UIA ValuePattern directly — prefer it for real input
  fields; for combo boxes, check boxes and radio buttons click instead (a
  value write may change shown text without the app treating it as a
  selection).
- **Keyboard**: `w.key("Enter")` goes to the bound window;
  `w.key("end", {element: 3})` focuses the element first;
  `w.key("a", {modifiers: ["ctrl"]})` or `w.hotkey(["ctrl", "s"])` for chords
  (modifiers first, ≥2 keys). Focus failures refuse with
  `FOREGROUND_UNAVAILABLE` and send nothing.
- **toFront() is a recovery path, not part of the ladder**: minimized windows
  refuse element clicks and screenshot capture — `await w.toFront()` first.
  It deliberately breaks the no-focus-steal default; use it for minimized
  recovery or surfaces that must stay foreground.
- **Window geometry is desktop-visible only**: moved/resized/maximized states
  never show in `w.vision()` (window-local frames) — verify with `d.vision()`.
  Drags on empty caption space move a restored window (or restore a maximized
  one); dragging a browser tab tears it off; caption buttons
  (minimize/maximize/restore) are tree rows — click them by index.
- **Elevated (admin) app windows refuse input** (`UIPI_BLOCKED`) — Windows
  integrity levels, not a bug.

## Skeletons (copy, adapt)

Observe → act → verify, one complete subtask per Repl call:

```js
// 1. bind the desktop and discover: [{app, pid, title, window_id, on_screen}]
const d = await cua.connect();
const wins = await d.windows();
const rec = wins.find((x) => /Notepad/.test(x.title));
if (!rec) throw new Error("notepad window not found: " + JSON.stringify(wins));
// 2. bind a window handle (sync constructor; globalThis survives calls)
globalThis.w = d.window(rec.pid, rec.window_id);
const tree = await globalThis.w.tree();
console.log(tree); // header + rows: - [12] Edit "editor" … / - [15] Button "Save" …
// 3. pick the index from THIS read (regex against rows), act on it
const m = /\[(\d+)\] Edit "editor"/.exec(tree);
if (!m) throw new Error("no editor row in tree");
// 4. dispatch, then VERIFY by re-reading — dispatched ≠ done
await globalThis.w.setValue(Number(m[1]), "hello world");
const after = await globalThis.w.tree();
if (!after.includes("hello world")) throw new Error("setValue did not land:\n" + after);
console.log("done, verified in re-read tree");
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
await w.zoom(280, 160, 420, 220);      // native-res crop to read small text
await w.vision();                      // verify with a fresh observation
```

## Scope

`cua.connect()` binds the machine's own desktop; `cua.connect(url)` binds a
remote daemon (the same sugar surface over streamable HTTP). `d.vision()`
grabs the full screen for orientation; all actions are window-scoped. The
full per-method surface is the API reference appended below.
