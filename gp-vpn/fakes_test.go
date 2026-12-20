package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- fake Runner -----------------------------------------------------------

type call struct {
	stdin, name string
	args        []string
}

type fakeRunner struct {
	mu      sync.Mutex
	calls   []call
	rule    bool // iptables MASQUERADE rule present
	failTS  int  // next N tailscale calls fail
	tsFlag  string
	tunUp   bool   // `ip route show dev tun0` has routes
	ocOut   string // stdout of `openconnect` Run (authenticate)
	started int
	procs   []*fakeProc
	onStart func(n int, p *fakeProc)
	onRun   func(name string, args []string) // called before each Run, outside the lock
	failIP  bool                             // `ip route replace` fails (kill-switch install)
}

func newFakeRunner() *fakeRunner { return &fakeRunner{tunUp: true, tsFlag: "<never set>"} }

func (f *fakeRunner) Run(_ context.Context, stdin, name string, args ...string) (string, error) {
	if f.onRun != nil {
		f.onRun(name, args)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{stdin, name, args})
	switch name {
	case "ip":
		if slices.Contains(args, "replace") { // kill-switch route
			if f.failIP {
				return "", errors.New("RTNETLINK answers: Operation not permitted")
			}
			return "", nil
		}
		if !f.tunUp {
			return "", errors.New("Cannot find device tun0")
		}
		return "10.20.30.0/24 scope link\n10.20.31.5 scope link\n", nil
	case "iptables":
		for _, a := range args {
			switch a {
			case "-C":
				if !f.rule {
					return "", errors.New("no such rule")
				}
			case "-A":
				f.rule = true
			case "-D":
				f.rule = false
			}
		}
	case "tailscale":
		if f.failTS > 0 {
			f.failTS--
			return "", errors.New("tailscaled not ready")
		}
		f.tsFlag = args[len(args)-1]
	case "openconnect":
		return f.ocOut, nil
	}
	return "", nil
}

func (f *fakeRunner) Start(stdin, name string, args ...string) (Proc, error) {
	f.mu.Lock()
	f.started++
	n := f.started
	f.calls = append(f.calls, call{stdin, "START " + name, args})
	p := &fakeProc{done: make(chan error, 1), r: f}
	f.procs = append(f.procs, p)
	hook := f.onStart
	f.mu.Unlock()
	if hook != nil {
		hook(n, p)
	}
	return p, nil
}

func (f *fakeRunner) snapshot() (calls []call, flag string, rule bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...), f.tsFlag, f.rule
}

// mark records a non-command event (for example relays closed) in call order.
func (f *fakeRunner) mark(name string) {
	f.mu.Lock()
	f.calls = append(f.calls, call{name: name})
	f.mu.Unlock()
}

func (f *fakeRunner) proc(i int) *fakeProc {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.procs[i]
}

type fakeProc struct {
	done    chan error
	once    sync.Once
	stopped atomic.Bool
	r       *fakeRunner
}

func (p *fakeProc) Done() <-chan error { return p.done }
func (p *fakeProc) finish(err error) {
	p.once.Do(func() { p.done <- err; close(p.done) })
}
func (p *fakeProc) Stop(time.Duration) {
	p.r.mu.Lock()
	p.r.calls = append(p.r.calls, call{name: "STOP"})
	p.r.mu.Unlock()
	p.stopped.Store(true)
	p.finish(nil)
}

// ---- fake Authenticator ----------------------------------------------------

type fakeAuth struct {
	mu       sync.Mutex
	beginErr error
	got      Callback
	begins   int
}

func (a *fakeAuth) Begin(context.Context) (Login, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.begins++
	if a.beginErr != nil {
		return Login{}, a.beginErr
	}
	return Login{HTML: "<form>idp</form>", Timeout: time.Minute}, nil
}

func (a *fakeAuth) Exchange(_ context.Context, cb Callback) (Session, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.got = cb
	return Session{Cookie: "c-new", ConnectURL: "https://gw.invalid/ssl-vpn"}, nil
}

// ---- clock -----------------------------------------------------------------

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// ---- controller harness ----------------------------------------------------

type harness struct {
	ctrl   *Controller
	run    *fakeRunner
	auth   *fakeAuth
	clock  *fakeClock
	cookie *CookieStore
	tick   chan time.Time
	stat   string
	cancel context.CancelFunc
}

func testConfig(t *testing.T) Config {
	t.Helper()
	routes, err := ParseRoutes("10.20.30.0/24,10.20.31.5/32")
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		Portal: "vpn.invalid", Routes: routes, PanelToken: "0123456789abcdef",
		CookieMaxAge: 12 * time.Hour, IdleTimeout: 30 * time.Minute,
		StateDir: t.TempDir(), TSSocket: "/run/ts.sock",
	}
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg := testConfig(t)
	life, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := &harness{
		run: newFakeRunner(), auth: &fakeAuth{}, cancel: cancel,
		clock: &fakeClock{t: time.Unix(1_700_000_000, 0)},
		tick:  make(chan time.Time), stat: t.TempDir(),
	}
	h.cookie = &CookieStore{Path: filepath.Join(cfg.StateDir, "cookie"), MaxAge: cfg.CookieMaxAge, Now: h.clock.Now}
	h.ctrl = NewController(life, cfg, h.auth, h.run, h.cookie, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.ctrl.now = h.clock.Now
	h.ctrl.statDir = h.stat
	h.ctrl.tick = h.tick
	h.ctrl.closeRelays = func() { h.run.mark("RELAYS") }
	h.ctrl.pollEvery, h.ctrl.connectTimeout, h.ctrl.retryWait, h.ctrl.stopGrace = 2*time.Millisecond, 2*time.Second, 0, 0
	h.setTun(100, 100)
	return h
}

func (h *harness) setTun(rx, tx uint64) {
	_ = os.WriteFile(filepath.Join(h.stat, "rx_bytes"), []byte(strconv.FormatUint(rx, 10)+"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(h.stat, "tx_bytes"), []byte(strconv.FormatUint(tx, 10)+"\n"), 0o600)
}

func (h *harness) activeConns(n int) { h.ctrl.activeConns = func() int { return n } }

func (h *harness) state() State { return State(h.ctrl.Status().State) }

func (h *harness) waitState(t *testing.T, want State) {
	t.Helper()
	waitFor(t, func() bool { return h.state() == want }, "state "+string(want)+", have "+string(h.state()))
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// validCallback is a pasted callback the parser accepts.
func validCallback(user, cookie string) string {
	p := "<saml-auth-status>1</saml-auth-status><saml-username>" + user + "</saml-username><prelogin-cookie>" + cookie + "</prelogin-cookie>"
	return callbackPfx + base64.StdEncoding.EncodeToString([]byte(p))
}

func hasCall(calls []call, name string, argSub string) bool {
	for _, c := range calls {
		if c.name == name && strings.Contains(strings.Join(c.args, " "), argSub) {
			return true
		}
	}
	return false
}

func indexOfCall(calls []call, name, argSub string, last bool) int {
	idx := -1
	for i, c := range calls {
		if c.name == name && strings.Contains(strings.Join(c.args, " "), argSub) {
			idx = i
			if !last {
				return i
			}
		}
	}
	return idx
}

// sample delivers one idle tick stamped at, and waits until the controller has handled it.
func (h *harness) sample(t *testing.T, at time.Time) {
	t.Helper()
	n := h.ctrl.ticks.Load()
	h.tick <- at
	waitFor(t, func() bool { return h.ctrl.ticks.Load() == n+1 }, "idle sample to be handled")
}
