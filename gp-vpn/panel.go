package main

import (
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

//go:embed static/index.html
var indexHTML []byte

const csrfHeader = "X-Requested-With"

// NewPanel returns the panel handler. Every route requires HTTP Basic auth with
// the panel token as password; POSTs also need a custom header, which a
// cross-site form or simple request cannot set, so the browser's cached
// credentials cannot be replayed by another site.
func NewPanel(c *Controller, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy",
			"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, c.Status())
	})
	mux.HandleFunc("POST /api/connect", func(w http.ResponseWriter, _ *http.Request) {
		if err := c.Connect(); err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusAccepted, c.Status())
	})
	mux.HandleFunc("POST /api/disconnect", func(w http.ResponseWriter, _ *http.Request) {
		c.Disconnect()
		writeJSON(w, http.StatusOK, c.Status())
	})
	mux.HandleFunc("POST /api/callback", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body too large"})
			return
		}
		switch err := c.Callback(string(body)); {
		case err == nil:
			writeJSON(w, http.StatusAccepted, c.Status())
		case errors.Is(err, ErrNotPending):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default: // the message never echoes the payload
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
	})
	// The login page for the browser: for the POST method the portal hands us an
	// auto-submitting HTML form, which a data: URL link cannot deliver (browsers
	// block top-level data: navigation), so the panel serves it itself.
	mux.HandleFunc("GET /saml", func(w http.ResponseWriter, r *http.Request) {
		l, ok := c.LoginPage()
		if !ok {
			http.Error(w, "no login pending", http.StatusNotFound)
			return
		}
		if l.URL != "" {
			http.Redirect(w, r, l.URL, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// An opaque origin: the portal-supplied page can submit its form but cannot call the panel API.
		w.Header().Set("Content-Security-Policy", "sandbox allow-forms allow-scripts")
		_, _ = io.WriteString(w, l.HTML)
	})
	return secure(token, mux)
}

func secure(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		user, pass, ok := r.BasicAuth()
		got := sha256.Sum256([]byte(pass)) // fixed-length digests: constant-time compare without a length leak
		if !ok || user == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="gp-vpn"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get(csrfHeader) == "" {
			http.Error(w, "missing "+csrfHeader+" header", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
