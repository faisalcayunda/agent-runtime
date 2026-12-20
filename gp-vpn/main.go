// Command gp-vpn runs an on-demand GlobalProtect VPN inside one pod: a panel
// to switch it on and off, a SOCKS5 proxy into the tunnel, and a Tailscale
// subnet route that exists only while the tunnel is up.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		slog.Error("gp-vpn stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		return err
	}
	level := slog.LevelInfo
	if cfg.Debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Sessions and listeners run on life, which outlives the signal: on SIGTERM the
	// controller withdraws the routes first and only then is life ended.
	life, endLife := context.WithCancel(context.Background())
	defer endLife()

	runner := ExecRunner{Log: log}
	auth := &GPAuth{Portal: cfg.Portal, HTTP: &http.Client{Timeout: 20 * time.Second}, Runner: runner, Log: log}
	cookies := &CookieStore{Path: filepath.Join(cfg.StateDir, "cookie"), MaxAge: cfg.CookieMaxAge, Now: time.Now}
	ctrl := NewController(life, cfg, auth, runner, cookies, log)

	dnsAddr := ""
	if cfg.VPNDNS.IsValid() {
		dnsAddr = net.JoinHostPort(cfg.VPNDNS.String(), "53")
	}
	socks := &SocksServer{
		Routes:   cfg.Routes,
		Resolver: NewSplitResolver(cfg.DNSDomains, dnsAddr),
		Up:       ctrl.IsUp,
		Log:      log,
	}
	ctrl.activeConns = socks.Active
	ctrl.closeRelays = socks.CloseAll

	// Kill-switch routes and the stale-advertisement withdraw come before any listener.
	if err := ctrl.Startup(ctx); err != nil {
		return err
	}

	socksLn, err := net.Listen("tcp", ":1080")
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              ":8080",
		Handler:           NewPanel(ctrl, cfg.PanelToken),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go ctrl.Reconcile(life)
	socksDone := make(chan struct{})
	go func() { socks.Serve(life, socksLn); close(socksDone) }()
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Error("panel stopped", "err", err)
			stop()
		}
	}()
	log.Info("gp-vpn ready", "panel", ":8080", "socks", ":1080")

	<-ctx.Done()
	// Withdraw routes first, then tear the session down, before the process exits.
	ctrl.Shutdown()
	endLife()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	<-socksDone
	return nil
}
