package main

import (
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestParseCallback(t *testing.T) {
	xml := "<saml-auth-status>1</saml-auth-status><saml-username>someone</saml-username><prelogin-cookie>SECRETCOOKIE</prelogin-cookie>"
	want := Callback{User: "someone", PreloginCookie: "SECRETCOOKIE"}
	ok := map[string]string{
		"prefixed xml":     callbackPfx + b64(xml),
		"bare base64":      b64(xml),
		"quoted":           `"` + callbackPfx + b64(xml) + `"`,
		"whitespace":       "  " + callbackPfx + b64(xml)[:10] + "\n" + b64(xml)[10:] + " ",
		"query payload":    callbackPfx + b64("saml-auth-status=1&saml-username=someone&prelogin-cookie=SECRETCOOKIE"),
		"uppercase prefix": "GlobalProtectCallback:" + b64(xml),
		"url-escaped pad":  callbackPfx + strings.ReplaceAll(base64.StdEncoding.EncodeToString([]byte(xml+" ")), "=", "%3D"),
		"no status field":  callbackPfx + b64("<saml-username>someone</saml-username><prelogin-cookie>SECRETCOOKIE</prelogin-cookie>"),
	}
	for name, in := range ok {
		got, err := ParseCallback(in)
		if err != nil || got != want {
			t.Errorf("%s: got %+v err %v", name, got, err)
		}
	}
	bad := map[string]string{
		"failed status": callbackPfx + b64("<saml-auth-status>0</saml-auth-status><saml-username>u</saml-username><prelogin-cookie>SECRETCOOKIE</prelogin-cookie>"),
		"no cookie":     callbackPfx + b64("<saml-username>u</saml-username>"),
		"no user":       callbackPfx + b64("<prelogin-cookie>SECRETCOOKIE</prelogin-cookie>"),
		"not base64":    "SECRETCOOKIE is not base64!!",
		"empty":         "",
	}
	for name, in := range bad {
		_, err := ParseCallback(in)
		if err == nil {
			t.Errorf("%s: should fail", name)
		} else if strings.Contains(err.Error(), "SECRETCOOKIE") {
			t.Errorf("%s: error echoes the payload: %v", name, err)
		}
	}
}

func TestParseAuthenticateOutput(t *testing.T) {
	s, err := parseAuthenticateOutput("COOKIE='authcookie=abc&user=u'\nHOST='gw.invalid'\nCONNECT_URL='https://gw.invalid/ssl-vpn'\nFINGERPRINT='pin-sha256:x'\nRESOLVE=\n")
	if err != nil || s.Cookie != "authcookie=abc&user=u" || s.ConnectURL != "https://gw.invalid/ssl-vpn" {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := parseAuthenticateOutput("HOST='gw'\nCOOKIE=SECRET-ish"); err != nil && strings.Contains(err.Error(), "SECRET") {
		t.Fatal("error echoes output")
	}
	if _, err := parseAuthenticateOutput("HOST='gw'\n"); err == nil {
		t.Fatal("missing cookie must fail")
	}
}

func TestConnectArgsInstallOnlyConfiguredRoutes(t *testing.T) {
	cfg := testConfig(t)
	args := connectArgs(cfg, Session{Cookie: "c"})
	script := ""
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--script="); ok {
			script = v
		}
	}
	if script != vpnSlicePath+" --no-host-names --no-ns-hosts 10.20.30.0/24 10.20.31.5/32" {
		t.Fatalf("script: %q", script)
	}
	for _, bad := range []string{"0.0.0.0/0", "10.0.0.0/8", "192.168.0.0/16"} {
		if strings.Contains(strings.Join(args, " "), bad) {
			t.Errorf("args contain %s", bad)
		}
	}
	if args[len(args)-1] != "vpn.invalid" || args[len(args)-2] != "--" {
		t.Errorf("without a saved gateway URL the portal is the target, after \"--\": %v", args)
	}
	// Whatever ends up as the target must not be parseable as an option.
	hostile := connectArgs(cfg, Session{ConnectURL: "--script=sh"})
	if hostile[len(hostile)-2] != "--" || hostile[len(hostile)-1] != "--script=sh" {
		t.Errorf("target must come after \"--\": %v", hostile)
	}
	cfg.Debug = true
	if !strings.Contains(strings.Join(connectArgs(cfg, Session{}), " "), "-v") {
		t.Error("debug should raise openconnect verbosity")
	}
}

func TestGPAuthExchange(t *testing.T) {
	r := newFakeRunner()
	r.ocOut = "COOKIE='the-cookie'\nCONNECT_URL='https://gw.invalid/ssl-vpn'\n"
	a := &GPAuth{Portal: "vpn.invalid", Runner: r}
	s, err := a.Exchange(t.Context(), Callback{User: "someone", PreloginCookie: "one-time"})
	if err != nil || s.Cookie != "the-cookie" {
		t.Fatalf("%+v %v", s, err)
	}
	calls, _, _ := r.snapshot()
	c := calls[0]
	if c.stdin != "one-time\n" {
		t.Errorf("prelogin cookie must go on stdin, got %q", c.stdin)
	}
	joined := strings.Join(c.args, " ")
	if strings.Contains(joined, "one-time") {
		t.Error("prelogin cookie leaked into argv")
	}
	for _, want := range []string{"--protocol=gp", "--authenticate", "--passwd-on-stdin", "--user=someone",
		"clientgpversion=6.2.0-1", "cas-support=yes", "default-browser=0", ":prelogin-cookie"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args lack %q: %s", want, joined)
		}
	}
	if c.args[len(c.args)-1] != "vpn.invalid" || c.args[len(c.args)-2] != "--" {
		t.Errorf("portal must be last, after \"--\": %v", c.args)
	}
}

func preloginServer(t *testing.T, xml string) *GPAuth {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodPost || r.URL.Path != "/global-protect/prelogin.esp" ||
			!strings.HasPrefix(r.UserAgent(), "PAN GlobalProtect") ||
			q.Get("clientgpversion") != "6.2.0-1" || q.Get("cas-support") != "yes" || q.Get("default-browser") != "0" {
			_, _ = io.WriteString(w, "<prelogin-response><status>Error</status><msg>CAS is not supported by the client</msg></prelogin-response>")
			return
		}
		_, _ = io.WriteString(w, xml)
	}))
	t.Cleanup(srv.Close)
	return &GPAuth{Portal: srv.Listener.Addr().String(), HTTP: srv.Client(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestGPAuthBegin(t *testing.T) {
	post := preloginServer(t, "<prelogin-response><status>Success</status><cas-auth>yes</cas-auth><saml-auth-method>POST</saml-auth-method>"+
		"<saml-request-timeout>600</saml-request-timeout><saml-request>"+b64("<form>idp</form>")+"</saml-request></prelogin-response>")
	l, err := post.Begin(t.Context())
	if err != nil || l.HTML != "<form>idp</form>" || l.URL != "" || l.Timeout != 600*time.Second {
		t.Fatalf("POST method: %+v %v", l, err)
	}

	redir := preloginServer(t, "<prelogin-response><status>Success</status><saml-auth-method>REDIRECT</saml-auth-method><saml-request>"+
		b64("https://idp.invalid/login?x=1")+"</saml-request></prelogin-response>")
	l, err = redir.Begin(t.Context())
	if err != nil || l.URL != "https://idp.invalid/login?x=1" || l.HTML != "" || l.Timeout != 10*time.Minute {
		t.Fatalf("REDIRECT method: %+v %v", l, err)
	}

	for name, xml := range map[string]string{
		"non-https redirect": "<prelogin-response><status>Success</status><saml-auth-method>REDIRECT</saml-auth-method><saml-request>" + b64("javascript:alert(1)") + "</saml-request></prelogin-response>",
		"unknown method":     "<prelogin-response><status>Success</status><saml-auth-method>PUT</saml-auth-method><saml-request>" + b64("x") + "</saml-request></prelogin-response>",
		"no saml":            "<prelogin-response><status>Success</status></prelogin-response>",
		"not xml":            "<html>",
		"bad base64":         "<prelogin-response><saml-auth-method>POST</saml-auth-method><saml-request>***</saml-request></prelogin-response>",
	} {
		if _, err := preloginServer(t, xml).Begin(t.Context()); err == nil {
			t.Errorf("%s: should fail", name)
		}
	}

	// A server that insists on the CAS parameters answers with the error text; we must send them.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<prelogin-response><status>Error</status><msg>CAS is not supported by the client</msg></prelogin-response>")
	}))
	defer srv.Close()
	bad := &GPAuth{Portal: srv.Listener.Addr().String(), HTTP: srv.Client(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if _, err := bad.Begin(t.Context()); err == nil || !strings.Contains(err.Error(), "CAS is not supported") {
		t.Fatalf("portal error text should surface: %v", err)
	}
}
