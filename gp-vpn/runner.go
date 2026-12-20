package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Runner is the only way the controller executes processes, so tests can fake it.
// stdin may carry a secret: implementations must never log it, nor any output.
type Runner interface {
	// Run executes a short command and returns its stdout.
	Run(ctx context.Context, stdin, name string, args ...string) (string, error)
	// Start launches a long-running command (openconnect).
	Start(stdin, name string, args ...string) (Proc, error)
}

// Proc is a started long-running process.
type Proc interface {
	// Done delivers the exit result once; afterwards it reads as closed.
	Done() <-chan error
	// Stop asks the process to exit (SIGTERM) and kills it after grace.
	Stop(grace time.Duration)
}

// ExecRunner runs real processes.
type ExecRunner struct{ Log *slog.Logger }

// secretLine matches output lines that could carry a credential; they are never logged.
var secretLine = regexp.MustCompile(`(?i)cookie|passw|token|authcookie|prelogin|userauth|secret`)

func redact(s string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" && !secretLine.MatchString(l) {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "; ")
}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := redact(errb.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return "", fmt.Errorf("%s: %w: %s", name, err, msg)
	}
	return out.String(), nil
}

// Start implements Runner.
func (r ExecRunner) Start(stdin, name string, args ...string) (Proc, error) {
	cmd := exec.Command(name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	lw := &lineLogger{log: r.Log, name: name}
	cmd.Stdout, cmd.Stderr = lw, lw
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	p := &execProc{cmd: cmd, done: make(chan error, 1)}
	go func() {
		p.done <- cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

type execProc struct {
	cmd  *exec.Cmd
	done chan error
}

func (p *execProc) Done() <-chan error { return p.done }

func (p *execProc) Stop(grace time.Duration) {
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(grace):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// lineLogger forwards redacted output lines at debug level.
type lineLogger struct {
	log  *slog.Logger
	name string
	buf  []byte
}

func (w *lineLogger) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		if l := redact(string(w.buf[:i])); l != "" && w.log != nil {
			w.log.Debug("subprocess", "cmd", w.name, "line", l)
		}
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 8192 { // a runaway line without newline: drop it rather than grow
		w.buf = nil
	}
	return len(p), nil
}
