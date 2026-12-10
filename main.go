package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	defaultAddr := envOrDefault("ADDR", "0.0.0.0:9090")
	defaultDataDir := envOrDefault("DATA_DIR", resolveDefaultDataDir())
	defaultEnablePower := envBoolOrDefault("ENABLE_POWER", true)

	addr := flag.String("addr", defaultAddr, "HTTP listen address (env: ADDR)")
	dataDir := flag.String("data-dir", defaultDataDir, "Directory for apps.json and logos/ (env: DATA_DIR)")
	enablePower := flag.Bool("enable-power", defaultEnablePower, "Enable shutdown/reboot power actions (env: ENABLE_POWER)")
	flag.Parse()

	store, err := NewStore(*dataDir)
	if err != nil {
		log.Fatalf("failed to initialize store in %q: %v", *dataDir, err)
	}

	runner := NewExecRunner()
	manager := NewManager(store, runner)
	srv := NewServer(store, manager)
	srv.SetPowerEnabled(*enablePower)

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      180 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("appswitch listening on http://%s (data-dir: %s)", *addr, store.dataDir)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down appswitch...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBoolOrDefault(key string, fallback bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func resolveDefaultDataDir() string {
	if os.Geteuid() == 0 {
		return "/var/lib/appswitch"
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "/var/lib/appswitch"
	}
	return filepath.Join(home, ".local", "share", "appswitch")
}
