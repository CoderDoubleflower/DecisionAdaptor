package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/config"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/keyring"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/server"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/upstream"
)

var (
	version   = "0.3.0-dev"
	commit    = "unknown"
	buildTime = "unknown"
)

func main() { os.Exit(run()) }

func run() int {
	info := server.BuildInfo{Version: version, Commit: commit, BuildTime: buildTime}
	if len(os.Args) > 1 {
		if len(os.Args) != 2 {
			fmt.Fprintln(os.Stderr, "Usage: adapter [healthcheck|version]")
			return 2
		}
		switch os.Args[1] {
		case "healthcheck":
			if err := healthcheck(os.Getenv("LISTEN_ADDR")); err != nil {
				fmt.Fprintln(os.Stderr, "Local healthcheck failed")
				return 1
			}
			return 0
		case "version":
			_ = json.NewEncoder(os.Stdout).Encode(info)
			return 0
		default:
			fmt.Fprintln(os.Stderr, "Usage: adapter [healthcheck|version]")
			return 2
		}
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Configuration error:", err)
		return 1
	}
	options := &slog.HandlerOptions{Level: cfg.LogLevel, ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			a.Key = "timestamp"
		}
		return a
	}}
	var handler slog.Handler = slog.NewJSONHandler(os.Stdout, options)
	if cfg.LogFormat == "text" {
		handler = slog.NewTextHandler(os.Stdout, options)
	}
	logger := slog.New(handler)
	statePath := ""
	if cfg.DataDir != "" {
		statePath = filepath.Join(cfg.DataDir, "state.json")
	}
	manager, err := keyring.Open(keyring.Options{Path: statePath, InitialKeys: cfg.OpenAIAPIKeys,
		ForbiddenKeys: []string{cfg.AdapterAPIKey, cfg.AdminAPIKey}, Cooldown: cfg.OpenAIKeyCooldown})
	if err != nil {
		logger.Error("Could not initialize the key store; check data directory permissions and saved state", "error_code", "key_store_failed")
		return 1
	}
	defer func() {
		if err := manager.Close(); err != nil {
			logger.Error("Could not save final usage statistics", "error_code", "key_store_flush_failed")
		}
	}()
	client := upstream.NewWithManager(cfg, manager)
	defer client.CloseIdleConnections()
	srv := &http.Server{
		Addr: cfg.ListenAddr, Handler: server.New(cfg, client, logger, info),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: cfg.Timeout + 20*time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		logger.Error("Could not listen on the configured address", "error_code", "listen_failed")
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(listener) }()
	logger.Info("Adapter started", "version", version, "commit", commit, "listen_addr", cfg.ListenAddr, "model", cfg.OpenAIModel,
		"upstream_key_count", len(manager.Snapshot().Keys), "upstream_key_selection", "availability", "management_enabled", cfg.AdminAPIKey != "")
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server stopped unexpectedly", "error_code", "server_failed")
			return 1
		}
	case <-ctx.Done():
		// Stop accepting work, then let in-flight audits finish before closing.
		stop()
		logger.Info("Adapter shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Timeout+5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("Graceful shutdown deadline reached", "error_code", "shutdown_timeout")
			_ = srv.Close()
		}
		<-errCh
	}
	return 0
}

func healthcheck(addr string) error {
	if addr == "" {
		addr = ":8080"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if host == "::" {
		host = "::1"
	}
	client := &http.Client{Timeout: 2 * time.Second,
		// A local probe must never travel through an environment proxy.
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("unhealthy HTTP status")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1025))
	if err != nil || len(data) > 1024 {
		return errors.New("invalid health response")
	}
	var result struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(data, &result); err != nil || result.Status != "ok" {
		return errors.New("invalid health response")
	}
	return nil
}
