package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"firefly-media-gateway/internal/config"
	"firefly-media-gateway/internal/httpapi"
	"firefly-media-gateway/internal/media"
	"firefly-media-gateway/internal/provider"
	"firefly-media-gateway/internal/s3"
	"firefly-media-gateway/internal/storage"
)

// commit is the short git hash injected at build time via -ldflags.
// Defaults to "unknown" when built without the flag (e.g. plain `go run`).
var commit = "unknown"

func main() {
	logger := log.New(os.Stdout, "[media-gateway] ", log.LstdFlags|log.Lmicroseconds)

	// Tune default HTTP transport connection pool for high-concurrency streaming & chunk uploads
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.MaxIdleConns = 200
		tr.MaxIdleConnsPerHost = 50
		tr.IdleConnTimeout = 90 * time.Second
		tr.ForceAttemptHTTP2 = true
	}

	cfg, err := config.Load()
	if err != nil {
		logger.Fatalf("load config: %v", err)
	}

	db, repo, err := openRepository(context.Background(), cfg, logger)
	if err != nil {
		logger.Fatalf("open repository: %v", err)
	}
	defer db.Close()
	providers, err := buildProviders(cfg)
	if err != nil {
		logger.Fatalf("build providers: %v", err)
	}

	svc := media.NewService(repo, providers, cfg.ProviderDefault, cfg.PublicBaseURL)
	svc.SetUploadConcurrency(cfg.UploadConcurrency)
	h := httpapi.NewServer(svc, cfg.AuthToken, cfg.TelegramBotToken, cfg.WorkerBaseURL, cfg.WorkerAuthToken, cfg.PublicBaseURL, cfg.PrivateRules, cfg.DatabaseDriver, string(cfg.StorageMode), commit, logger)
	h.SetFFmpegConfig(cfg.FFmpegConcurrency, cfg.ListenAddr)

	// 创建 S3 Gateway（可选）
	s3Gateway := s3.NewGateway(svc, cfg.PublicBaseURL, cfg.AuthToken)
	s3Gateway.SetPrivateRules(cfg.PrivateRules)
	s3Gateway.SetMediaProxy(h.ServeRawAssetBinary)

	// 组合处理器
	restHandler := h.Handler()
	s3Handler := s3Gateway.Handler()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/s3" || strings.HasPrefix(r.URL.Path, "/s3/") {
			s3Handler.ServeHTTP(w, r)
		} else {
			restHandler.ServeHTTP(w, r)
		}
	})

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.ServerReadTimeout,
		WriteTimeout:      cfg.ServerWriteTimeout,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		logger.Printf("server listening on %s", cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("listen and serve: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		logger.Printf("graceful shutdown failed: %v", err)
	}
}

func openRepository(ctx context.Context, cfg config.Config, logger *log.Logger) (*sql.DB, media.Repository, error) {
	switch cfg.DatabaseDriver {
	case "postgres":
		db, err := sql.Open("pgx", cfg.DatabaseURL)
		if err != nil {
			return nil, nil, fmt.Errorf("open postgres: %w", err)
		}
		if err := pingWithRetry(ctx, db, 5, 2*time.Second, logger); err != nil {
			db.Close()
			return nil, nil, fmt.Errorf("postgres not ready: %w", err)
		}
		// Pool tuning for public WAN & high concurrency
		db.SetMaxOpenConns(30)
		db.SetMaxIdleConns(10)
		// Recycle connections before NAT/firewall idle timeouts on the public
		// internet silently drop them. Without this, the pool hands out dead
		// connections after the process sits idle, and queries start returning
		// 500 (observed on the projects/usages endpoints after ~15min).
		db.SetConnMaxLifetime(5 * time.Minute)
		db.SetConnMaxIdleTime(2 * time.Minute)
		if err := storage.EnsurePostgresS3Schema(ctx, db); err != nil {
			db.Close()
			return nil, nil, err
		}
		return db, storage.NewPostgresRepository(db), nil
	case "sqlite":
		if err := ensureSQLiteDir(cfg.DatabaseURL); err != nil {
			return nil, nil, err
		}
		db, err := sql.Open("sqlite", cfg.DatabaseURL)
		if err != nil {
			return nil, nil, fmt.Errorf("open sqlite: %w", err)
		}
		db.SetMaxOpenConns(1)
		if err := storage.Ping(ctx, db); err != nil {
			db.Close()
			return nil, nil, fmt.Errorf("sqlite not ready: %w", err)
		}
		// Enable WAL mode and busy_timeout for better concurrent read/write performance
		_, _ = db.ExecContext(ctx, "PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA busy_timeout=5000;")
		if err := storage.EnsureSQLiteSchema(ctx, db); err != nil {
			db.Close()
			return nil, nil, err
		}
		return db, storage.NewSQLiteRepository(db), nil
	default:
		return nil, nil, fmt.Errorf("unsupported database driver %q", cfg.DatabaseDriver)
	}
}

func pingWithRetry(ctx context.Context, db *sql.DB, maxAttempts int, retryInterval time.Duration, logger *log.Logger) error {
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := db.PingContext(pingCtx)
		cancel()
		if err == nil {
			if attempt > 1 && logger != nil {
				logger.Printf("database connection established on attempt %d", attempt)
			}
			return nil
		}
		lastErr = err
		if attempt < maxAttempts {
			if logger != nil {
				logger.Printf("[WARN] database connection attempt %d/%d failed: %v, retrying in %v...", attempt, maxAttempts, err, retryInterval)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryInterval):
			}
		}
	}
	return fmt.Errorf("ping failed after %d attempts: %w", maxAttempts, lastErr)
}

func ensureSQLiteDir(databaseURL string) error {
	if databaseURL == "" || strings.HasPrefix(databaseURL, "file:") || databaseURL == ":memory:" {
		return nil
	}
	dir := filepath.Dir(databaseURL)
	if dir == "." || dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create sqlite directory: %w", err)
	}
	return nil
}

func buildProviders(cfg config.Config) (map[string]provider.StorageProvider, error) {
	providers := map[string]provider.StorageProvider{}

	switch cfg.StorageMode {
	case config.StorageModeProxy:
		workerProvider := provider.NewWorkerProvider(cfg.WorkerBaseURL, cfg.WorkerAuthToken)
		providers["tg"] = workerProvider // 兼容现有配置
		providers["worker"] = workerProvider
	case config.StorageModeDirect:
		if cfg.HasMultiBots() {
			for botName, botCfg := range cfg.TelegramBotsConfig {
				tgProvider := provider.NewTelegramProviderWithConfig(botCfg.Token, botCfg.DefaultGroup, cfg.UploadTimeout)
				providers[botName] = tgProvider
				if providers["tg"] == nil {
					providers["tg"] = tgProvider
				}
			}
		} else if cfg.TelegramBotToken != "" && cfg.TelegramChatID != "" {
			tgProvider := provider.NewTelegramProvider(cfg.TelegramBotToken, cfg.TelegramChatID, cfg.UploadTimeout)
			providers[tgProvider.Name()] = tgProvider
		}

		if cfg.ProviderDefault == "r2" {
			r2Provider := provider.NewR2Provider()
			providers[r2Provider.Name()] = r2Provider
		}
	default:
		return nil, fmt.Errorf("unsupported storage mode %q", cfg.StorageMode)
	}

	if providers[cfg.ProviderDefault] == nil {
		return nil, fmt.Errorf("provider %q is not registered", cfg.ProviderDefault)
	}
	return providers, nil
}
