package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The shell's app log: the APK's AppLogsBridge/GbotProcess.logBuffer contract
// (app/android/.../AppLogsBridge.kt, GbotProcess.kt appendEvent), so the
// settings page's app tab shows the same "[HH:mm:ss] message" lines on both
// shells. Go appends; the page only tails and clears (D11's pull channel).

type appLog struct {
	mu   sync.Mutex
	text string // "[HH:mm:ss] message\n" lines, one buffer like the Android StringBuffer
}

var (
	appLogs = &appLog{}
	// appLogNow is the clock seam: tests install a fixed time, nothing else.
	appLogNow = time.Now
)

const (
	appLogMaxChars  = 10000
	appLogKeepChars = 5000
)

// append adds one timestamped line. Past 10000 chars the buffer keeps its
// last 5000 chars, as Android does: the cut is char-based and may split the
// first line, which is kept on purpose so both shells truncate identically.
func (l *appLog) append(msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text += "[" + appLogNow().Format("15:04:05") + "] " + msg + "\n"
	if len(l.text) > appLogMaxChars {
		l.text = l.text[len(l.text)-appLogKeepChars:]
	}
}

// tail returns the last n lines, newline-joined; n <= 0 or an empty ring
// gives "". Newlines are trimmed at both ends before splitting (Kotlin's
// trim('\n')): a char cut can leave a leading "\n" on the buffer.
func (l *appLog) tail(n int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	content := strings.Trim(l.text, "\n")
	if n <= 0 || content == "" {
		return ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func (l *appLog) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text = ""
}

// appLogf appends one formatted line. Every writer on the capture path holds
// no other lock than this ring's when it calls.
func appLogf(format string, args ...any) {
	appLogs.append(fmt.Sprintf(format, args...))
}

// The pull channel's two page messages (web/ui/src/desktop_applog.ts): bare
// postMessages without the wails: prefix, so RawMessageHandler lands them on
// voiceHandleMessage, which dispatches them before the voice bridge.
const (
	appLogsTailType  = "app-logs-tail"
	appLogsClearType = "app-logs-clear"
)

// handleAppLogsTail answers a tail request with one ExecJS call into the
// page's installed resolver: window.__appLogs(id, text), the id echoed so a
// stale response cannot resolve a newer pull. A malformed request is logged
// and dropped: the page is read-only here, nothing is echoed back to guess at.
func handleAppLogsTail(win desktopWindow, message, origin string) {
	var req struct {
		ID int64 `json:"id"`
		N  int   `json:"n"`
	}
	if err := json.Unmarshal([]byte(message), &req); err != nil {
		appLogf("shell: bad app-logs request origin=%q", origin)
		return
	}
	win.ExecJS(appLogsJS(req.ID, appLogs.tail(req.N)))
}

// appLogsJS is the JS literal: the text is JSON-encoded, which is a valid JS
// string literal. A string always marshals, so the error is not inspected.
func appLogsJS(id int64, text string) string {
	encoded, _ := json.Marshal(text)
	return "window.__appLogs(" + strconv.FormatInt(id, 10) + "," + string(encoded) + ")"
}

// handleAppLogsClear empties the ring. No response: Android's clear() is void.
func handleAppLogsClear() {
	appLogs.clear()
	appLogf("shell: app log cleared")
}
