package main

// This file is the single place that knows how the GlobalProtect login and the
// openconnect command lines work. Everything marked "unverified:" is an
// assumption from research (openconnect v9.12 source, community notes) that has
// not been run against the real portal; run with LOG_LEVEL=debug on the first
// login and adjust here.

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	tunDev       = "tun0"
	vpnSlicePath = "/opt/vpn-slice/bin/vpn-slice"
	callbackPfx  = "globalprotectcallback:"

	// Checked with curl against the portal: without these the portal answers
	// "CAS is not supported by the client".
	preloginQuery = "tmp=tmp&clientVer=4100&clientos=Linux&clientgpversion=6.2.0-1&cas-support=yes&default-browser=0"
	userAgent     = "PAN GlobalProtect"

	// openconnect v9.12 auth-globalprotect.c keeps a --usergroup path that
	// contains ".esp" as the prelogin URL path (so our query survives) and
	// treats ":<field>" as "SAML is done, send this secret in <field>".
	// unverified: that the portal accepts getconfig.esp with prelogin-cookie
	// and that the gateway login then proceeds with portal-userauthcookie.
	authUsergroup = "global-protect/prelogin.esp?" + preloginQuery + ":prelogin-cookie"
)

// Login is what the user must open in a browser to authenticate.
type Login struct {
	URL     string        // IdP URL (REDIRECT method), https only
	HTML    string        // auto-submitting form page (POST method)
	Timeout time.Duration // how long the portal keeps the SAML request valid
}

// Callback is the parsed result of the browser login.
type Callback struct{ User, PreloginCookie string }

// Session is a reusable openconnect cookie and the gateway URL it belongs to.
type Session struct {
	Cookie     string
	ConnectURL string
}

// Authenticator performs the two network steps of a SAML login.
type Authenticator interface {
	// Begin asks the portal for the SAML request.
	Begin(ctx context.Context) (Login, error)
	// Exchange turns the browser callback into an openconnect session.
	Exchange(ctx context.Context, cb Callback) (Session, error)
}

// GPAuth is the real Authenticator.
type GPAuth struct {
	Portal string
	HTTP   *http.Client
	Runner Runner
	Log    *slog.Logger
}

type preloginResponse struct {
	Status      string `xml:"status"`
	Msg         string `xml:"msg"` // unverified: element name of the error text
	SAMLMethod  string `xml:"saml-auth-method"`
	SAMLRequest string `xml:"saml-request"`
	CASAuth     string `xml:"cas-auth"`
	SAMLTimeout int    `xml:"saml-request-timeout"`
}

// Begin implements Authenticator.
func (a *GPAuth) Begin(ctx context.Context) (Login, error) {
	// unverified: parameters in the query string of a POST (openconnect does the
	// same); the portal may want them in the form body instead.
	u := "https://" + a.Portal + "/global-protect/prelogin.esp?" + preloginQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return Login{}, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return Login{}, fmt.Errorf("prelogin request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Login{}, fmt.Errorf("prelogin read failed: %w", err)
	}
	var pr preloginResponse
	if err := xml.Unmarshal(body, &pr); err != nil {
		return Login{}, fmt.Errorf("prelogin response is not XML (HTTP %d)", resp.StatusCode)
	}
	a.Log.Debug("prelogin", "http", resp.StatusCode, "status", pr.Status, "msg", pr.Msg,
		"cas_auth", pr.CASAuth, "saml_method", pr.SAMLMethod, "saml_request_len", len(pr.SAMLRequest),
		"timeout_s", pr.SAMLTimeout)
	if pr.SAMLRequest == "" {
		return Login{}, fmt.Errorf("portal did not offer SAML login (status %q, %s)", pr.Status, pr.Msg)
	}
	raw, err := base64.StdEncoding.DecodeString(stripSpace(pr.SAMLRequest))
	if err != nil {
		return Login{}, errors.New("saml-request is not valid base64")
	}
	l := Login{Timeout: time.Duration(pr.SAMLTimeout) * time.Second}
	if l.Timeout <= 0 {
		l.Timeout = 10 * time.Minute
	}
	switch strings.ToUpper(strings.TrimSpace(pr.SAMLMethod)) {
	case "POST": // base64 of an HTML page that auto-submits to the IdP (openconnect wraps it in a data: URL)
		l.HTML = string(raw)
	case "REDIRECT": // base64 of the IdP URL
		if u, err := url.Parse(string(raw)); err != nil || u.Scheme != "https" {
			return Login{}, errors.New("saml-request redirect is not an https URL")
		}
		l.URL = string(raw)
	default:
		return Login{}, fmt.Errorf("unknown saml-auth-method %q", pr.SAMLMethod)
	}
	return l, nil
}

// Exchange implements Authenticator.
func (a *GPAuth) Exchange(ctx context.Context, cb Callback) (Session, error) {
	args := []string{
		"--protocol=gp", "--authenticate", "--non-inter",
		"--user=" + cb.User, "--usergroup=" + authUsergroup, "--passwd-on-stdin",
		"--", a.Portal, // "--": a host can never be read as an option
	}
	out, err := a.Runner.Run(ctx, cb.PreloginCookie+"\n", "openconnect", args...)
	if err != nil {
		return Session{}, fmt.Errorf("openconnect authenticate failed: %w", err)
	}
	return parseAuthenticateOutput(out)
}

// parseAuthenticateOutput reads the KEY='value' lines printed by --authenticate.
// The output is never included in an error: it contains the cookie.
func parseAuthenticateOutput(out string) (Session, error) {
	var s Session
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.TrimSuffix(strings.TrimPrefix(v, "'"), "'")
		switch k {
		case "COOKIE":
			s.Cookie = v
		case "CONNECT_URL":
			s.ConnectURL = v
		}
	}
	if s.Cookie == "" {
		return Session{}, errors.New("openconnect printed no cookie")
	}
	return s, nil
}

// connectArgs builds the long-running openconnect command. ROUTES is the only
// input to the vpn-slice script string and is validated CIDR text, so the shell
// string openconnect runs cannot carry anything else.
func connectArgs(cfg Config, s Session) []string {
	script := vpnSlicePath + " --no-host-names --no-ns-hosts"
	args := []string{"--protocol=gp", "--cookie-on-stdin", "--non-inter", "--interface=" + tunDev}
	if cfg.Debug {
		script += " --verbose"
		args = append(args, "-v")
	}
	for _, r := range cfg.Routes {
		script += " " + r.String()
	}
	args = append(args, "--script="+script)
	target := s.ConnectURL
	if target == "" {
		target = cfg.Portal
	}
	// unverified: that CONNECT_URL (the gateway) is accepted as the target with --cookie-on-stdin.
	return append(args, "--", target)
}

// ParseCallback extracts the SAML result from what the user pasted: the
// globalprotectcallback:<base64> URL, or just the base64 part. Errors never
// echo the input.
func ParseCallback(s string) (Callback, error) {
	s = strings.Trim(strings.TrimSpace(s), `"'`)
	if len(s) >= len(callbackPfx) && strings.EqualFold(s[:len(callbackPfx)], callbackPfx) {
		s = s[len(callbackPfx):]
	}
	if u, err := url.PathUnescape(s); err == nil {
		s = u
	}
	raw, err := decodeBase64Any(stripSpace(s))
	if err != nil {
		return Callback{}, errors.New("callback is not valid base64")
	}
	// unverified: the decoded payload layout. Accept XML-ish <name>value</name>
	// elements and, as a fallback, key=value&key=value pairs.
	f := func(name string) string {
		if v := xmlField(string(raw), name); v != "" {
			return v
		}
		if q, err := url.ParseQuery(string(raw)); err == nil {
			return q.Get(name)
		}
		return ""
	}
	if st := f("saml-auth-status"); st != "" && st != "1" {
		return Callback{}, errors.New("callback reports a failed SAML login")
	}
	cb := Callback{User: f("saml-username"), PreloginCookie: f("prelogin-cookie")}
	if cb.User == "" || cb.PreloginCookie == "" {
		return Callback{}, errors.New("callback is missing saml-username or prelogin-cookie")
	}
	return cb, nil
}

func xmlField(s, name string) string {
	open, closeTag := "<"+name+">", "</"+name+">"
	i := strings.Index(s, open)
	if i < 0 {
		return ""
	}
	rest := s[i+len(open):]
	j := strings.Index(rest, closeTag)
	if j < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:j])
}

func decodeBase64Any(s string) ([]byte, error) {
	var err error
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		var b []byte
		if b, err = enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, err
}

func stripSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, s)
}
