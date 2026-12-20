package main

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func saveCookie(t *testing.T, h *harness) {
	t.Helper()
	if err := h.cookie.Save(Session{Cookie: "saved-secret", ConnectURL: "https://gw.invalid/ssl-vpn"}); err != nil {
		t.Fatal(err)
	}
}

func TestConnectWithSavedCookieThenDisconnect(t *testing.T) {
	h := newHarness(t)
	saveCookie(t, h)
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateUp)

	calls, flag, rule := h.run.snapshot()
	if flag != "--advertise-routes=10.20.30.0/24,10.20.31.5/32" || !rule {
		t.Fatalf("routes/rule not applied: flag=%q rule=%v", flag, rule)
	}
	i := indexOfCall(calls, "START openconnect", "", false)
	if i < 0 {
		t.Fatal("openconnect not started")
	}
	oc := calls[i]
	if oc.stdin != "saved-secret" {
		t.Fatalf("cookie must be passed on stdin, got %q", oc.stdin)
	}
	joined := strings.Join(oc.args, " ")
	if strings.Contains(joined, "saved-secret") {
		t.Fatal("cookie leaked into argv")
	}
	for _, want := range []string{"--protocol=gp", "--cookie-on-stdin", "--interface=tun0",
		"--script=" + vpnSlicePath + " --no-host-names --no-ns-hosts 10.20.30.0/24 10.20.31.5/32"} {
		if !strings.Contains(joined, want) {
			t.Errorf("openconnect args lack %q: %s", want, joined)
		}
	}
	if oc.args[len(oc.args)-1] != "https://gw.invalid/ssl-vpn" {
		t.Errorf("target should be the saved connect URL, got %q", oc.args[len(oc.args)-1])
	}
	if st := h.ctrl.Status(); !st.RoutesAdvertised || st.State != "up" {
		t.Fatalf("status while up: %+v", st)
	}

	h.ctrl.Disconnect()
	h.waitState(t, StateIdle)
	calls, flag, rule = h.run.snapshot()
	if flag != "--advertise-routes=" || rule || !h.run.proc(0).stopped.Load() || h.ctrl.routesDirty.Load() {
		t.Fatalf("not torn down: flag=%q rule=%v", flag, rule)
	}
	// Routes must go before the process is stopped, so the tailnet stops sending traffic first.
	wd := lastIndexOfFlag(calls, "--advertise-routes=")
	if wd < 0 || wd > indexOfCall(calls, "STOP", "", true) {
		t.Fatalf("withdraw (%d) must come before STOP (%d)", wd, indexOfCall(calls, "STOP", "", true))
	}
}

func lastIndexOfFlag(calls []call, flag string) int {
	idx := -1
	for i, c := range calls {
		if c.name == "tailscale" && c.args[len(c.args)-1] == flag {
			idx = i
		}
	}
	return idx
}

// Advertised routes must never outlive the tunnel, whatever ends it.
func TestRoutesWithdrawnOnEveryExitPath(t *testing.T) {
	cases := []struct {
		name  string
		end   func(t *testing.T, h *harness)
		final State
	}{
		{"disconnect", func(_ *testing.T, h *harness) { h.ctrl.Disconnect() }, StateIdle},
		{"openconnect exits", func(_ *testing.T, h *harness) { h.run.proc(0).finish(errors.New("exit status 1")) }, StateError},
		{"idle timeout", func(t *testing.T, h *harness) {
			t0 := h.clock.Now()
			h.sample(t, t0)                     // baseline
			h.sample(t, t0.Add(31*time.Minute)) // nothing changed for 31m
		}, StateIdle},
		{"process shutdown", func(_ *testing.T, h *harness) { h.cancel() }, StateIdle},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			saveCookie(t, h)
			states := withdrawStates(h)
			if err := h.ctrl.Connect(); err != nil {
				t.Fatal(err)
			}
			h.waitState(t, StateUp)
			tc.end(t, h)
			h.waitState(t, tc.final)
			calls, flag, rule := h.run.snapshot()
			if flag != "--advertise-routes=" || rule || h.ctrl.routesDirty.Load() || !h.run.proc(0).stopped.Load() {
				t.Fatalf("leaked: flag=%q rule=%v dirty=%v", flag, rule, h.ctrl.routesDirty.Load())
			}
			// Every exit path runs the same order: leave up, close relays, withdraw, NAT rule, process.
			assertTeardownOrder(t, calls, states(), false)
			if st := h.ctrl.Status(); st.RoutesAdvertised {
				t.Fatalf("status still claims advertised routes: %+v", st)
			}
		})
	}
}

// withdrawStates records the controller state seen by every withdraw call.
func withdrawStates(h *harness) func() []State {
	var mu sync.Mutex
	var seen []State
	h.run.onRun = func(name string, args []string) {
		if name == "tailscale" && args[len(args)-1] == "--advertise-routes=" {
			st := h.state()
			mu.Lock()
			seen = append(seen, st)
			mu.Unlock()
		}
	}
	return func() []State { mu.Lock(); defer mu.Unlock(); return append([]State(nil), seen...) }
}

// assertTeardownOrder checks relays, withdraw, NAT rule, STOP order (withdrawFirst: the SIGTERM
// path, where the withdraw precedes even the relay close) and that no withdraw ran while still up.
func assertTeardownOrder(t *testing.T, calls []call, states []State, withdrawFirst bool) {
	t.Helper()
	relays := indexOfCall(calls, "RELAYS", "", false)
	wd := lastIndexOfFlag(calls, "--advertise-routes=")
	del := indexOfCall(calls, "iptables", "-D", true)
	stop := indexOfCall(calls, "STOP", "", true)
	if relays < 0 || wd < 0 || del < 0 || stop < 0 {
		t.Fatalf("missing a teardown step: relays=%d withdraw=%d iptables-D=%d stop=%d", relays, wd, del, stop)
	}
	if withdrawFirst {
		first := -1
		for i, c := range calls {
			if c.name == "tailscale" && c.args[len(c.args)-1] == "--advertise-routes=" {
				first = i
				break
			}
		}
		if !(first >= 0 && first < relays && relays < del && del < stop) {
			t.Fatalf("SIGTERM order must be withdraw(%d) < relays(%d) < iptables -D(%d) < STOP(%d)", first, relays, del, stop)
		}
		return
	}
	if !(relays < wd && wd < del && del < stop) {
		t.Fatalf("order must be relays(%d) < withdraw(%d) < iptables -D(%d) < STOP(%d)", relays, wd, del, stop)
	}
	if len(states) == 0 {
		t.Fatal("no withdraw observed")
	}
	for _, st := range states {
		if st != StateDisconnecting {
			t.Fatalf("state during withdraw = %q, want %q (SOCKS must already refuse)", st, StateDisconnecting)
		}
	}
}

func TestShutdownWithdrawsFirst(t *testing.T) {
	h := newHarness(t)
	saveCookie(t, h)
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateUp)
	h.ctrl.Shutdown()
	h.waitState(t, StateIdle)
	calls, flag, rule := h.run.snapshot()
	if flag != "--advertise-routes=" || rule || h.ctrl.routesDirty.Load() {
		t.Fatalf("leaked: flag=%q rule=%v", flag, rule)
	}
	assertTeardownOrder(t, calls, nil, true)
}

func TestStartupInstallsKillSwitchBeforeAnythingElse(t *testing.T) {
	h := newHarness(t)
	saveCookie(t, h)
	if err := h.ctrl.Startup(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls, flag, _ := h.run.snapshot()
	last := -1
	for _, r := range []string{"10.20.30.0/24", "10.20.31.5/32"} {
		i := indexOfCall(calls, "ip", "route replace unreachable "+r+" metric 4000", false)
		if i < 0 {
			t.Fatalf("no kill-switch route for %s in %v", r, calls)
		}
		last = max(last, i)
	}
	if first := indexOfCall(calls, "tailscale", "", false); first < last {
		t.Fatalf("withdraw (%d) ran before the kill-switch routes (%d)", first, last)
	}
	if flag != "--advertise-routes=" || h.ctrl.routesDirty.Load() || h.state() != StateIdle {
		t.Fatalf("stale advertisement not withdrawn: flag=%q dirty=%v state=%s", flag, h.ctrl.routesDirty.Load(), h.state())
	}

	// A full connect and disconnect must leave the kill-switch routes alone.
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateUp)
	h.ctrl.Disconnect()
	h.waitState(t, StateIdle)
	calls, _, _ = h.run.snapshot()
	for _, bad := range []string{"route del", "route flush", "route delete"} {
		if hasCall(calls, "ip", bad) {
			t.Fatalf("teardown removed the kill-switch: %q", bad)
		}
	}
}

func TestStartupKillSwitchFailureIsFatal(t *testing.T) {
	h := newHarness(t)
	h.run.failIP = true
	if err := h.ctrl.Startup(t.Context()); err == nil {
		t.Fatal("without the kill-switch the process must not start serving")
	}
	if calls, _, _ := h.run.snapshot(); hasCall(calls, "tailscale", "") {
		t.Fatal("no withdraw attempt expected after a failed kill-switch install")
	}
}

func TestStartupWaitsForLateTailscaled(t *testing.T) {
	h := newHarness(t)
	h.run.failTS = 5 // the sibling container is not ready for the first 5 attempts
	if err := h.ctrl.Startup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, flag, _ := h.run.snapshot(); flag != "--advertise-routes=" || h.ctrl.routesDirty.Load() || h.state() != StateIdle {
		t.Fatalf("flag=%q dirty=%v state=%s", flag, h.ctrl.routesDirty.Load(), h.state())
	}
}

func TestStartupBudgetExhaustedRefusesAndReconcileRecovers(t *testing.T) {
	h := newHarness(t)
	h.ctrl.startRounds = 2
	h.run.failTS = 1000
	if err := h.ctrl.Startup(t.Context()); err != nil {
		t.Fatalf("a late tailscaled must not stop the process: %v", err)
	}
	calls, _, _ := h.run.snapshot()
	n := 0
	for _, c := range calls {
		if c.name == "tailscale" {
			n++
		}
	}
	if n != 6 { // 2 rounds of 3 attempts: the budget is bounded
		t.Fatalf("withdraw attempts = %d, want 6", n)
	}
	st := h.ctrl.Status()
	if st.State != "error" || !st.RoutesAdvertised || !strings.Contains(st.Error, "withdraw") || h.ctrl.IsUp() {
		t.Fatalf("status after a spent budget: %+v", st)
	}

	h.run.mu.Lock()
	h.run.failTS = 0
	h.run.mu.Unlock()
	go h.ctrl.Reconcile(h.ctrl.life)
	h.waitState(t, StateIdle)
	if _, flag, _ := h.run.snapshot(); flag != "--advertise-routes=" || h.ctrl.routesDirty.Load() {
		t.Fatalf("flag=%q dirty=%v", flag, h.ctrl.routesDirty.Load())
	}
}

func TestAdvertiseFailureWithdrawsAndReportsError(t *testing.T) {
	h := newHarness(t)
	saveCookie(t, h)
	h.run.failTS = 1 // the advertise call fails, the withdraw that follows succeeds
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateError)
	_, flag, rule := h.run.snapshot()
	if flag != "--advertise-routes=" || rule || !strings.Contains(h.ctrl.Status().Error, "advertise routes") {
		t.Fatalf("flag=%q rule=%v status=%+v", flag, rule, h.ctrl.Status())
	}
}

func TestFailedWithdrawIsRetriedInBackground(t *testing.T) {
	h := newHarness(t)
	saveCookie(t, h)
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateUp)
	h.run.mu.Lock()
	h.run.failTS = 6 // the teardown withdraw (3 attempts) and the final safety withdraw (3) all fail
	h.run.mu.Unlock()
	h.ctrl.Disconnect()
	if st := h.ctrl.Status(); st.State != "error" || !st.RoutesAdvertised {
		t.Fatalf("a failed withdraw must be visible: %+v", st)
	}
	go h.ctrl.Reconcile(h.ctrl.life)
	waitFor(t, func() bool { return !h.ctrl.routesDirty.Load() }, "reconcile to withdraw")
	if _, flag, _ := h.run.snapshot(); flag != "--advertise-routes=" {
		t.Fatalf("flag=%q", flag)
	}
}

func TestSavedCookieRejectedFallsBackToSAML(t *testing.T) {
	h := newHarness(t)
	saveCookie(t, h)
	h.run.onStart = func(n int, p *fakeProc) {
		h.run.mu.Lock()
		h.run.tunUp = n != 1 // the first openconnect never brings tun0 up
		h.run.mu.Unlock()
		if n == 1 {
			p.finish(errors.New("exit status 1")) // openconnect rejects the cookie
		}
	}
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateAuthPending)
	waitFor(t, func() bool { _, ok := h.ctrl.LoginPage(); return ok }, "login page")
	if h.cookie.Exists() {
		t.Fatal("rejected cookie must be deleted")
	}
	if calls, _, _ := h.run.snapshot(); hasCall(calls, "tailscale", "--advertise-routes=10.") {
		t.Fatal("routes may not be advertised before the tunnel is up")
	}

	if err := h.ctrl.Callback(validCallback("someone", "one-time")); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateUp)
	if h.auth.got != (Callback{User: "someone", PreloginCookie: "one-time"}) {
		t.Fatalf("callback not passed through: %+v", h.auth.got)
	}
	calls, _, _ := h.run.snapshot()
	var second call
	n := 0
	for _, c := range calls {
		if c.name == "START openconnect" {
			if n++; n == 2 {
				second = c
			}
		}
	}
	if second.stdin != "c-new" {
		t.Fatalf("second connect should use the new cookie, got %q", second.stdin)
	}
	if s, ok := h.cookie.Load(); !ok || s.Cookie != "c-new" {
		t.Fatalf("new cookie not persisted: %+v %v", s, ok)
	}
}

func TestExpiredCookieGoesStraightToSAML(t *testing.T) {
	h := newHarness(t)
	saveCookie(t, h)
	h.clock.Advance(13 * time.Hour) // COOKIE_MAX_AGE is 12h
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateAuthPending)
	h.run.mu.Lock()
	started := h.run.started
	h.run.mu.Unlock()
	if started != 0 || h.cookie.Exists() {
		t.Fatalf("expired cookie must not be tried: started=%d exists=%v", started, h.cookie.Exists())
	}
}

func TestCallbackRules(t *testing.T) {
	h := newHarness(t)
	if err := h.ctrl.Callback(validCallback("u", "c")); !errors.Is(err, ErrNotPending) {
		t.Fatalf("idle callback: %v", err)
	}
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateAuthPending)
	waitFor(t, func() bool { _, ok := h.ctrl.LoginPage(); return ok }, "login page")
	err := h.ctrl.Callback("not-a-callback!!")
	if !errors.Is(err, ErrBadCallback) || strings.Contains(err.Error(), "not-a-callback") {
		t.Fatalf("bad callback must be rejected without echoing it: %v", err)
	}
	if h.state() != StateAuthPending {
		t.Fatal("a bad paste must leave the login pending")
	}
	if err := h.ctrl.Connect(); !errors.Is(err, ErrBusy) {
		t.Fatalf("second connect: %v", err)
	}
	h.ctrl.Disconnect()
	h.waitState(t, StateIdle)
}

func TestLoginStartFailureIsAnError(t *testing.T) {
	h := newHarness(t)
	h.auth.beginErr = errors.New("portal unreachable")
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateError)
	if !strings.Contains(h.ctrl.Status().Error, "portal unreachable") {
		t.Fatalf("status: %+v", h.ctrl.Status())
	}
	if err := h.ctrl.Connect(); err != nil { // error state allows a retry
		t.Fatalf("retry after error: %v", err)
	}
	h.waitState(t, StateError)
}

func TestIdleTrackerAndIdleExpiry(t *testing.T) {
	t0 := time.Unix(1_000, 0)
	var tr idleTracker
	tr.observe(t0, 10, 10, 0)
	tr.observe(t0.Add(10*time.Minute), 10, 10, 0)
	if got := tr.idleFor(t0.Add(10 * time.Minute)); got != 10*time.Minute {
		t.Fatalf("idleFor=%v", got)
	}
	tr.observe(t0.Add(11*time.Minute), 11, 10, 0) // rx moved
	if got := tr.idleFor(t0.Add(11 * time.Minute)); got != 0 {
		t.Fatalf("rx change should reset, idleFor=%v", got)
	}
	tr.observe(t0.Add(20*time.Minute), 11, 10, 1) // a SOCKS connection appeared
	if got := tr.idleFor(t0.Add(20 * time.Minute)); got != 0 {
		t.Fatalf("conn count change should reset, idleFor=%v", got)
	}

	// Through the controller: traffic keeps the tunnel, silence ends it.
	h := newHarness(t)
	saveCookie(t, h)
	if err := h.ctrl.Connect(); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, StateUp)
	base := h.clock.Now()
	h.sample(t, base)
	h.setTun(200, 100) // traffic at minute 29
	h.sample(t, base.Add(29*time.Minute))
	h.sample(t, base.Add(58*time.Minute)) // 29m of silence since the last change
	if h.state() != StateUp {
		t.Fatal("must stay up while idle time is below IDLE_MINUTES")
	}
	h.activeConns(1) // an open SOCKS connection appears: activity again
	h.sample(t, base.Add(80*time.Minute))
	h.sample(t, base.Add(109*time.Minute))
	if h.state() != StateUp {
		t.Fatal("a changed SOCKS connection count counts as activity")
	}
	h.sample(t, base.Add(111*time.Minute)) // 31m with nothing changed
	h.waitState(t, StateIdle)
}

func TestReadTunBytesMissingFile(t *testing.T) {
	if _, _, err := readTunBytes(t.TempDir()); err == nil {
		t.Fatal("expected an error for a missing statistics dir")
	}
	dir := t.TempDir()
	_ = os.WriteFile(dir+"/rx_bytes", []byte("5\n"), 0o600)
	_ = os.WriteFile(dir+"/tx_bytes", []byte("7\n"), 0o600)
	if rx, tx, err := readTunBytes(dir); err != nil || rx != 5 || tx != 7 {
		t.Fatalf("rx=%d tx=%d err=%v", rx, tx, err)
	}
}
