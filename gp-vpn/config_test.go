package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseRoutes(t *testing.T) {
	ok := []string{"10.20.30.0/24", "10.20.31.5/32", "10.1.0.0/16", "192.168.5.0/24", "172.16.0.0/12", "10.20.30.0/24, 10.20.31.5/32",
		"192.168.1.0/24", "192.168.1.5/32", "192.168.7.128/25", "192.168.250.1/32"}
	for _, r := range ok {
		if _, err := ParseRoutes(r); err != nil {
			t.Errorf("%q should be accepted: %v", r, err)
		}
	}
	bad := map[string]string{
		"10.0.0.0/8":                  "gateway-pushed range",
		"0.0.0.0/0":                   "default route",
		"10.0.0.0/7":                  "supernet of 10/8",
		"192.168.0.0/16":              "gateway-pushed range",
		"192.168.0.0/15":              "supernet of 192.168/16",
		"10.42.0.0/16":                "pod CIDR",
		"10.42.7.0/24":                "inside pod CIDR",
		"10.43.0.0/16":                "service CIDR",
		"10.43.9.9/32":                "inside service CIDR",
		"10.0.0.0/9":                  "contains the pod CIDR",
		"100.64.0.0/10":               "tailnet CGNAT",
		"100.100.100.1/32":            "inside tailnet CGNAT",
		"100.0.0.0/8":                 "contains tailnet CGNAT",
		"2001:db8::/32":               "IPv6",
		"nonsense":                    "not a CIDR",
		"10.20.30.0/24,10.0.0.0/8":    "one bad entry poisons the list",
		"":                            "empty",
		"127.0.0.0/8":                 "loopback",
		"127.0.0.1/32":                "inside loopback",
		"127.5.0.0/16":                "inside loopback",
		"0.0.0.0/1":                   "contains loopback and 0.0.0.0/8",
		"169.254.0.0/16":              "link-local",
		"169.254.169.254/32":          "inside link-local (metadata address)",
		"224.0.0.0/4":                 "multicast",
		"224.0.0.0/24":                "inside multicast",
		"239.1.1.1/32":                "inside multicast",
		"0.0.0.0/8":                   "this-network",
		"0.1.2.3/32":                  "inside 0.0.0.0/8",
		"192.168.0.0/17":              "shorter than /24 inside 192.168/16",
		"192.168.1.0/23":              "shorter than /24 inside 192.168/16",
		"192.168.200.0/20":            "shorter than /24 inside 192.168/16",
		"192.0.0.0/8":                 "supernet of 192.168/16",
		"10.20.30.0/24,10.20.30.0/24": "duplicate",
		"10.20.31.5/32,10.20.30.0/24,10.20.31.5/32": "duplicate, not adjacent",
		"10.20.30.0/24,10.20.30.9/24":               "duplicate once host bits are masked",
	}
	for r, why := range bad {
		if _, err := ParseRoutes(r); err == nil {
			t.Errorf("%q must be rejected (%s)", r, why)
		}
	}
	p, err := ParseRoutes("10.20.30.7/24")
	if err != nil || p[0].String() != "10.20.30.0/24" {
		t.Errorf("host bits should be masked: %v %v", p, err)
	}
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func goodEnv() map[string]string {
	return map[string]string{
		"PANEL_TOKEN": "0123456789abcdef", "PORTAL": "vpn.invalid",
		"ROUTES": "10.20.30.0/24,10.20.31.5/32", "VPN_DNS": "10.20.31.5", "DNS_DOMAINS": "Corp.Invalid, .Other.Invalid.",
	}
}

func TestLoadConfig(t *testing.T) {
	c, err := LoadConfig(env(goodEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if c.CookieMaxAge != 12*time.Hour || c.IdleTimeout != 30*time.Minute || c.Portal != "vpn.invalid" {
		t.Errorf("defaults: %+v", c)
	}
	if len(c.DNSDomains) != 2 || c.DNSDomains[0] != "corp.invalid" || c.DNSDomains[1] != "other.invalid" {
		t.Errorf("domains normalised wrong: %v", c.DNSDomains)
	}

	mut := func(k, v string) map[string]string { m := goodEnv(); m[k] = v; return m }
	bad := map[string]map[string]string{
		"empty token":          mut("PANEL_TOKEN", ""),
		"short token":          mut("PANEL_TOKEN", "short"),
		"15 char token":        mut("PANEL_TOKEN", "012345678901234"),
		"placeholder portal":   mut("PORTAL", placeholder),
		"portal with path":     mut("PORTAL", "vpn.invalid/x"),
		"placeholder routes":   mut("ROUTES", placeholder),
		"forbidden route":      mut("ROUTES", "10.20.31.5/32,10.0.0.0/8"),
		"dns not in routes":    mut("VPN_DNS", "10.20.99.9"),
		"dns needs a /32":      mut("ROUTES", "10.20.30.0/24"),
		"dns without domains":  mut("DNS_DOMAINS", ""),
		"domains without dns":  mut("VPN_DNS", ""),
		"bad cookie age":       mut("COOKIE_MAX_AGE", "soon"),
		"zero idle":            mut("IDLE_MINUTES", "0"),
		"ipv6 dns":             mut("VPN_DNS", "2001:db8::1"),
		"negative cookie age":  mut("COOKIE_MAX_AGE", "-1h"),
		"non-numeric idle":     mut("IDLE_MINUTES", "soon"),
		"portal with userinfo": mut("PORTAL", "a@vpn.invalid"),
		"portal option":        mut("PORTAL", "--script=sh"),
		"portal single dash":   mut("PORTAL", "-vpn.invalid"),
		"portal leading dot":   mut("PORTAL", ".vpn.invalid"),
		"portal with space":    mut("PORTAL", "vpn.invalid --foo"),
		"portal bad port":      mut("PORTAL", "vpn.invalid:https"),
		"portal huge port":     mut("PORTAL", "vpn.invalid:123456"),
		"portal with query":    mut("PORTAL", "vpn.invalid?x=1"),
		"portal ipv6 literal":  mut("PORTAL", "[::1]"),
		"portal underscore":    mut("PORTAL", "vpn_x.invalid"),
	}
	for name, m := range bad {
		if _, err := LoadConfig(env(m)); err == nil {
			t.Errorf("%s: should fail", name)
		}
	}

	m := goodEnv()
	m["COOKIE_MAX_AGE"], m["IDLE_MINUTES"] = placeholder, placeholder // the base ConfigMap ships these as placeholders
	if c, err := LoadConfig(env(m)); err != nil || c.CookieMaxAge != 12*time.Hour || c.IdleTimeout != 30*time.Minute {
		t.Errorf("placeholder optional values should fall back to defaults: %+v %v", c, err)
	}
	m["COOKIE_MAX_AGE"], m["IDLE_MINUTES"] = "2h", "5"
	if c, _ := LoadConfig(env(m)); c.CookieMaxAge != 2*time.Hour || c.IdleTimeout != 5*time.Minute {
		t.Errorf("overrides ignored: %+v", c)
	}
	for _, p := range []string{"vpn.example.com:8443", "10.1.2.3", "a-b.c-d.example", "VPN.Example.COM", "vpn"} {
		m := goodEnv()
		m["PORTAL"] = p
		if c, err := LoadConfig(env(m)); err != nil || c.Portal != p {
			t.Errorf("portal %q should be accepted: %+v %v", p, c.Portal, err)
		}
	}
	m = goodEnv()
	m["PORTAL"] = "https://vpn.invalid/"
	if c, err := LoadConfig(env(m)); err != nil || c.Portal != "vpn.invalid" {
		t.Errorf("scheme and trailing slash should be stripped: %+v %v", c, err)
	}
}

func TestCookieStore(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	path := filepath.Join(t.TempDir(), "state", "cookie")
	cs := &CookieStore{Path: path, MaxAge: time.Hour, Now: clock.Now}

	if _, ok := cs.Load(); ok {
		t.Fatal("empty store")
	}
	if err := cs.Save(Session{Cookie: "abc", ConnectURL: "https://gw.invalid"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cookie file must be 0600: %v %v", fi, err)
	}
	if s, ok := cs.Load(); !ok || s.Cookie != "abc" || s.ConnectURL != "https://gw.invalid" {
		t.Fatalf("roundtrip: %+v %v", s, ok)
	}
	clock.Advance(59 * time.Minute)
	if _, ok := cs.Load(); !ok {
		t.Fatal("still valid at 59m")
	}
	clock.Advance(2 * time.Minute)
	if _, ok := cs.Load(); ok || cs.Exists() {
		t.Fatal("expired cookie must be refused and deleted")
	}

	_ = os.WriteFile(path, []byte("not json"), 0o600)
	if _, ok := cs.Load(); ok || cs.Exists() {
		t.Fatal("corrupt cookie must be refused and deleted")
	}
	_ = cs.Save(Session{Cookie: "x"})
	cs.Delete()
	if cs.Exists() {
		t.Fatal("delete")
	}
}
