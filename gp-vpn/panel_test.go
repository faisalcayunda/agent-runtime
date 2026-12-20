package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testToken = "0123456789abcdef"

func doReq(h http.Handler, method, path, user, pass, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if user != "" || pass != "" {
		r.SetBasicAuth(user, pass)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestPanelBasicAuth(t *testing.T) {
	h := NewPanel(newHarness(t).ctrl, testToken)
	cases := []struct {
		name       string
		user, pass string
		want       int
	}{
		{"no credentials", "", "", 401},
		{"wrong password", "me", "wrong", 401},
		{"prefix of the token", "me", testToken[:8], 401},
		{"token plus suffix", "me", testToken + "x", 401},
		{"empty username", "", testToken, 401},
		{"correct", "me", testToken, 200},
		{"any non-empty username", "someone-else", testToken, 200},
	}
	for _, path := range []string{"/", "/api/status"} {
		for _, tc := range cases {
			w := doReq(h, "GET", path, tc.user, tc.pass, "", nil)
			if w.Code != tc.want {
				t.Errorf("%s %s: got %d want %d", path, tc.name, w.Code, tc.want)
			}
			if tc.want == 401 && w.Header().Get("WWW-Authenticate") == "" {
				t.Errorf("%s %s: 401 without a challenge", path, tc.name)
			}
		}
	}
	// Every route is behind auth, including the unauthenticated-looking ones.
	for _, rt := range [][2]string{{"POST", "/api/connect"}, {"POST", "/api/disconnect"}, {"POST", "/api/callback"}, {"GET", "/saml"}} {
		if w := doReq(h, rt[0], rt[1], "", "", "", map[string]string{csrfHeader: "x"}); w.Code != 401 {
			t.Errorf("%s %s without credentials: %d", rt[0], rt[1], w.Code)
		}
	}
}

func TestPanelCannotBeFramed(t *testing.T) {
	h := NewPanel(newHarness(t).ctrl, testToken)
	w := doReq(h, "GET", "/", "me", testToken, "", nil)
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("panel CSP lacks frame-ancestors: %q", csp)
	}
	for _, r := range []*httptest.ResponseRecorder{w, doReq(h, "GET", "/api/status", "me", testToken, "", nil), doReq(h, "GET", "/", "", "", "", nil)} {
		if got := r.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("status %d: X-Frame-Options = %q, want DENY", r.Code, got)
		}
	}
}

func TestPanelPostNeedsCustomHeader(t *testing.T) {
	h := NewPanel(newHarness(t).ctrl, testToken)
	if w := doReq(h, "POST", "/api/disconnect", "me", testToken, "", nil); w.Code != 403 {
		t.Fatalf("cross-site style POST must be refused, got %d", w.Code)
	}
	if w := doReq(h, "POST", "/api/disconnect", "me", testToken, "", map[string]string{csrfHeader: "gp-vpn"}); w.Code != 200 {
		t.Fatalf("got %d", w.Code)
	}
}

func TestPanelLoginFlow(t *testing.T) {
	hn := newHarness(t)
	h := NewPanel(hn.ctrl, testToken)
	hdr := map[string]string{csrfHeader: "gp-vpn"}

	if w := doReq(h, "GET", "/saml", "me", testToken, "", nil); w.Code != 404 {
		t.Fatalf("/saml with nothing pending: %d", w.Code)
	}
	if w := doReq(h, "POST", "/api/callback", "me", testToken, validCallback("u", "c"), hdr); w.Code != 409 {
		t.Fatalf("callback while idle: %d", w.Code)
	}
	if w := doReq(h, "POST", "/api/connect", "me", testToken, "", hdr); w.Code != 202 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	if w := doReq(h, "POST", "/api/connect", "me", testToken, "", hdr); w.Code != 409 {
		t.Fatalf("second connect: %d", w.Code)
	}
	hn.waitState(t, StateAuthPending)
	waitFor(t, func() bool { _, ok := hn.ctrl.LoginPage(); return ok }, "login page")

	w := doReq(h, "GET", "/saml", "me", testToken, "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "idp") {
		t.Fatalf("/saml: %d %s", w.Code, w.Body)
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.HasPrefix(csp, "sandbox") {
		t.Fatalf("portal-supplied HTML must be sandboxed, CSP=%q", csp)
	}
	if st := doReq(h, "GET", "/api/status", "me", testToken, "", nil).Body.String(); !strings.Contains(st, `"login_path":"/saml"`) {
		t.Fatalf("status lacks login path: %s", st)
	}

	w = doReq(h, "POST", "/api/callback", "me", testToken, "SECRETPAYLOAD", hdr)
	if w.Code != 400 || strings.Contains(w.Body.String(), "SECRETPAYLOAD") {
		t.Fatalf("bad callback: %d %s", w.Code, w.Body)
	}
	if w := doReq(h, "POST", "/api/callback", "me", testToken, validCallback("u", "c"), hdr); w.Code != 202 {
		t.Fatalf("good callback: %d %s", w.Code, w.Body)
	}
	hn.waitState(t, StateUp)
}
