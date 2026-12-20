package main

import (
	"strings"
	"testing"
	"time"
)

func TestRedactDropsSecretLines(t *testing.T) {
	in := "Connected to gw\nGot cookie: abc\nPOST https://x/login.esp?prelogin-cookie=zzz\nPassword: p\nESP tunnel up\n"
	got := redact(in)
	if got != "Connected to gw; ESP tunnel up" {
		t.Fatalf("redact: %q", got)
	}
}

func TestExecRunnerRunAndStartStop(t *testing.T) {
	var r ExecRunner
	out, err := r.Run(t.Context(), "from-stdin", "cat")
	if err != nil || out != "from-stdin" {
		t.Fatalf("Run: %q %v", out, err)
	}
	_, err = r.Run(t.Context(), "", "sh", "-c", "echo passwd=hunter2 >&2; echo harmless >&2; exit 3")
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "harmless") {
		t.Fatalf("error text must keep safe stderr and drop secret lines: %v", err)
	}

	p, err := r.Start("", "sleep", "30")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	p.Stop(2 * time.Second)
	select {
	case <-p.Done():
	default:
		t.Fatal("Done must be readable after Stop")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("Stop should end a SIGTERM-able process quickly")
	}
	p.Stop(time.Second) // idempotent
}
