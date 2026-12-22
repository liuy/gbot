package plugins

import (
	"fmt"
	"log/slog"
	"os"
	"sync"
)

// serviceLogMaxBytes caps service.log before it rotates to service.log.1.
const serviceLogMaxBytes = 1 << 20

// serviceLogTailBytes is the log excerpt a crashed state carries.
const serviceLogTailBytes = 400

// cappedLog is one service's stdout+stderr sink: appends to path, rotates to
// path+".1" (one previous generation) at max bytes, and never fails a write
// once open. The spawn hands the file descriptor itself to the child, so the
// child's output survives the daemon that spawned it; that also means the cap
// only bounds writers through this type, not the child; a serve registered
// by a later daemon can pass max bytes until its next spawn.
type cappedLog struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	n    int64
}

func openCappedLog(path string) (*cappedLog, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("plugins: open service log %s: %w", path, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("plugins: size service log %s: %w", path, err)
	}
	return &cappedLog{path: path, max: serviceLogMaxBytes, f: f, n: fi.Size()}, nil
}

// file is the descriptor startServiceProc wires into the child. Locking
// because Close runs on the Wait goroutine while everything else happens on
// the drain.
func (l *cappedLog) file() *os.File {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f
}

func (l *cappedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return len(p), nil
	}
	if l.n+int64(len(p)) > l.max {
		l.rotateLocked()
	}
	n, err := l.f.Write(p)
	l.n += int64(n)
	if err != nil {
		slog.Warn("plugins: service log write failed", "path", l.path, "error", err)
	}
	return len(p), nil
}

// rotateLocked moves the current file to .1 (replacing the older generation)
// and reopens a fresh one at path. A failed rename keeps the old descriptor:
// the write still lands, and the next over-cap write retries.
func (l *cappedLog) rotateLocked() {
	if err := os.Rename(l.path, l.path+".1"); err != nil {
		slog.Warn("plugins: service log rotate failed", "path", l.path, "error", err)
		return
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		slog.Warn("plugins: service log reopen failed", "path", l.path, "error", err)
		return
	}
	_ = l.f.Close()
	l.f = f
	l.n = 0
}

// Tail is the last serviceLogTailBytes of the file, re-read from disk so it
// works after Close; "" when the file cannot be read.
func (l *cappedLog) Tail() string {
	data, err := os.ReadFile(l.path)
	if err != nil {
		return ""
	}
	if len(data) > serviceLogTailBytes {
		data = data[len(data)-serviceLogTailBytes:]
	}
	return string(data)
}

func (l *cappedLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
