package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// CookieStore persists the openconnect session so a reconnect needs no browser login.
type CookieStore struct {
	Path   string
	MaxAge time.Duration
	Now    func() time.Time
}

type savedSession struct {
	Cookie     string    `json:"cookie"`
	ConnectURL string    `json:"connect_url"`
	SavedAt    time.Time `json:"saved_at"`
}

// Load returns the saved session if it exists and is younger than MaxAge.
// An expired or unreadable file is deleted.
func (c *CookieStore) Load() (Session, bool) {
	b, err := os.ReadFile(c.Path)
	if err != nil {
		return Session{}, false
	}
	var s savedSession
	if json.Unmarshal(b, &s) != nil || s.Cookie == "" || c.Now().Sub(s.SavedAt) >= c.MaxAge {
		c.Delete()
		return Session{}, false
	}
	return Session{Cookie: s.Cookie, ConnectURL: s.ConnectURL}, true
}

// Save writes the session with mode 0600 via a temp file and rename.
func (c *CookieStore) Save(s Session) error {
	b, err := json.Marshal(savedSession{Cookie: s.Cookie, ConnectURL: s.ConnectURL, SavedAt: c.Now()})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.Path), 0o700); err != nil {
		return err
	}
	tmp := c.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.Path)
}

// Delete removes the saved session.
func (c *CookieStore) Delete() { _ = os.Remove(c.Path) }

// Exists reports whether a file is present (age is not checked).
func (c *CookieStore) Exists() bool {
	_, err := os.Stat(c.Path)
	return err == nil
}
