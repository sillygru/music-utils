package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sillygru/music-utils/internal/config"
	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/httpserver"
	"github.com/sillygru/music-utils/internal/version"
)

// Run executes the application CLI commands (export, stats, jobs) or starts
// the server.
func Run(args []string) int {
	if len(args) > 0 && args[0] == "export" {
		return RunExport(args[1:])
	}
	if len(args) > 0 && args[0] == "stats" {
		return RunStats(args[1:])
	}
	if len(args) > 0 && args[0] == "--jobs" {
		return RunJobs(args[1:])
	}
	if len(args) > 0 && args[0] == "--run-job" {
		return RunJob(args[1:])
	}

	cfg, err := config.LoadAndValidate()
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		return 1
	}
	logger := newLogger(cfg.LogLevel)
	// Code without an injected logger (background goroutines, panic reports)
	// logs through the default, so it must carry the same level and format.
	slog.SetDefault(logger)
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	logger.Info("configuration loaded",
		"version", version.Version,
		"port", cfg.Port,
		"metadata_db_path", cfg.MetadataDBPath,
		"lyrics_db_path", cfg.LyricsDBPath,
		"cover_db_path", cfg.CoverDBPath,
		"db_max_open_conns", cfg.DBMaxOpenConns,
		"rate_limit_per_sec", cfg.RateLimitPerSec,
		"rate_limit_per_min", cfg.RateLimitPerMin,
		"fallback_per_min", cfg.FallbackPerMin,
		"fallback_max_queue", cfg.FallbackMaxQueue,
		"fallback_queue_wait_ms", cfg.FallbackQueueWaitMS,
		"trust_proxy", cfg.TrustProxy,
		"lrclib_fallback_enabled", cfg.LRCLIBFallbackEnabled,
		"lrclib_base_url", cfg.LRCLIBBaseURL,
		"lrclib_timeout_ms", cfg.LRCLIBTimeoutMS,
		"metadata_fallback_enabled", cfg.MetadataFallbackEnabled,
		"cover_fallback_enabled", cfg.CoverFallbackEnabled,
		"itunes_base_url", cfg.ITunesBaseURL,
		"deezer_base_url", cfg.DeezerBaseURL,
		"lastfm_base_url", cfg.LastfmBaseURL,
		"cover_timeout_ms", cfg.CoverTimeoutMS,
		"metadata_timeout_ms", cfg.MetadataTimeoutMS,
		"cover_refresh_enabled", cfg.CoverRefreshEnabled,
		"cover_refresh_after_days", cfg.CoverRefreshAfterDays,
		"cover_refresh_start_hour", cfg.CoverRefreshStartHour,
		"cover_refresh_end_hour", cfg.CoverRefreshEndHour,
		"request_log_enabled", cfg.RequestLogEnabled,
		"request_log_db_path", cfg.RequestLogDBPath,
		"request_log_retention_days", cfg.RequestLogRetentionDays,
	)

	databaseConfig := db.Config{
		MmapSize:     cfg.DBMmapSize,
		CacheSizeKB:  cfg.DBCacheSizeKB,
		MaxOpenConns: cfg.DBMaxOpenConns,
	}
	metadataConfig := databaseConfig
	// Serialize read-modify-write transactions for shared upstream pacer leases.
	metadataConfig.TxLockImmediate = true
	metadataDB, err := db.Open(cfg.MetadataDBPath, metadataConfig)
	if err != nil {
		logger.Error("open metadata database", "error", err)
		return 1
	}
	defer metadataDB.Close()

	lyricsDB, err := db.Open(cfg.LyricsDBPath, databaseConfig)
	if err != nil {
		logger.Error("open lyrics database", "error", err)
		return 1
	}
	defer lyricsDB.Close()

	coverDB, err := db.Open(cfg.CoverDBPath, databaseConfig)
	if err != nil {
		logger.Error("open cover database", "error", err)
		return 1
	}
	defer coverDB.Close()

	if err := db.MigrateMetadata(ctx, metadataDB); err != nil {
		logger.Error("migrate metadata database", "error", err)
		return 1
	}
	if err := db.MigrateLyrics(ctx, lyricsDB); err != nil {
		logger.Error("migrate lyrics database", "error", err)
		return 1
	}
	if err := db.MigrateCover(ctx, coverDB); err != nil {
		logger.Error("migrate cover database", "error", err)
		return 1
	}
	if err := db.MigrateLegacyLyrics(ctx, metadataDB, lyricsDB); err != nil {
		logger.Error("migrate legacy lyrics data", "error", err)
		return 1
	}

	server, cleanup := httpserver.New(cfg, metadataDB, lyricsDB, coverDB, logger)
	defer cleanup()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", server.Addr)
	if err != nil {
		logger.Error("listen failed", "address", server.Addr, "error", err)
		return 1
	}
	defer listener.Close()
	logger.Info("server listening", "address", listener.Addr().String())

	serverErrors := make(chan error, 1)
	go func() { serverErrors <- server.Serve(listener) }()
	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			_ = server.Close()
			logger.Error("server failed", "error", err)
			return 1
		}
	case <-ctx.Done():
		// A second signal can terminate a stuck shutdown.
		stopSignals()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := server.Shutdown(shutdown); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
			_ = server.Close()
			return 1
		}
		logger.Info("server stopped")
	}
	return 0
}

func newLogger(level string) *slog.Logger {
	var slogLevel slog.Level
	switch level {
	case "debug":
		slogLevel = slog.LevelDebug
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slogLevel}))
}
