package main

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// placeholder is the value the base ConfigMap ships with; an overlay must replace it.
const placeholder = "GANTI_DI_OVERLAY"

const minTokenLen = 16

// Config is the validated process configuration.
type Config struct {
	Portal       string // host[:port] of the GlobalProtect portal
	Routes       []netip.Prefix
	VPNDNS       netip.Addr // zero when split DNS is not used
	DNSDomains   []string
	PanelToken   string
	CookieMaxAge time.Duration
	IdleTimeout  time.Duration
	StateDir     string
	TSSocket     string
	Debug        bool
}

// Routes that must never be installed or advertised. The pod and service CIDRs
// and the tailnet CGNAT range would break the cluster or Tailscale if the VPN
// captured them; loopback, link-local, multicast and 0.0.0.0/8 are never VPN space.
var forbiddenOverlap = mustPrefixes("10.42.0.0/16", "10.43.0.0/16", "100.64.0.0/10",
	"127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/4", "0.0.0.0/8")

// Inside 192.168.0.0/16 only /24 and longer are allowed: the gateway pushes the whole /16, and a
// /32 (the VPN DNS server) or a /24 is the widest slice worth capturing.
const minBitsIn192 = 24

var in192 = netip.MustParsePrefix("192.168.0.0/16")

// The gateway pushes these two; they are only acceptable as narrower sub-ranges.
// A route equal to or broader than either (including 0.0.0.0/0) is rejected.
var tooBroad = mustPrefixes("10.0.0.0/8", "192.168.0.0/16")

func mustPrefixes(s ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(s))
	for i, v := range s {
		out[i] = netip.MustParsePrefix(v)
	}
	return out
}

// LoadConfig reads and validates the environment. get is os.Getenv in production.
func LoadConfig(get func(string) string) (Config, error) {
	val := func(k string) string {
		v := strings.TrimSpace(get(k))
		if v == placeholder {
			return ""
		}
		return v
	}
	var c Config
	var err error

	c.PanelToken = get("PANEL_TOKEN")
	if len(c.PanelToken) < minTokenLen {
		return c, fmt.Errorf("PANEL_TOKEN must be set and at least %d characters", minTokenLen)
	}
	if c.Portal, err = parsePortal(val("PORTAL")); err != nil {
		return c, err
	}
	if c.Routes, err = ParseRoutes(val("ROUTES")); err != nil {
		return c, err
	}
	c.DNSDomains = splitDomains(val("DNS_DOMAINS"))
	if v := val("VPN_DNS"); v != "" {
		if c.VPNDNS, err = netip.ParseAddr(v); err != nil || !c.VPNDNS.Is4() {
			return c, errors.New("VPN_DNS must be an IPv4 address")
		}
	}
	if (len(c.DNSDomains) > 0) != c.VPNDNS.IsValid() {
		return c, errors.New("DNS_DOMAINS and VPN_DNS must be set together")
	}
	if c.VPNDNS.IsValid() && !containsPrefix(c.Routes, netip.PrefixFrom(c.VPNDNS, 32)) {
		return c, errors.New("VPN_DNS must also be listed in ROUTES as a /32")
	}

	c.CookieMaxAge = 12 * time.Hour
	if v := val("COOKIE_MAX_AGE"); v != "" {
		if c.CookieMaxAge, err = time.ParseDuration(v); err != nil || c.CookieMaxAge <= 0 {
			return c, errors.New("COOKIE_MAX_AGE must be a positive duration such as 12h")
		}
	}
	c.IdleTimeout = 30 * time.Minute
	if v := val("IDLE_MINUTES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return c, errors.New("IDLE_MINUTES must be a positive integer")
		}
		c.IdleTimeout = time.Duration(n) * time.Minute
	}

	c.StateDir = orDefault(val("STATE_DIR"), "/var/lib/gp-vpn")
	c.TSSocket = orDefault(val("TS_SOCKET"), "/var/run/tailscale/tailscaled.sock")
	c.Debug = strings.EqualFold(val("LOG_LEVEL"), "debug")
	return c, nil
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func parsePortal(v string) (string, error) {
	v = strings.TrimSuffix(strings.TrimPrefix(v, "https://"), "/")
	if v == "" {
		return "", errors.New("PORTAL is not set")
	}
	if !portalRe.MatchString(v) {
		return "", errors.New("PORTAL must be a host or host:port (letters, digits, dots, hyphens; not starting with - or .)")
	}
	return v, nil
}

// portalRe also keeps a value such as "--script=sh" away from the openconnect command line.
var portalRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*(:[0-9]{1,5})?$`)

func splitDomains(csv string) []string {
	var out []string
	for _, d := range strings.Split(csv, ",") {
		d = strings.Trim(strings.ToLower(strings.TrimSpace(d)), ".")
		if d != "" {
			out = append(out, d)
		}
	}
	return out
}

func containsPrefix(ps []netip.Prefix, p netip.Prefix) bool {
	for _, x := range ps {
		if x == p {
			return true
		}
	}
	return false
}

// ParseRoutes parses a comma separated IPv4 CIDR list and enforces the route
// invariants: nothing broader than the gateway-pushed ranges and nothing that
// touches cluster or tailnet address space.
func ParseRoutes(csv string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.Split(csv, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, fmt.Errorf("ROUTES: %q is not a CIDR", f)
		}
		if !p.Addr().Is4() {
			return nil, fmt.Errorf("ROUTES: %s is not IPv4", p)
		}
		p = p.Masked()
		for _, bad := range forbiddenOverlap {
			if p.Overlaps(bad) {
				return nil, fmt.Errorf("ROUTES: %s overlaps forbidden range %s", p, bad)
			}
		}
		for _, broad := range tooBroad {
			if p.Bits() <= broad.Bits() && p.Overlaps(broad) {
				return nil, fmt.Errorf("ROUTES: %s is as broad as forbidden range %s", p, broad)
			}
		}
		if p.Overlaps(in192) && p.Bits() < minBitsIn192 {
			return nil, fmt.Errorf("ROUTES: %s inside %s must be /%d or longer", p, in192, minBitsIn192)
		}
		if containsPrefix(out, p) {
			return nil, fmt.Errorf("ROUTES: %s is listed twice", p)
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, errors.New("ROUTES is not set")
	}
	return out, nil
}

func routesCSV(ps []netip.Prefix) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = p.String()
	}
	return strings.Join(s, ",")
}
