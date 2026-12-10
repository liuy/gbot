---
name: cua
description: Desktop automation from Repl calls via the native `cua` global — drive apps, windows, keyboard, mouse and vision on the local machine or a remote daemon.
---
# Desktop Control

Operate a desktop from Repl calls through the native `cua` global (no imports needed).
`cua.connect()` binds the machine's own desktop; `cua.connect("http://host:8765")`
binds a remote daemon's MCP streamable-HTTP endpoint (path defaults to
`/cua`). A failed connect rejects with a coded error — re-connect from fresh
state; there is no auto-reconnect and no auth parameter. Every method is
synchronous — a call blocks until it returns. One Repl call = one complete
subtask — the loop runs locally and only the summary returns.  

## API surface

### Entry

```js
cua.connect(url?)   // desktop handle {name, status, host}; url = remote daemon (path default /cua); blocks on dial
                    // dial failure → DESKTOP_UNREACHABLE; reconnect from fresh state (no auto-reconnect, no auth)
```

### Desktop (d.*)

```js
d.apps()            // running + installed: [{pid, name, running, active, kind, launch_path?, bundle_id?, last_used?}]
d.windows(o?)       // rows: {app, pid, title, window_id, on_screen, minimized, z_index, bounds}; frontmost = max z_index
                    // o: {expect, pid, app, on_screen_only} — pid exact, app case-insensitive contains; prefer filtering
                    // expect: return on row match or budget expiry; expiry throws EXPECT_TIMEOUT
d.start(target, o?) // verdict {ok, pid, name, windows[], reason?, pid_redirected?, original_pid?}; ok:false + reason when
                    // no window appears within the wait. pid = real window owner (handoff reported as pid_redirected +
                    // original_pid): drive and stop THAT pid. o: {args, startMinimized, expectWindow, aumid, launchPath,
                    // path, bundleID}; prefer path targets (bare names resolve loosely); expectWindow skips the wait but
                    // the verdict stays honest (a windowless launch = ok:false)
d.vision()          // full-screen PNG attached; orientation only (actions are window-scoped)
d.cursor()          // {x, y} — reads the system pointer (actions restore it afterwards)
d.screenSize()      // {width, height, scale_factor} — the pixel space screenshots and coordinate clicks speak
d.window(pid, wid)  // CuaWindow; fields pid, window_id; name fills with the window title on the first read
d.stop(pid, mode?)  // "close" (default): user-clicks-X on every window, ≤5s; unsaved-changes modal → refusal naming it
                    // "kill": force-terminate, unsaved state lost
```

### Window (w.*)

```js
w.tree(o?)            // THE read: indexed rows `- [12] Button "Save"`; password Edits marked; no screenshot — the cheap tier
                      // o: {query, expect, maxElements, maxDepth}; query keeps matching rows + ancestors, indexes preserved
                      // expect: return when a row matches or budget expires (⚠️ verdict in the text on expiry)
                      // a first walk right after launch can be sparse — walk again before concluding
                      // "did not answer" in the tree = the provider timed out — act by pixel or reconnect
w.vision()            // window PNG attached; frame-local (geometry checks → d.vision()); does NOT retire indexes
w.click(t, o?)        // t = index or {x, y} screenshot pixels; o: {button, count 1–3, action:"expand"}
                      // occluded elements clickable (single left/middle); right/multi-click lands on top; pointer restored after
w.type(t, text, o?)   // click-to-focus then type; plain text goes to focus; \r\n collapses to Enter; o: {button}
                      // the focus click clears selections — replacing selected text is setValue's job
w.setValue(t, v)      // writes the value into the element (sliders take a number); combos/checks/radios → click instead
w.key(k, o?)          // char or named key (enter tab escape … f1–f12); o: {modifiers, element} — element focuses first
w.hotkey(keys)        // chord in array order, modifiers first, ≥2 keys
w.scroll(dir, n?, o?) // dir up/down/left/right; n = detents 1–50 (default 3); o: {by:"line"|"page", element, {x,y}}
                      // element scrolls that element (works occluded); {x,y} = wheel point
w.zoom(x1,y1,x2,y2)   // native-resolution crop attached; corners not size; ≤500px wide; crop pixels ≠ click coordinates
                      // needs a screenshot frame (tree()-only history → NO_SCREENSHOT)
w.drag(fx,fy,tx,ty,o?)// o: {durationMs 500 max 5000, steps 20 max 200, button, modifier, fromZoom}
                      // occluded start → refusal, nothing sent; caption/border drag moves/resizes (maximized restores);
                      // browser-tab drag tears the tab off
w.toFront()           // recovery path: minimized windows refuse clicks AND capture until fronted
```

## Errors

Action failures reject with `CODE: message`; argument-shape errors are plain text.

```
DESKTOP_UNREACHABLE    — no engine / dial failed / died mid-call → reconnect, restart the subtask from a fresh observation
STALE_ELEMENT          — index predates the latest tree() → re-read, retry with a fresh index
WINDOW_GONE            — window closed → d.windows(), rebind d.window(pid, wid)
NO_OBSERVATION         — element action before any tree() on that window → read first
NO_SCREENSHOT          — coordinate action without a screenshot frame → w.vision() first
FOREGROUND_UNAVAILABLE — focus not confirmed, nothing sent → re-read, retry; w.toFront() for stubborn surfaces
UIPI_BLOCKED           — target is elevated (admin) → drive a non-elevated instance
DRIVER_TIMEOUT         — deadline exceeded → retry once, then restart the daemon on that machine
EXPECT_TIMEOUT         — d.windows({expect}) budget expired → list unfiltered, decide from fresh evidence
ACTION_UNCERTAIN       — session dropped mid-action; may or may not have applied → re-read and decide, never blind-retry
DRIVER_ERROR           — anything else, raw message → follow the message ("refusing …" → re-snapshot and retry)
```

## Behavior laws

1. **A ✅ result means issued, not applied.** Every action (`w.click/type/setValue/key/hotkey/scroll/drag`,
   `d.stop`) returns `✅ …` whether or not the UI changed. The only proof
   is a fresh read: `w.tree()` after acting and confirm the change you
   expected.
2. **Act only on your latest observation.** Indexes from an older
   `w.tree()` stop working once you take a newer one (`STALE_ELEMENT`);
   `w.vision()` does not retire them. After any action or outside
   interference, re-read before the next index action.
3. **Never poll — pass `expect` and let the call wait.** `d.start` returns a verdict:
   `ok:true` + `windows[]`, or `ok:false` + `reason` — the `pid` it returns
   is the real window owner (see the d.start row). For wait-worthy changes
   elsewhere (a dialog rendering after a click), pass `expect` — the text
   you are waiting to see — to an observation: `w.tree({expect: "Save"})`
   returns as soon as some row contains
   "Save" (case-insensitive, `|` for either) or the wait budget expired —
   on expiry the text carries `⚠️ expect not matched` with the latest tree
   attached. `d.windows({expect: "Notepad"})` returns the list once a row matches or
   throws `EXPECT_TIMEOUT`. Never write sleep/retry loops around
   observations.
4. **Cost ladder — climb only when needed.**
   `w.tree()` first: indexed text, no screenshot, and the element indexes
   you act on. `w.vision()` only for two reasons: (a) the surface is
   canvas/custom-drawn and tree rows are missing or useless, or (b) you
   need pixel coordinates — tree grabs no screenshot, so `w.click({x, y})`,
   `w.drag` and `w.zoom` refuse with `NO_SCREENSHOT` until a vision()
   establishes the frame. `w.zoom(...)` reads small text inside that frame
   (native-resolution crop). Verify with a `w.tree()` re-read when the
   surface has rows; canvas surfaces verify with a fresh `w.vision()`.

## Skeletons

Setup → observe → act → verify, one complete subtask per Repl call:

```js
// Setup — connect once; later Repl calls reuse the same handle via globalThis
const d = globalThis.d || (globalThis.d = cua.connect());
const rec = d.windows().find((x) => /Notepad/.test(x.title));
if (!rec) throw new Error("notepad window not found");
const w = d.window(rec.pid, rec.window_id);   // memoized — re-calling returns the same handle
// Observe — tree() is the cheap observation tier (vision() is the pixel tier)
const tree = w.tree();                   // rows like: - [12] Edit "editor" …
// Act — pick the index from THIS read, dispatch
const m = /\[(\d+)\] Edit "editor"/.exec(tree);
if (!m) throw new Error("no editor row in tree:\n" + tree);
w.setValue(Number(m[1]), "hello world");
// Verify — a fresh observation proves the effect (dispatched ≠ done)
const after = w.tree();
if (!after.includes("hello world")) throw new Error("setValue did not land:\n" + after);
console.log("done — verified by re-read");
```
