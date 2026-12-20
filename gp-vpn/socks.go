package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// SOCKS5 reply codes (RFC 1928).
const (
	repOK          = 0x00
	repGeneral     = 0x01
	repNotAllowed  = 0x02
	repNetUnreach  = 0x03
	repHostUnreach = 0x04
	repRefused     = 0x05
	repCmdNotSupp  = 0x07
	repAddrNotSupp = 0x08
)

const (
	maxSocksConns    = 256
	relayIdleTimeout = 10 * time.Minute
	vpnLookupTimeout = 3 * time.Second
)

// Lookuper resolves a hostname to IPv4 addresses.
type Lookuper interface {
	Lookup(ctx context.Context, host string) ([]netip.Addr, error)
}

// SplitResolver sends names under DNS_DOMAINS to VPN_DNS and everything else to
// the system resolver, without touching the pod's resolv.conf.
type SplitResolver struct {
	domains []string
	vpn     *net.Resolver
	sys     *net.Resolver
	timeout time.Duration // per lookup against the VPN DNS
}

// NewSplitResolver builds a resolver; dnsAddr is "ip:53" of the VPN DNS server.
func NewSplitResolver(domains []string, dnsAddr string) *SplitResolver {
	r := &SplitResolver{domains: domains, sys: net.DefaultResolver, timeout: vpnLookupTimeout}
	if dnsAddr != "" {
		r.vpn = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, dnsAddr) // network is udp, or tcp on truncation
			},
		}
	}
	return r
}

func (r *SplitResolver) viaVPN(host string) bool {
	if r.vpn == nil {
		return false
	}
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	for _, d := range r.domains {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

// Lookup implements Lookuper.
func (r *SplitResolver) Lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if !r.viaVPN(host) {
		return r.sys.LookupNetIP(ctx, "ip4", host)
	}
	// The pod's resolv.conf has ndots:5, so a relative name would be tried against the whole search
	// list first, and each of those queries would reach the VPN DNS: query the absolute name, bounded.
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	return r.vpn.LookupNetIP(ctx, "ip4", strings.TrimSuffix(host, ".")+".")
}

// SocksServer is a CONNECT-only, no-auth SOCKS5 server. It only dials
// addresses inside routes, and only while the tunnel is up: with the tunnel down
// a ROUTES address would leave through the pod's default route instead.
type SocksServer struct {
	Routes   []netip.Prefix
	Resolver Lookuper
	Up       func() bool
	Log      *slog.Logger
	// MaxConns and IdleTimeout default to maxSocksConns and relayIdleTimeout when zero.
	MaxConns    int
	IdleTimeout time.Duration

	active atomic.Int64
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

// Active is the number of open client connections.
func (s *SocksServer) Active() int { return int(s.active.Load()) }

func (s *SocksServer) allowed(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range s.Routes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func (s *SocksServer) track(c net.Conn) {
	s.mu.Lock()
	if s.conns == nil {
		s.conns = map[net.Conn]struct{}{}
	}
	s.conns[c] = struct{}{}
	s.mu.Unlock()
}

func (s *SocksServer) untrack(c net.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

// CloseAll closes every open client and upstream connection, which ends all relays.
func (s *SocksServer) CloseAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		c.Close()
	}
}

// Serve accepts connections until ctx is cancelled, then closes them and waits.
func (s *SocksServer) Serve(ctx context.Context, ln net.Listener) {
	maxConns := s.MaxConns
	if maxConns <= 0 {
		maxConns = maxSocksConns
	}
	go func() {
		<-ctx.Done()
		ln.Close()
		s.CloseAll()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil {
				s.Log.Error("socks accept failed", "err", err)
			}
			break
		}
		if int(s.active.Load()) >= maxConns {
			s.Log.Warn("socks connection cap reached; refusing", "cap", maxConns)
			c.Close()
			continue
		}
		s.track(c)
		s.active.Add(1)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.active.Add(-1)
			defer func() {
				s.untrack(c)
				c.Close()
			}()
			s.handle(ctx, c)
		}()
	}
	s.wg.Wait()
}

func (s *SocksServer) handle(ctx context.Context, c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	noAuth := false
	for _, m := range methods {
		noAuth = noAuth || m == 0
	}
	if !noAuth {
		_, _ = c.Write([]byte{5, 0xFF})
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil || req[0] != 5 {
		return
	}
	host, addr, ok := readAddr(c, req[3])
	if !ok {
		reply(c, repAddrNotSupp, nil)
		return
	}
	var port [2]byte
	if _, err := io.ReadFull(c, port[:]); err != nil {
		return
	}
	if req[1] != 1 { // CONNECT only
		reply(c, repCmdNotSupp, nil)
		return
	}
	if !s.Up() {
		reply(c, repNetUnreach, nil)
		return
	}

	cands := []netip.Addr{addr}
	if host != "" {
		var err error
		if cands, err = s.Resolver.Lookup(ctx, host); err != nil || len(cands) == 0 {
			s.Log.Debug("socks resolve failed", "host", host, "err", err)
			reply(c, repHostUnreach, nil)
			return
		}
	}
	var dst netip.Addr
	for _, a := range cands {
		if s.allowed(a) {
			dst = a.Unmap()
			break
		}
	}
	if !dst.IsValid() {
		s.Log.Info("socks destination outside ROUTES refused")
		reply(c, repNotAllowed, nil)
		return
	}

	target := net.JoinHostPort(dst.String(), strconv.Itoa(int(port[0])<<8|int(port[1])))
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var d net.Dialer
	up, err := d.DialContext(dctx, "tcp", target)
	if err != nil {
		s.Log.Debug("socks dial failed", "host", host, "err", err)
		code := byte(repHostUnreach)
		if errors.Is(err, syscall.ECONNREFUSED) {
			code = repRefused
		}
		reply(c, code, nil)
		return
	}
	defer up.Close()
	s.track(up)
	defer s.untrack(up)
	// Re-check after registering: a teardown that began during the dial either closed up
	// already (CloseAll ran after track) or has left the up state, which is seen here.
	if !s.Up() {
		reply(c, repNetUnreach, nil)
		return
	}
	reply(c, repOK, up.LocalAddr())
	_ = c.SetDeadline(time.Time{})
	idle := s.IdleTimeout
	if idle <= 0 {
		idle = relayIdleTimeout
	}
	relay(c, up, idle)
}

// readAddr reads DST.ADDR: a hostname (host != "") or an IP literal.
func readAddr(c net.Conn, atyp byte) (host string, ip netip.Addr, ok bool) {
	switch atyp {
	case 1, 4:
		b := make([]byte, 4)
		if atyp == 4 {
			b = make([]byte, 16)
		}
		if _, err := io.ReadFull(c, b); err != nil {
			return "", ip, false
		}
		ip, _ = netip.AddrFromSlice(b)
		return "", ip, true
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil || l[0] == 0 {
			return "", ip, false
		}
		b := make([]byte, l[0])
		if _, err := io.ReadFull(c, b); err != nil {
			return "", ip, false
		}
		return string(b), ip, true
	}
	return "", ip, false
}

func reply(c net.Conn, code byte, bound net.Addr) {
	out := []byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0}
	if t, ok := bound.(*net.TCPAddr); ok {
		if ip4 := t.IP.To4(); ip4 != nil {
			copy(out[4:8], ip4)
			out[8], out[9] = byte(t.Port>>8), byte(t.Port)
		}
	}
	_, _ = c.Write(out)
}

// idleReader pushes the shared idle timer back on every read that returns data.
type idleReader struct {
	r    io.Reader
	t    *time.Timer
	idle time.Duration
}

func (i idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.t.Reset(i.idle)
	}
	return n, err
}

// relay copies both ways and closes both ends when neither direction moved data for idle.
func relay(a, b net.Conn, idle time.Duration) {
	t := time.AfterFunc(idle, func() { a.Close(); b.Close() })
	defer t.Stop()
	var wg sync.WaitGroup
	wg.Add(2)
	pipe := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, idleReader{src, t, idle})
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	go pipe(a, b)
	go pipe(b, a)
	wg.Wait()
}
