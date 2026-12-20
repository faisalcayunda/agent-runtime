package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

type stubLookup map[string]netip.Addr

func (s stubLookup) Lookup(_ context.Context, host string) ([]netip.Addr, error) {
	if a, ok := s[host]; ok {
		return []netip.Addr{a}, nil
	}
	return nil, errors.New("no such host")
}

type socksEnv struct {
	addr string
	srv  *SocksServer
	up   *atomic.Bool
	echo net.Addr
}

// newSocksEnv starts a SOCKS server whose "VPN" prefix is 127.0.0.1/32 and an
// echo server on it, so a successful CONNECT is observable end to end.
func newSocksEnv(t *testing.T, lk Lookuper, opts ...func(*SocksServer)) *socksEnv {
	t.Helper()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	up := &atomic.Bool{}
	up.Store(true)
	srv := &SocksServer{
		Routes: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, Resolver: lk,
		Up: up.Load, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, o := range opts {
		o(srv)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { srv.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return &socksEnv{addr: ln.Addr().String(), srv: srv, up: up, echo: echo.Addr()}
}

// dial performs a SOCKS5 CONNECT and returns the reply code.
func (e *socksEnv) dial(t *testing.T, atyp byte, host string, ip netip.Addr, port int, cmd byte) (net.Conn, byte) {
	t.Helper()
	c, err := net.Dial("tcp", e.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = c.Write([]byte{5, 1, 0})
	m := make([]byte, 2)
	if _, err := io.ReadFull(c, m); err != nil || m[1] != 0 {
		t.Fatalf("method reply %v %v", m, err)
	}
	req := []byte{5, cmd, 0, atyp}
	switch atyp {
	case 1:
		a := ip.As4()
		req = append(req, a[:]...)
	case 3:
		req = append(req, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port))
	_, _ = c.Write(req)
	rep := make([]byte, 10)
	if _, err := io.ReadFull(c, rep); err != nil {
		t.Fatalf("reply: %v", err)
	}
	return c, rep[1]
}

func (e *socksEnv) echoPort() int { return e.echo.(*net.TCPAddr).Port }

func assertEcho(t *testing.T, c net.Conn) {
	t.Helper()
	_, _ = c.Write([]byte("ping"))
	b := make([]byte, 4)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "ping" {
		t.Fatalf("echo through the proxy failed: %q %v", b, err)
	}
}

func TestSocksAllowList(t *testing.T) {
	e := newSocksEnv(t, stubLookup{
		"svc.corp.invalid":  netip.MustParseAddr("127.0.0.1"),
		"leak.corp.invalid": netip.MustParseAddr("203.0.113.9"), // resolved through VPN DNS but outside ROUTES
	})
	loop := netip.MustParseAddr("127.0.0.1")

	c, code := e.dial(t, 1, "", loop, e.echoPort(), 1)
	if code != repOK {
		t.Fatalf("address inside ROUTES: reply %#x", code)
	}
	assertEcho(t, c)

	c, code = e.dial(t, 3, "svc.corp.invalid", netip.Addr{}, e.echoPort(), 1)
	if code != repOK {
		t.Fatalf("name resolving inside ROUTES: reply %#x", code)
	}
	assertEcho(t, c)

	for name, tc := range map[string]struct {
		atyp byte
		host string
		ip   netip.Addr
	}{
		"public IP":              {1, "", netip.MustParseAddr("192.0.2.1")},
		"cluster IP":             {1, "", netip.MustParseAddr("10.43.0.1")},
		"name resolving outside": {3, "leak.corp.invalid", netip.Addr{}},
	} {
		if _, code := e.dial(t, tc.atyp, tc.host, tc.ip, 443, 1); code != repNotAllowed {
			t.Errorf("%s: reply %#x, want %#x (refused)", name, code, repNotAllowed)
		}
	}
	if _, code := e.dial(t, 3, "nosuch.corp.invalid", netip.Addr{}, 443, 1); code != repHostUnreach {
		t.Errorf("unresolvable name: reply %#x", code)
	}
}

func TestSocksRefusesWhileTunnelDown(t *testing.T) {
	e := newSocksEnv(t, stubLookup{})
	e.up.Store(false)
	if _, code := e.dial(t, 1, "", netip.MustParseAddr("127.0.0.1"), e.echoPort(), 1); code != repNetUnreach {
		t.Fatalf("tunnel down must refuse even ROUTES addresses (they would leave via the pod's default route): %#x", code)
	}
}

func TestSocksProtocolEdges(t *testing.T) {
	e := newSocksEnv(t, stubLookup{})
	if _, code := e.dial(t, 1, "", netip.MustParseAddr("127.0.0.1"), e.echoPort(), 2); code != repCmdNotSupp {
		t.Errorf("BIND must be unsupported, got %#x", code)
	}
	c, err := net.Dial("tcp", e.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = c.Write([]byte{5, 1, 2}) // only username/password offered
	m := make([]byte, 2)
	if _, err := io.ReadFull(c, m); err != nil || m[1] != 0xFF {
		t.Errorf("no acceptable method must reply 0xFF, got %v %v", m, err)
	}
}

func TestSocksActiveCount(t *testing.T) {
	e := newSocksEnv(t, stubLookup{})
	c, code := e.dial(t, 1, "", netip.MustParseAddr("127.0.0.1"), e.echoPort(), 1)
	if code != repOK {
		t.Fatal(code)
	}
	waitFor(t, func() bool { return e.srv.Active() == 1 }, "one active connection")
	c.Close()
	waitFor(t, func() bool { return e.srv.Active() == 0 }, "no active connections")
}

func TestSocksConnectionCap(t *testing.T) {
	e := newSocksEnv(t, stubLookup{}, func(s *SocksServer) { s.MaxConns = 2 })
	loop := netip.MustParseAddr("127.0.0.1")
	c1, _ := e.dial(t, 1, "", loop, e.echoPort(), 1)
	_, _ = e.dial(t, 1, "", loop, e.echoPort(), 1)
	waitFor(t, func() bool { return e.srv.Active() == 2 }, "two active connections")

	over, err := net.Dial("tcp", e.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer over.Close()
	_ = over.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = over.Write([]byte{5, 1, 0})
	if n, err := over.Read(make([]byte, 2)); err == nil {
		t.Fatalf("a connection beyond the cap must be closed without a reply, read %d bytes", n)
	}

	c1.Close()
	waitFor(t, func() bool { return e.srv.Active() == 1 }, "a slot to free up")
	c, code := e.dial(t, 1, "", loop, e.echoPort(), 1)
	if code != repOK {
		t.Fatalf("after a slot frees up: reply %#x", code)
	}
	assertEcho(t, c)
}

func TestSocksRelayIdleTimeoutResetsOnTraffic(t *testing.T) {
	e := newSocksEnv(t, stubLookup{}, func(s *SocksServer) { s.IdleTimeout = 300 * time.Millisecond })
	c, code := e.dial(t, 1, "", netip.MustParseAddr("127.0.0.1"), e.echoPort(), 1)
	if code != repOK {
		t.Fatal(code)
	}
	for i := 0; i < 8; i++ { // 800ms of steady traffic, longer than the idle timeout
		time.Sleep(100 * time.Millisecond)
		assertEcho(t, c)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a silent relay must be closed by the idle timeout, got %v", err)
	}
	waitFor(t, func() bool { return e.srv.Active() == 0 }, "idle relay to be released")
}

func TestSocksCloseAllEndsRelays(t *testing.T) {
	e := newSocksEnv(t, stubLookup{})
	// An upstream that never closes and never answers: only closing our side of it can end the relay.
	hold, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hold.Close() })
	go func() {
		for {
			c, err := hold.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
		}
	}()
	c, code := e.dial(t, 1, "", netip.MustParseAddr("127.0.0.1"), hold.Addr().(*net.TCPAddr).Port, 1)
	if code != repOK {
		t.Fatal(code)
	}
	waitFor(t, func() bool { return e.srv.Active() == 1 }, "one active relay")
	e.srv.CloseAll()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("CloseAll must end the relay, got %v", err)
	}
	waitFor(t, func() bool { return e.srv.Active() == 0 }, "relays to be released")
}

func TestSplitResolverChoice(t *testing.T) {
	r := NewSplitResolver([]string{"corp.invalid"}, "127.0.0.1:53")
	for host, want := range map[string]bool{
		"corp.invalid":       true,
		"app.corp.invalid":   true,
		"APP.Corp.Invalid.":  true,
		"a.b.corp.invalid":   true,
		"notcorp.invalid":    false,
		"corp.invalid.evil":  false,
		"example.com":        false,
		"localhost":          false,
		"corp.invalid.local": false,
	} {
		if got := r.viaVPN(host); got != want {
			t.Errorf("viaVPN(%q)=%v want %v", host, got, want)
		}
	}
	if NewSplitResolver([]string{"corp.invalid"}, "").viaVPN("app.corp.invalid") {
		t.Error("without VPN_DNS nothing can go to the VPN resolver")
	}
}

// fakeDNS answers every A query with ans and counts queries.
func fakeDNS(t *testing.T, ans [4]byte) (addr string, queries *atomic.Int64) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	queries = &atomic.Int64{}
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			queries.Add(1)
			q := buf[:n]
			i := 12
			for q[i] != 0 {
				i += int(q[i]) + 1
			}
			i++
			qtype, end := q[i:i+2], i+4
			an := byte(0)
			if qtype[1] == 1 {
				an = 1
			}
			resp := []byte{q[0], q[1], 0x81, 0x80, 0, 1, 0, an, 0, 0, 0, 0}
			resp = append(resp, q[12:end]...)
			if an == 1 {
				resp = append(resp, 0xC0, 0x0C, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, ans[0], ans[1], ans[2], ans[3])
			}
			_, _ = pc.WriteTo(resp, from)
		}
	}()
	return pc.LocalAddr().String(), queries
}

func TestSplitResolverVPNLookupIsBounded(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0") // a DNS server that never answers
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	r := NewSplitResolver([]string{"corp.invalid"}, pc.LocalAddr().String())
	r.timeout = 150 * time.Millisecond
	start := time.Now()
	if _, err := r.Lookup(t.Context(), "app.corp.invalid"); err == nil {
		t.Fatal("expected a timeout error")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("lookup took %v; the VPN DNS query must be bounded", d)
	}
	if NewSplitResolver(nil, "").timeout != 3*time.Second {
		t.Fatal("default lookup timeout must be 3s")
	}
}

func TestSplitResolverUsesVPNDNSOnlyForConfiguredDomains(t *testing.T) {
	vpnAddr, vpnQueries := fakeDNS(t, [4]byte{10, 9, 8, 7})
	sysAddr, sysQueries := fakeDNS(t, [4]byte{192, 0, 2, 5})
	r := NewSplitResolver([]string{"corp.invalid"}, vpnAddr)
	// Stand in for the system resolver with a second DNS server so the two paths are distinguishable.
	r.sys = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, sysAddr)
	}}

	ips, err := r.Lookup(t.Context(), "app.corp.invalid")
	if err != nil || len(ips) != 1 || ips[0] != netip.MustParseAddr("10.9.8.7") {
		t.Fatalf("VPN domain: %v %v", ips, err)
	}
	if vpnQueries.Load() == 0 || sysQueries.Load() != 0 {
		t.Fatalf("VPN domain went to the wrong server: vpn=%d sys=%d", vpnQueries.Load(), sysQueries.Load())
	}
	vpnBefore := vpnQueries.Load()
	ips, err = r.Lookup(t.Context(), "svc.example.invalid")
	if err != nil || len(ips) != 1 || ips[0] != netip.MustParseAddr("192.0.2.5") {
		t.Fatalf("other name: %v %v", ips, err)
	}
	if vpnQueries.Load() != vpnBefore || sysQueries.Load() == 0 {
		t.Fatalf("a non-VPN name must not reach VPN DNS: vpn=%d sys=%d", vpnQueries.Load(), sysQueries.Load())
	}
}
