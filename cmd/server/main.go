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

	"github.com/genesix/nexa-server/internal/auth"
	"github.com/genesix/nexa-server/internal/config"
	"github.com/genesix/nexa-server/internal/db"
	"github.com/genesix/nexa-server/internal/httpapi"
	"github.com/genesix/nexa-server/internal/ice"
	"github.com/genesix/nexa-server/internal/push"
	"github.com/genesix/nexa-server/internal/store"
	"github.com/genesix/nexa-server/internal/ws"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("config load failed", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		logger.Error("invalid database configuration", "error", err)
		os.Exit(1)
	}
	poolCfg.MaxConns = 25
	poolCfg.MinConns = 2
	poolCfg.MaxConnIdleTime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		logger.Error("postgres connect failed", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		logger.Error("database migration failed", "error", err)
		os.Exit(1)
	}

	var pusher push.Sender = push.NewNoopSender(logger)
	if cfg.FirebaseServiceAccountPath != "" {
		fcmSender, err := push.NewFCMv1SenderFromFile(cfg.FirebaseServiceAccountPath)
		if err != nil {
			logger.Warn("FCM disabled (failed loading service account)", "path", cfg.FirebaseServiceAccountPath, "error", err)
		} else {
			logger.Info("FCM HTTP v1 push sender enabled")
			pusher = fcmSender
		}
	} else {
		logger.Warn("FIREBASE_SERVICE_ACCOUNT_PATH unset; background push wakeups disabled")
	}

	st := store.NewPostgresStore(pool)
	hub := ws.NewHub(st, pusher, logger, httpapi.DeviceIDFromContext)
	iceProvider := ice.NewProvider(cfg.STUNURLs, cfg.TURNURLs, cfg.TURNSharedSecret, cfg.TURNTTLSeconds)
	if iceProvider.TURNEnabled() {
		logger.Info("TURN ephemeral credentials enabled", "turn_urls", len(cfg.TURNURLs), "ttl_seconds", cfg.TURNTTLSeconds)
	} else if len(cfg.TURNURLs) > 0 || cfg.TURNSharedSecret != "" {
		logger.Warn("TURN incomplete (set both TURN_URLS and TURN_SHARED_SECRET); serving STUN only")
	} else {
		logger.Warn("TURN unset; serving STUN only (symmetric NAT / CGNAT calls may fail)")
	}
	firebaseVerifier := auth.NewFirebaseVerifier(cfg.FirebaseProjectID)
	if cfg.FirebaseProjectID != "" {
		logger.Info("Firebase Phone Auth ID-token verifier enabled", "project_id", cfg.FirebaseProjectID)
	} else {
		logger.Warn("FIREBASE_PROJECT_ID unset (and no service account project_id); /verify/firebase disabled")
	}

	api := httpapi.NewServer(st, hub, hub, logger, cfg.BasePath)
	api.SetICEProvider(iceProvider)
	api.SetTrustProxy(cfg.TrustProxy)
	api.SetFirebaseVerifier(firebaseVerifier)

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		logger.Info("Nexa Go server listening", "addr", srv.Addr, "base_path", cfg.BasePath)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down gracefully")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown error", "error", err)
	}
}
