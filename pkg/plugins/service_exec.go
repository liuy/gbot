package plugins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// CommandRunner runs one external command. The Manager talks to docker only
// through it, so tests inject a fake and never touch a real daemon.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

// OSCommandRunner is the production runner: docker CLI with stdout and
// stderr captured separately, no TTY.
func OSCommandRunner() CommandRunner { return osCommandRunner{} }

type osCommandRunner struct{}

// stderrTailBytes bounds the stderr excerpt carried in the error: compose
// failures print the useful lines last, and the Manager stores this text in
// the service state.
const stderrTailBytes = 400

func (osCommandRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		code := -1
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			code = exitErr.ExitCode()
		}
		return stdout.String(), stderr.String(), fmt.Errorf("plugins: %s exited %d: %s: %w", name, code, tail(stderr.String(), stderrTailBytes), err)
	}
	return stdout.String(), stderr.String(), nil
}

// tail returns the last n bytes of s (compose prints the cause last).
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
