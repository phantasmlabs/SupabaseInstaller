// Standalone public OAuth listener. Configuration stays on the Manager.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"supabase-manager/internal/social"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if !social.Ready(context.Background(), &http.Client{Timeout: 4 * time.Second}, "http://127.0.0.1:8081/health/ready") {
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	bridge := social.NewBridge(social.SocketPath)
	if origin := os.Getenv("SOCIAL_BRIDGE_URL"); origin != "" {
		var err error
		bridge, err = social.NewRemoteBridge(origin, social.BridgeTLSDir)
		if err != nil {
			slog.Error("invalid remote social bridge configuration")
			os.Exit(1)
		}
	}
	srv := &http.Server{Addr: ":8081", Handler: bridge.Handler(), ReadTimeout: 10 * time.Second, WriteTimeout: 105 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32768}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			slog.Error("gateway listener failed", "error", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 14*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			slog.Error("gateway shutdown failed", "error", err)
		}
	}
}
