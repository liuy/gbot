package tui

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// quitNoticeText is the quit hint's plain text; rendered it is dim ghost text
// appended inside the input row, right after the cursor.
const quitNoticeText = "Press Ctrl+C again to quit"

// quitKey is the idle Ctrl+C key message.
var quitKey = tea.KeyMsg{Type: tea.KeyCtrlC}

// isQuitCmd reports whether cmd is tea.Quit. It executes cmd, so only call it
// where a quit is expected: the notice's expiry tick would block for its
// whole window.
func isQuitCmd(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

// nextBubbleMsg runs cmd in the background and advances the fake clock until
// cmd has produced its message. Bubble-only: outside a bubble the clock never
// moves and this blocks for real.
func nextBubbleMsg(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	ch := make(chan tea.Msg, 1)
	go func() { ch <- cmd() }()
	synctest.Wait()
	return <-ch
}

// quitNoticeArmed reports whether the quit notice is showing.
func quitNoticeArmed(a *App) bool { return !a.quitNoticeAt.IsZero() }

// ---------------------------------------------------------------------------
// /quit and /exit
// ---------------------------------------------------------------------------

func TestSlashCommand_QuitAndExitRegistered(t *testing.T) {
	t.Parallel()
	want := map[string]CommandDef{
		"quit": {Description: "Quit gbot", HasArgs: false},
		"exit": {Description: "Quit gbot (alias of /quit)", HasArgs: false},
	}
	r := NewCommandRegistry()
	for name, def := range want {
		gotDef, ok := r.getCommandDef(name)
		if !ok {
			t.Errorf("builtin %q missing from the registry", name)
			continue
		}
		if gotDef != def {
			t.Errorf("getCommandDef(%q) = %+v, want %+v", name, gotDef, def)
		}
		if !slices.Contains(r.AllCommands(), name) {
			t.Errorf("AllCommands() missing %q: %v", name, r.AllCommands())
		}
	}
}

func TestSlashCommand_QuitAndExitNeverReachEngine(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"/quit", "/exit"} {
		mp := &tuiMockProvider{}
		app := newTestApp(mp)
		app.width = 80
		app.height = 24
		app.input.SetValue(text)

		_, cmd := app.Update(tea.KeyMsg{Type: tea.KeyEnter})

		if !isQuitCmd(cmd) {
			t.Errorf("%s + Enter must return tea.Quit, got cmd=%v", text, cmd)
		}
		if app.repl.IsStreaming() {
			t.Errorf("%s must not start a query", text)
		}
		if n := len(app.engine.Messages()); n != 0 {
			t.Errorf("%s reached the engine: %d message(s)", text, n)
		}
		if mp.index != 0 {
			t.Errorf("%s reached the provider: Stream called %d time(s)", text, mp.index)
		}
		if got := app.input.Value(); got != "" {
			t.Errorf("input after %s = %q, want it cleared", text, got)
		}
	}
}

func TestSlashCommand_QuitAndExitMidStream(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"/quit", "/exit"} {
		app := newTestApp(&tuiMockProvider{})
		app.width = 80
		app.height = 24
		app.repl.StartStreamingForTest()
		app.input.SetValue(text)

		_, cmd := app.Update(tea.KeyMsg{Type: tea.KeyEnter})

		if !isQuitCmd(cmd) {
			t.Errorf("%s + Enter mid-stream must return tea.Quit, got cmd=%v", text, cmd)
		}
		if got := app.input.Value(); got != "" {
			t.Errorf("input after mid-stream %s = %q, want it cleared", text, got)
		}
	}
}

// The /quit /exit dispatch clears an armed quit notice before quitting — the
// notice must not survive into teardown.
func TestSlashCommand_QuitClearsArmedNotice(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"/quit", "/exit"} {
		app := newTestApp(&tuiMockProvider{})
		app.width = 80
		app.height = 24
		app.Update(quitKey)
		if !quitNoticeArmed(app) {
			t.Fatal("first idle Ctrl+C must arm the quit notice")
		}
		app.input.SetValue(text)

		_, cmd := app.Update(tea.KeyMsg{Type: tea.KeyEnter})

		if !isQuitCmd(cmd) {
			t.Errorf("%s must quit, got cmd=%v", text, cmd)
		}
		if quitNoticeArmed(app) {
			t.Errorf("%s must clear the armed quit notice", text)
		}
	}
}

// Builtins other than quit/exit must NOT take the pre-streaming dispatch
// path: mid-stream they fall to the enqueue swallow (input kept as typed,
// nothing dispatched), never to the command handler.
func TestSubmitRepl_MidStreamNonQuitBuiltinNotPreDispatched(t *testing.T) {
	t.Parallel()
	app := newTestApp(&tuiMockProvider{})
	app.width = 80
	app.height = 24
	app.repl.StartStreamingForTest()
	app.input.SetValue("/clear")

	_, cmd := app.Update(tea.KeyMsg{Type: tea.KeyEnter})

	if got := app.input.Value(); got != "/clear" {
		t.Errorf("mid-stream /clear must be swallowed with the input kept, got input %q", got)
	}
	if cmd != nil {
		t.Errorf("mid-stream /clear must not dispatch (cmd=%v)", cmd)
	}
}

func TestCompletions_QuitAndExitInDropdown(t *testing.T) {
	t.Parallel()
	cases := []struct {
		typed string
		want  []Completion
	}{
		{"/qui", []Completion{{Name: "quit", Description: "Quit gbot", HasArgs: false}}},
		{"/exi", []Completion{{Name: "exit", Description: "Quit gbot (alias of /quit)", HasArgs: false}}},
	}
	for _, tc := range cases {
		app := newTestApp(&tuiMockProvider{})
		app.width = 80
		app.height = 24
		app.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(tc.typed)})

		if !app.completions.Visible() {
			t.Errorf("typing %s must show the completion dropdown", tc.typed)
			continue
		}
		if got := app.completions.Items(); !slices.Equal(got, tc.want) {
			t.Errorf("dropdown for %s = %+v, want %+v", tc.typed, got, tc.want)
		}

		// Enter on a HasArgs=false entry executes it straight away.
		_, cmd := app.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if !isQuitCmd(cmd) {
			t.Errorf("Enter on the %s dropdown entry must return tea.Quit, got cmd=%v", tc.typed, cmd)
		}
		if got := app.input.Value(); got != "" {
			t.Errorf("input after accepting %s = %q, want it cleared", tc.typed, got)
		}
	}
}

// ---------------------------------------------------------------------------
// Ctrl+C quit notice
// ---------------------------------------------------------------------------

func TestApp_CtrlC_FirstPressShowsQuitNotice(t *testing.T) {
	t.Parallel()
	app := newTestApp(&tuiMockProvider{})
	app.width = 80
	app.height = 24

	_, cmd := app.Update(quitKey)

	if cmd == nil {
		t.Error("first idle Ctrl+C must return a command (the notice's expiry tick)")
	}
	if app.repl.IsStreaming() {
		t.Error("first idle Ctrl+C must not start streaming")
	}
	view := app.View()
	// The hint is ghost text inside the input row: prompt, cursor, then the
	// dim hint on the same line.
	want := renderedPrompt + mainCursorStyle.Render(" ") + styleDim.Render(quitNoticeText)
	if !strings.Contains(view, want) {
		t.Errorf("View must show the quit hint inline after the cursor; want %q in:\n%s", want, view)
	}
	if n := strings.Count(view, quitNoticeText); n != 1 {
		t.Errorf("quit hint rendered %d time(s), want 1", n)
	}
}

// A draft in the box keeps the quit window live but hides the ghost text —
// inline dim text after real input would read as part of the command.
func TestApp_CtrlC_DraftHidesHintKeepsWindow(t *testing.T) {
	t.Parallel()
	app := newTestApp(&tuiMockProvider{})
	app.width = 80
	app.height = 24
	app.input.SetValue("draft")

	app.Update(quitKey)

	if !quitNoticeArmed(app) {
		t.Error("Ctrl+C with a draft must still arm the quit window")
	}
	if view := app.View(); strings.Contains(view, quitNoticeText) {
		t.Errorf("View must not show the ghost hint behind a draft, got:\n%s", view)
	}
	if got := app.input.Value(); got != "draft" {
		t.Errorf("first Ctrl+C must keep the input text, got %q", got)
	}
}

func TestApp_CtrlC_NoNoticeBeforeAnyPress(t *testing.T) {
	t.Parallel()
	app := newTestApp(&tuiMockProvider{})
	app.width = 80
	app.height = 24
	if view := app.View(); strings.Contains(view, quitNoticeText) {
		t.Errorf("View must not show the quit notice before a Ctrl+C press, got:\n%s", view)
	}
}

// Back-to-back presses: the legacy double press still quits and takes the
// notice with it.
func TestApp_CtrlC_SecondPressBackToBackQuits(t *testing.T) {
	t.Parallel()
	app := newTestApp(&tuiMockProvider{})
	app.width = 80
	app.height = 24
	app.Update(quitKey)

	_, cmd := app.Update(quitKey)

	if !isQuitCmd(cmd) {
		t.Errorf("second Ctrl+C right after the first must return tea.Quit, got cmd=%v", cmd)
	}
	if view := app.View(); strings.Contains(view, quitNoticeText) {
		t.Errorf("View must not show the quit notice once the quitting press landed, got:\n%s", view)
	}
}

// The user's own case: pressing "again" at 1.5s is inside the 3s window.
func TestApp_CtrlC_SecondPressWithinWindowQuits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newTestApp(&tuiMockProvider{})
		app.width = 80
		app.height = 24
		app.Update(quitKey)
		if !quitNoticeArmed(app) {
			t.Fatal("first idle Ctrl+C must arm the quit notice")
		}

		time.Sleep(1500 * time.Millisecond)
		_, cmd := app.Update(quitKey)

		if !isQuitCmd(cmd) {
			t.Errorf("second Ctrl+C at 1.5s must return tea.Quit, got cmd=%v", cmd)
		}
		if quitNoticeArmed(app) {
			t.Error("the quitting press must clear the quit notice")
		}
	})
}

func TestApp_CtrlC_WindowIsThreeSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if quitNoticeTimeout != 3*time.Second {
			t.Errorf("quitNoticeTimeout = %v, want 3s", quitNoticeTimeout)
		}
		cases := []struct {
			elapsed time.Duration
			quits   bool
		}{
			{quitNoticeTimeout - time.Millisecond, true},
			{quitNoticeTimeout + time.Millisecond, false},
		}
		for _, tc := range cases {
			app := newTestApp(&tuiMockProvider{})
			app.width = 80
			app.height = 24
			app.Update(quitKey)
			time.Sleep(tc.elapsed)
			_, cmd := app.Update(quitKey)

			if tc.quits {
				if !isQuitCmd(cmd) {
					t.Errorf("second Ctrl+C %v after the first must quit, got cmd=%v", tc.elapsed, cmd)
				}
				continue
			}
			// Past the window the press is a first press again: the notice is
			// re-armed and a fresh tick is scheduled instead of a quit.
			if msg, isTick := nextBubbleMsg(cmd).(quitNoticeExpireMsg); !isTick || msg.gen != 2 {
				t.Errorf("second Ctrl+C %v after the first must re-arm the notice (tick gen 2), got %#v", tc.elapsed, msg)
			}
			if !quitNoticeArmed(app) {
				t.Errorf("second Ctrl+C %v after the first must keep the quit notice armed", tc.elapsed)
			}
		}
	})
}

// The promise on screen lasts exactly as long as the quit window: at the
// window's last instant the notice is still up and the press still quits.
func TestApp_CtrlC_NoticeAndWindowShareTheirBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newTestApp(&tuiMockProvider{})
		app.width = 80
		app.height = 24
		app.Update(quitKey)

		time.Sleep(quitNoticeTimeout)

		if view := app.View(); !strings.Contains(view, quitNoticeText) {
			t.Errorf("at exactly the window end the notice must still show (the tick has not been processed yet), got:\n%s", view)
		}
		_, cmd := app.Update(quitKey)
		if !isQuitCmd(cmd) {
			t.Errorf("second Ctrl+C at exactly the window end must quit, got cmd=%v", cmd)
		}
	})
}

func TestApp_CtrlC_ExpiryTickClearsNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newTestApp(&tuiMockProvider{})
		app.width = 80
		app.height = 24
		model, cmd := app.Update(quitKey)
		if cmd == nil {
			t.Fatal("first idle Ctrl+C must return the expiry tick cmd")
		}
		if m, ok := model.(*App); !ok || m != app {
			t.Errorf("Update must return the same App, got %#v", model)
		}
		gen := app.quitNoticeGen
		armedAt := app.quitNoticeAt

		wantTick := quitNoticeExpireMsg{gen: gen}

		msg := nextBubbleMsg(cmd)

		if msg != wantTick {
			t.Errorf("expiry tick = %#v, want %#v", msg, wantTick)
		}
		if elapsed := time.Since(armedAt); elapsed != quitNoticeTimeout {
			t.Errorf("expiry tick fired %v after arming, want exactly %v", elapsed, quitNoticeTimeout)
		}
		if !quitNoticeArmed(app) {
			t.Fatal("the notice must stay armed until the tick is processed")
		}

		app.Update(msg)

		if quitNoticeArmed(app) {
			t.Error("the expiry tick must clear the quit notice")
		}
		if view := app.View(); strings.Contains(view, quitNoticeText) {
			t.Errorf("View must not show the quit notice after the expiry tick, got:\n%s", view)
		}
	})
}

// A tick still in flight when a later press re-arms the notice (the event
// loop can deliver it after that press) belongs to the old arming.
func TestApp_CtrlC_StaleExpiryTickKeepsNewerNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newTestApp(&tuiMockProvider{})
		app.width = 80
		app.height = 24
		_, firstTick := app.Update(quitKey)
		staleGen := app.quitNoticeGen

		time.Sleep(quitNoticeTimeout + time.Millisecond)
		app.Update(quitKey)
		newGen := app.quitNoticeGen
		if newGen != staleGen+1 {
			t.Fatalf("re-arming generation = %d, want %d", newGen, staleGen+1)
		}

		app.Update(nextBubbleMsg(firstTick))

		if !quitNoticeArmed(app) {
			t.Fatal("a stale expiry tick must not clear the newer quit notice")
		}
		if view := app.View(); !strings.Contains(view, quitNoticeText) {
			t.Errorf("View must still show the re-armed quit notice after a stale tick, got:\n%s", view)
		}

		app.Update(quitNoticeExpireMsg{gen: newGen})

		if quitNoticeArmed(app) {
			t.Error("the current generation's expiry tick must clear the quit notice")
		}
	})
}

// Overlays swallow unknown messages, so the expiry tick can be dropped. The
// notice must still not outlive its window.
func TestApp_CtrlC_NoticeExpiresEvenWhenTickIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newTestApp(&tuiMockProvider{})
		app.width = 80
		app.height = 24
		app.Update(quitKey)

		time.Sleep(quitNoticeTimeout + time.Millisecond)

		if view := app.View(); strings.Contains(view, quitNoticeText) {
			t.Errorf("the quit notice must not outlive its window, got:\n%s", view)
		}
	})
}

func TestApp_CtrlC_StreamingCancelDoesNotArmQuit(t *testing.T) {
	t.Parallel()
	app := newTestApp(&tuiMockProvider{})
	app.repl.StartStreamingForTest()
	app.spinner.Start()

	_, cmd := app.Update(quitKey)

	if cmd != nil {
		t.Errorf("streaming Ctrl+C is the cancel path and must return no command, got cmd=%v", cmd)
	}
	if app.repl.IsStreaming() {
		t.Error("streaming Ctrl+C must cancel the stream")
	}
	if quitNoticeArmed(app) {
		t.Error("streaming Ctrl+C must not arm the quit notice")
	}
	if app.doublePress.IsPending() {
		t.Error("streaming Ctrl+C must not arm the shared DoublePress state (Esc's window)")
	}
}

// After a streaming cancel the next idle press is a first press: it shows the
// notice instead of quitting.
func TestApp_CtrlC_IdlePressAfterStreamingCancelIsFirstPress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newTestApp(&tuiMockProvider{})
		app.width = 80
		app.height = 24
		app.repl.StartStreamingForTest()
		app.Update(quitKey)

		_, cmd := app.Update(quitKey)

		if msg, isTick := nextBubbleMsg(cmd).(quitNoticeExpireMsg); !isTick || msg.gen != 1 {
			t.Errorf("idle Ctrl+C right after a streaming cancel must arm the notice (tick gen 1), got %#v", msg)
		}
		if !quitNoticeArmed(app) {
			t.Error("idle Ctrl+C right after a streaming cancel must arm the quit notice")
		}
	})
}

// ---------------------------------------------------------------------------
// Esc double press keeps the shared 800ms window
// ---------------------------------------------------------------------------

func TestApp_Escape_DoublePressWindowIs800ms(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if doublePressTimeout != 800*time.Millisecond {
			t.Errorf("doublePressTimeout = %v, want 800ms", doublePressTimeout)
		}
		cases := []struct {
			elapsed   time.Duration
			wantKills int
		}{
			{doublePressTimeout - time.Millisecond, 1},
			{doublePressTimeout + time.Millisecond, 0},
		}
		for _, tc := range cases {
			kills := 0
			app := newTestApp(&tuiMockProvider{})
			app.SetKillAllFn(func() { kills++ })
			app.Update(tea.KeyMsg{Type: tea.KeyEscape})
			time.Sleep(tc.elapsed)
			app.Update(tea.KeyMsg{Type: tea.KeyEscape})

			if kills != tc.wantKills {
				t.Errorf("second Esc %v after the first: killAll called %d time(s), want %d", tc.elapsed, kills, tc.wantKills)
			}
		}
	})
}

// The blurred-input branch of the hint is unreachable in production (nothing
// blurs the main input), so pin it directly or its condition mutates away.
func TestApp_CtrlC_BlurredInputHidesHint(t *testing.T) {
	t.Parallel()
	app := newTestApp(&tuiMockProvider{})
	app.width = 80
	app.height = 24
	app.input.Blur()

	app.Update(quitKey)

	if !quitNoticeArmed(app) {
		t.Error("Ctrl+C with a blurred input must still arm the quit window")
	}
	if view := app.View(); strings.Contains(view, quitNoticeText) {
		t.Errorf("View must not show the ghost hint behind a blurred input, got:\n%s", view)
	}
}
