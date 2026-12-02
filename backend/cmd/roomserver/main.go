package main

import (
	"context"
	"errors"
	"log/slog"
	"miniverse/backend/internal/config"
	"miniverse/backend/internal/httpserver"
	"miniverse/backend/internal/realtime"
	"miniverse/backend/internal/telemetry"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := config.Load()
	if err != nil {
		logger.Error("config load failed", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	apiURL := strings.TrimSpace(os.Getenv("API_BASE_URL"))
	if apiURL == "" {
		apiURL = "http://api:8080"
	}
	instanceID := cfg.RealtimeInstanceID
	if instanceID == "" {
		if host, err := os.Hostname(); err == nil && host != "" {
			instanceID = "rs-" + host
		} else {
			instanceID = "roomserver-1"
		}
	}

	var rdb *redis.Client
	if cfg.RedisAddr != "" {
		rdb = redis.NewClient(&redis.Options{
			Addr:     cfg.RedisAddr,
			Password: cfg.RedisPassword,
			DB:       cfg.RedisDB,
		})
		defer rdb.Close()
	}

	tel := telemetry.New()
	rtSvc := realtime.New(realtime.ServiceConfig{
		Settler: &realtime.HTTPSettler{
			APIBaseURL:     apiURL,
			InternalSecret: cfg.RealtimeInternalSec,
		},
		Telemetry:      tel,
		Redis:          rdb,
		InstanceID:     instanceID,
		InternalURL:    cfg.RealtimeInternalURL,
		PublicWSURL:    cfg.RealtimePublicWSURL,
		TicketSecret:   []byte(cfg.RealtimeTicketSecret),
		InternalSecret: cfg.RealtimeInternalSec,
		Sandbox:        cfg.IsSandbox(),
	})

	mux := http.NewServeMux()
	rtSvc.MountRoomServerRoutes(mux)

	ln, err := net.Listen("tcp", cfg.Address())
	if err != nil {
		logger.Error("listen failed", "addr", cfg.Address(), "err", err)
		os.Exit(1)
	}
	srv := &http.Server{
		Addr:              cfg.Address(),
		Handler:           httpserver.Logging(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()
	logger.Info("roomserver started", "addr", cfg.Address(), "instance_id", instanceID, "api_url", apiURL)

	select {
	case <-ctx.Done():
		drainCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if drainErr := rtSvc.BeginDrain(drainCtx); drainErr != nil {
			logger.Warn("roomserver drain timeout", "err", drainErr)
		}
		if flushErr := rtSvc.Dispatcher().Flush(drainCtx); flushErr != nil {
			logger.Warn("roomserver dispatcher flush timeout", "err", flushErr)
		}
		cancel()
		rtSvc.Close()

		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(shutCtx)
		shutCancel()
		<-errCh
	case serveErr := <-errCh:
		rtSvc.Close()
		if serveErr != nil {
			logger.Error("roomserver stopped with error", "err", serveErr)
			os.Exit(1)
		}
	}
}
