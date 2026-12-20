package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// State is the controller state machine: idle -> auth_pending -> connecting -> up -> disconnecting, plus error.
type State string

// Controller states.
const (
	StateIdle        State = "idle"
	StateAuthPending State = "auth_pending"
	StateConnecting  State = "connecting"
	StateUp          State = "up"
	// StateDisconnecting is entered before any teardown step so SOCKS refuses and the panel shows it.
	StateDisconnecting State = "disconnecting"
	StateError         State = "error"
)

// Errors surfaced to the panel.
var (
	ErrBusy        = errors.New("a connection is already in progress or up")
	ErrNotPending  = errors.New("no login is waiting for a callback")
	ErrBadCallback = errors.New("unreadable callback")

	errIdle  = errors.New("idle timeout")
	errNotUp = errors.New("tunnel did not come up")
)

const (
	msgWithdrawPending = "could not withdraw advertised routes; retrying in the background"

	// killSwitchMetric is above any metric vpn-slice or the pod's routes use, so the tun0 route wins
	// while the tunnel is up and the unreachable route answers when it is not.
	killSwitchMetric = "4000"
	shutdownWithdraw = 5 * time.Second // SIGTERM: tailscaled is stopping too, so the first withdraw is short
)

// Controller owns the VPN lifecycle. One session goroutine per Connect owns
// the openconnect process; every exit path of it ends in cleanup(), the single
// place that withdraws the advertised routes.
//
// Lock order: routeMu, then mu.
type Controller struct {
	cfg     Config
	auth    Authenticator
	run     Runner
	cookies *CookieStore
	log     *slog.Logger
	life    context.Context // process lifetime; sessions derive from it

	activeConns func() int
	closeRelays func() // closes every open SOCKS relay; nil in tests that have no SOCKS server
	now         func() time.Time
	statDir     string
	tick        <-chan time.Time // tests replace the idle ticker

	pollEvery, connectTimeout, idleEvery, retryWait, stopGrace time.Duration
	startRounds                                                int // startup withdraw budget, in rounds of 3 attempts

	mu      sync.Mutex
	state   State
	errMsg  string
	login   *Login
	cancel  context.CancelFunc
	done    chan struct{}
	cbCh    chan Callback
	upSince time.Time
	idle    idleTracker

	ticks atomic.Int64 // idle samples handled; lets tests wait for one

	routeMu     sync.Mutex  // serialises tailscale route changes
	routesDirty atomic.Bool // routes may be advertised
}

// NewController builds a controller. life bounds every session.
func NewController(life context.Context, cfg Config, auth Authenticator, run Runner, cookies *CookieStore, log *slog.Logger) *Controller {
	c := &Controller{
		cfg: cfg, auth: auth, run: run, cookies: cookies, log: log, life: life,
		now:       time.Now,
		statDir:   "/sys/class/net/" + tunDev + "/statistics",
		pollEvery: time.Second, connectTimeout: 90 * time.Second, idleEvery: 30 * time.Second,
		retryWait: time.Second, stopGrace: 10 * time.Second, startRounds: 4,
		state: StateIdle,
	}
	// Tailscale keeps advertised routes in its persisted prefs, so after a restart
	// they are unknown: assume advertised until a withdraw succeeds.
	c.routesDirty.Store(true)
	return c
}

// Connect starts a session in the background.
func (c *Controller) Connect() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != StateIdle && c.state != StateError {
		return ErrBusy
	}
	ctx, cancel := context.WithCancel(c.life)
	c.cancel, c.done, c.cbCh = cancel, make(chan struct{}), make(chan Callback, 1)
	c.state, c.errMsg, c.login = StateConnecting, "", nil
	go c.session(ctx, c.done, c.cbCh)
	return nil
}

// Disconnect ends the session and waits until routes are withdrawn.
func (c *Controller) Disconnect() {
	c.mu.Lock()
	cancel, done := c.cancel, c.done
	c.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
		return
	}
	// No session: retry a pending withdraw and clear an old error.
	ctx, stop := context.WithTimeout(context.WithoutCancel(c.life), 30*time.Second)
	defer stop()
	c.withdraw(ctx)
	c.clearWithdrawError()
}

// clearWithdrawError leaves the error state once no session owns it and the routes are withdrawn.
func (c *Controller) clearWithdrawError() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == StateError && c.cancel == nil && !c.routesDirty.Load() {
		c.state, c.errMsg = StateIdle, ""
	}
}

// Callback hands the pasted SAML result to the waiting session.
func (c *Controller) Callback(raw string) error {
	c.mu.Lock()
	pending := c.state == StateAuthPending && c.login != nil
	ch := c.cbCh
	c.mu.Unlock()
	if !pending {
		return ErrNotPending
	}
	cb, err := ParseCallback(raw)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBadCallback, err)
	}
	select {
	case ch <- cb:
		return nil
	default:
		return ErrNotPending
	}
}

// LoginPage returns the pending login, if any.
func (c *Controller) LoginPage() (Login, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == StateAuthPending && c.login != nil {
		return *c.login, true
	}
	return Login{}, false
}

// IsUp reports whether the tunnel is established.
func (c *Controller) IsUp() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state == StateUp
}

// Status is the JSON served by the panel.
type Status struct {
	State                string   `json:"state"`
	Error                string   `json:"error,omitempty"`
	RoutesAdvertised     bool     `json:"routes_advertised"`
	Routes               []string `json:"routes"`
	UptimeSeconds        int64    `json:"uptime_seconds"`
	IdleRemainingSeconds int64    `json:"idle_remaining_seconds"`
	LoginPath            string   `json:"login_path,omitempty"`
	CookieSaved          bool     `json:"cookie_saved"`
}

// Status snapshots the controller.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Status{State: string(c.state), Error: c.errMsg, RoutesAdvertised: c.routesDirty.Load(), CookieSaved: c.cookies.Exists()}
	for _, r := range c.cfg.Routes {
		s.Routes = append(s.Routes, r.String())
	}
	now := c.now()
	if c.state == StateUp {
		s.UptimeSeconds = int64(now.Sub(c.upSince).Seconds())
		if left := c.cfg.IdleTimeout - c.idle.idleFor(now); left > 0 {
			s.IdleRemainingSeconds = int64(left.Seconds())
		}
	}
	if c.state == StateAuthPending && c.login != nil {
		s.LoginPath = "/saml"
	}
	return s
}

func (c *Controller) setState(s State) {
	c.mu.Lock()
	c.state = s
	c.mu.Unlock()
}

func (c *Controller) session(ctx context.Context, done chan struct{}, cb <-chan Callback) {
	defer close(done)
	err := c.runSession(ctx, cb)
	// Belt and braces: cleanup() already withdrew, this covers paths that never reached it.
	wctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	c.withdraw(wctx)
	stop()

	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case ctx.Err() != nil, err == nil, errors.Is(err, errIdle):
		c.state, c.errMsg = StateIdle, ""
	default:
		c.state, c.errMsg = StateError, err.Error()
		c.log.Warn("session ended with error", "err", err)
	}
	if c.routesDirty.Load() {
		c.state, c.errMsg = StateError, msgWithdrawPending
	}
	c.login, c.upSince, c.cancel = nil, time.Time{}, nil
}

func (c *Controller) runSession(ctx context.Context, cb <-chan Callback) error {
	if s, ok := c.cookies.Load(); ok {
		c.log.Info("trying saved session")
		err := c.tunnel(ctx, s)
		if !errors.Is(err, errNotUp) {
			return err
		}
		// unverified: any early openconnect exit with a saved cookie is treated as
		// "cookie rejected"; the exit status does not tell the two apart.
		c.log.Warn("saved session did not connect; deleting it and falling back to SAML", "err", err)
		c.cookies.Delete()
	}
	s, err := c.samlLogin(ctx, cb)
	if err != nil {
		return err
	}
	return c.tunnel(ctx, s)
}

func (c *Controller) samlLogin(ctx context.Context, cb <-chan Callback) (Session, error) {
	c.setState(StateAuthPending)
	bctx, stop := context.WithTimeout(ctx, 30*time.Second)
	login, err := c.auth.Begin(bctx)
	stop()
	if err != nil {
		return Session{}, fmt.Errorf("start login: %w", err)
	}
	c.mu.Lock()
	c.login = &login
	c.mu.Unlock()
	c.log.Info("waiting for the SAML callback", "timeout", login.Timeout)

	timer := time.NewTimer(login.Timeout)
	defer timer.Stop()
	var got Callback
	select {
	case got = <-cb:
	case <-timer.C:
		return Session{}, errors.New("login timed out waiting for the callback")
	case <-ctx.Done():
		return Session{}, ctx.Err()
	}

	c.mu.Lock()
	c.state, c.login = StateConnecting, nil
	c.mu.Unlock()
	ectx, stop := context.WithTimeout(ctx, 60*time.Second)
	defer stop()
	s, err := c.auth.Exchange(ectx, got)
	if err != nil {
		return Session{}, fmt.Errorf("login exchange: %w", err)
	}
	if err := c.cookies.Save(s); err != nil {
		c.log.Warn("could not save session; the next connect needs a browser login", "err", err)
	}
	return s, nil
}

// tunnel runs openconnect until it ends, the context is cancelled or the idle
// timeout fires. cleanup() runs on every path out.
func (c *Controller) tunnel(ctx context.Context, s Session) error {
	c.setState(StateConnecting)
	proc, err := c.run.Start(s.Cookie, "openconnect", connectArgs(c.cfg, s)...)
	if err != nil {
		return err
	}
	defer c.cleanup(ctx, proc)

	if err := c.waitReady(ctx, proc); err != nil {
		return err
	}
	if err := c.addMasquerade(ctx); err != nil {
		return err
	}
	if err := c.advertiseAndMarkUp(ctx); err != nil {
		return err
	}
	return c.monitor(ctx, proc)
}

func (c *Controller) waitReady(ctx context.Context, proc Proc) error {
	deadline := time.NewTimer(c.connectTimeout)
	defer deadline.Stop()
	poll := time.NewTicker(c.pollEvery)
	defer poll.Stop()
	for {
		if c.tunnelReady(ctx) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-proc.Done():
			return fmt.Errorf("%w: openconnect exited (%v)", errNotUp, err)
		case <-deadline.C:
			return fmt.Errorf("%w: timed out after %s", errNotUp, c.connectTimeout)
		case <-poll.C:
		}
	}
}

// tunnelReady: vpn-slice has installed its routes on tun0 once the interface
// lists at least one route per ROUTES entry.
// unverified: the number of route lines `ip route show dev tun0` prints.
func (c *Controller) tunnelReady(ctx context.Context) bool {
	out, err := c.run.Run(ctx, "", "ip", "-4", "-o", "route", "show", "dev", tunDev)
	if err != nil {
		return false
	}
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n >= len(c.cfg.Routes)
}

func masq(op string) []string {
	return []string{"-w", "5", "-t", "nat", op, "POSTROUTING", "-o", tunDev, "-j", "MASQUERADE"}
}

func (c *Controller) addMasquerade(ctx context.Context) error {
	if _, err := c.run.Run(ctx, "", "iptables", masq("-C")...); err == nil {
		return nil
	}
	if _, err := c.run.Run(ctx, "", "iptables", masq("-A")...); err != nil {
		return fmt.Errorf("add masquerade rule: %w", err)
	}
	return nil
}

func (c *Controller) removeMasquerade(ctx context.Context) {
	for i := 0; i < 5; i++ { // more than one if an earlier run leaked a duplicate
		if _, err := c.run.Run(ctx, "", "iptables", masq("-C")...); err != nil {
			return
		}
		if _, err := c.run.Run(ctx, "", "iptables", masq("-D")...); err != nil {
			c.log.Warn("could not remove masquerade rule", "err", err)
			return
		}
	}
}

func (c *Controller) tailscaleSet(ctx context.Context, flag string) error {
	_, err := c.run.Run(ctx, "", "tailscale", "--socket="+c.cfg.TSSocket, "set", flag)
	return err
}

func (c *Controller) advertiseAndMarkUp(ctx context.Context) error {
	c.routeMu.Lock()
	defer c.routeMu.Unlock()
	c.routesDirty.Store(true) // set before the call: a half-applied advertise must still be withdrawn
	if err := c.tailscaleSet(ctx, "--advertise-routes="+routesCSV(c.cfg.Routes)); err != nil {
		return fmt.Errorf("advertise routes: %w", err)
	}
	now := c.now()
	c.mu.Lock()
	c.state, c.upSince, c.idle = StateUp, now, idleTracker{since: now}
	c.mu.Unlock()
	c.log.Info("tunnel up; routes advertised", "routes", routesCSV(c.cfg.Routes))
	return nil
}

// withdraw removes the advertised routes if they may be advertised.
func (c *Controller) withdraw(ctx context.Context) {
	c.routeMu.Lock()
	defer c.routeMu.Unlock()
	if c.routesDirty.Load() {
		c.withdrawLocked(ctx)
	}
}

func (c *Controller) withdrawLocked(ctx context.Context) {
	var err error
	for i := 0; i < 3; i++ {
		if err = c.tailscaleSet(ctx, "--advertise-routes="); err == nil {
			c.routesDirty.Store(false)
			return
		}
		if i < 2 {
			time.Sleep(c.retryWait)
		}
	}
	c.log.Error("could not withdraw advertised routes", "err", err)
}

// cleanup is the single exit path. Order: leave up (SOCKS refuses), close open
// SOCKS relays, withdraw the routes (so the tailnet stops sending traffic), remove
// the NAT rule, kill the process.
func (c *Controller) cleanup(ctx context.Context, proc Proc) {
	bg, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stop()
	c.setState(StateDisconnecting)
	if c.closeRelays != nil {
		c.closeRelays()
	}
	c.withdraw(bg)
	c.removeMasquerade(bg)
	proc.Stop(c.stopGrace)
}

func (c *Controller) monitor(ctx context.Context, proc Proc) error {
	tick := c.tick
	if tick == nil {
		t := time.NewTicker(c.idleEvery)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-proc.Done():
			return fmt.Errorf("openconnect exited unexpectedly (%v)", err)
		case now := <-tick:
			expired := c.idleExpired(now)
			c.ticks.Add(1)
			if expired {
				c.log.Info("idle timeout reached; disconnecting")
				return errIdle
			}
		}
	}
}

func (c *Controller) idleExpired(now time.Time) bool {
	rx, tx, err := readTunBytes(c.statDir)
	if err != nil {
		return false // tun0 gone: openconnect's exit ends the session
	}
	conns := 0
	if c.activeConns != nil {
		conns = c.activeConns()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.idle.observe(now, rx, tx, conns)
	return c.idle.idleFor(now) >= c.cfg.IdleTimeout
}

// Startup runs before any listener: it installs the kill-switch routes, then
// withdraws whatever tailscaled persisted from a previous run. tailscaled starts in
// a sibling container and is usually late, so the withdraw gets a bounded budget;
// if it is not spent successfully the state is error (SOCKS refuses, the panel says
// why) and Reconcile keeps retrying.
func (c *Controller) Startup(ctx context.Context) error {
	// Fail closed: without these a crash leaves ROUTES traffic free to leave through eth0.
	for _, r := range c.cfg.Routes {
		if _, err := c.run.Run(ctx, "", "ip", "route", "replace", "unreachable", r.String(), "metric", killSwitchMetric); err != nil {
			return fmt.Errorf("install kill-switch route %s: %w", r, err)
		}
	}
	for i := 0; i < c.startRounds && c.routesDirty.Load() && ctx.Err() == nil; i++ {
		c.withdraw(ctx)
		if c.routesDirty.Load() && i < c.startRounds-1 {
			select {
			case <-ctx.Done():
			case <-time.After(c.retryWait):
			}
		}
	}
	if c.routesDirty.Load() {
		c.mu.Lock()
		c.state, c.errMsg = StateError, msgWithdrawPending
		c.mu.Unlock()
	}
	return nil
}

// Shutdown is the SIGTERM path. tailscaled gets the same signal, so the withdraw
// goes first with a short timeout; the ordered teardown follows.
func (c *Controller) Shutdown() {
	ctx, stop := context.WithTimeout(context.Background(), shutdownWithdraw)
	c.withdraw(ctx)
	stop()
	c.Disconnect()
}

// Reconcile retries withdrawing routes that may still be advertised (after a
// restart, or a failed withdraw) whenever no tunnel is up. Run it once.
func (c *Controller) Reconcile(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		c.routeMu.Lock()
		if c.routesDirty.Load() && !c.IsUp() {
			c.withdrawLocked(ctx)
			c.clearWithdrawError()
		}
		c.routeMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// idleTracker records when tun0 byte counters or the SOCKS connection count last changed.
type idleTracker struct {
	rx, tx uint64
	conns  int
	seen   bool
	since  time.Time
}

func (t *idleTracker) observe(now time.Time, rx, tx uint64, conns int) {
	if !t.seen || rx != t.rx || tx != t.tx || conns != t.conns {
		t.rx, t.tx, t.conns, t.seen, t.since = rx, tx, conns, true, now
	}
}

func (t *idleTracker) idleFor(now time.Time) time.Duration { return now.Sub(t.since) }

func readTunBytes(dir string) (rx, tx uint64, err error) {
	if rx, err = readUint(filepath.Join(dir, "rx_bytes")); err != nil {
		return 0, 0, err
	}
	if tx, err = readUint(filepath.Join(dir, "tx_bytes")); err != nil {
		return 0, 0, err
	}
	return rx, tx, nil
}

func readUint(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
}
