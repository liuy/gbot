//go:build windows

// Package input ports platform-windows/src/input/{inject,mouse,keyboard,mod}.rs
// (MIT, Copyright (c) 2026 Cua AI, Inc.; commit 0b7a14ae): the foreground
// SendInput delivery the port issues. Background delivery (PostMessage,
// synthetic pen/touch injection, the delivery-mode matrix) is not ported.
package input

import (
	"fmt"
	"runtime"
)

// Do runs fn on a fresh OS thread (runtime.LockOSThread) with no COM init.
// Every input transaction below runs inside it: force_foreground_assisted's
// AttachThreadInput/detach pair must stay on one thread that never pumps,
// and a goroutine must not migrate between the attach and the detach.
func Do(fn func() error) error {
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		// A panicking daemon goroutine kills the process: a failed
		// LazyProc lookup inside fn must surface as the transaction's
		// error, not take the daemon down.
		defer func() {
			if r := recover(); r != nil {
				errc <- fmt.Errorf("input call panicked: %v", r)
			}
		}()
		errc <- fn()
	}()
	return <-errc
}
