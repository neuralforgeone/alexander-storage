// Package main is the entry point for the Alexander Storage server.
// Alexander Storage is an enterprise-grade, S3-compatible object storage system.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/prn-tf/alexander-storage/internal/auth"
	"github.com/prn-tf/alexander-storage/internal/cache/memory"
	"github.com/prn-tf/alexander-storage/internal/config"
	"github.com/prn-tf/alexander-storage/internal/handler"
	"github.com/prn-tf/alexander-storage/internal/lock"
	"github.com/prn-tf/alexander-storage/internal/metrics"
	"github.com/prn-tf/alexander-storage/internal/middleware"
	"github.com/prn-tf/alexander-storage/internal/pkg/crypto"
	"github.com/prn-tf/alexander-storage/internal/repository"
	"github.com/prn-tf/alexander-storage/internal/repository/bootstrap"
	"github.com/prn-tf/alexander-storage/internal/service"
	"github.com/prn-tf/alexander-storage/internal/storage"
	"github.com/prn-tf/alexander-storage/internal/storage/filesystem"
	s3storage "github.com/prn-tf/alexander-storage/internal/storage/s3"
)

// Version information (set at build time)
var (
	Version   = "dev"
	BuildTime = "unknown"
	GitCommit = "unknown"
)

func main() {
	// Initialize logger
	zerolog.TimeFieldFormat = time.RFC3339Nano
	log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.RFC3339})

	log.Info().
		Str("version", Version).
		Str("build_time", BuildTime).
		Str("git_commit", GitCommit).
		Msg("Starting Alexander Storage Server")

	// Load configuration
	cfg, err := config.Load("")
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to load configuration")
	}

	// Set log level
	level, err := zerolog.ParseLevel(cfg.Logging.Level)
	if err != nil {
		level = zerolog.InfoLevel
	}
	zerolog.SetGlobalLevel(level)

	// Initialize database and repositories based on driver
	ctx := context.Background()
	repos, dbHealth, err := initRepositories(ctx, cfg, log.Logger)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize database")
	}
	defer dbHealth.Close()

	log.Info().Msg("Connected to database")

	// Initialize cache and lock based on mode
	var memCache *memory.Cache
	var locker lock.Locker

	if !cfg.Redis.Enabled || cfg.Database.IsEmbedded() {
		// Single-node mode: use in-memory cache and locks
		log.Info().Msg("Using in-memory cache and locks (single-node mode)")
		memCache = memory.NewCache()
		locker = lock.NewMemoryLocker()
		defer memCache.Stop()
	} else {
		// Distributed mode: Redis would be used here
		// For now, still use memory-based (Redis integration can be added)
		log.Info().Msg("Redis enabled but using in-memory fallback")
		memCache = memory.NewCache()
		locker = lock.NewMemoryLocker()
		defer memCache.Stop()
	}

	// Silence unused variable warning for cache (will be used for metadata caching in future)
	_ = memCache

	// Initialize encryptor
	encryptionKey, err := cfg.Auth.GetEncryptionKey()
	if err != nil {
		log.Fatal().Err(err).Msg("Invalid encryption key")
	}
	encryptor, err := crypto.NewEncryptor(encryptionKey)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize encryptor")
	}

	// Initialize storage backend
	storageBackend, err := initStorageBackend(cfg, log.Logger)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize storage backend")
	}

	// Initialize services
	iamService := service.NewIAMService(repos.AccessKey, repos.User, encryptor, log.Logger)
	bucketService := service.NewBucketService(repos.Bucket, log.Logger)
	objectService := service.NewObjectService(repos.Object, repos.Blob, repos.Bucket, storageBackend, locker, log.Logger)
	multipartService := service.NewMultipartService(repos.Multipart, repos.Object, repos.Blob, repos.Bucket, storageBackend, locker, log.Logger)
	userService := service.NewUserService(repos.User, log.Logger)
	sessionService := service.NewSessionService(repos.Session, repos.User, log.Logger, service.DefaultSessionServiceConfig())
	lifecycleService := service.NewLifecycleService(
		repos.Lifecycle,
		repos.Object,
		repos.Bucket,
		repos.Blob,
		locker,
		nil,
		log.Logger,
		service.LifecycleConfig{Enabled: false},
	)

	// Initialize metrics
	var m *metrics.Metrics
	if cfg.Metrics.Enabled {
		m = metrics.New()
		log.Info().Int("port", cfg.Metrics.Port).Msg("Prometheus metrics enabled")
	}

	// Initialize garbage collector
	var gc *service.GarbageCollector
	if cfg.GC.Enabled {
		gc = service.NewGarbageCollector(
			repos.Blob,
			storageBackend,
			locker,
			m,
			log.Logger,
			service.GCConfig{
				Enabled:     cfg.GC.Enabled,
				Interval:    cfg.GC.Interval,
				GracePeriod: cfg.GC.GracePeriod,
				BatchSize:   cfg.GC.BatchSize,
				DryRun:      cfg.GC.DryRun,
			},
		)
		gc.Start()
		defer gc.Stop()
		log.Info().
			Dur("interval", cfg.GC.Interval).
			Dur("grace_period", cfg.GC.GracePeriod).
			Msg("Garbage collector started")
	}

	// Initialize rate limiter
	var rateLimiter *middleware.RateLimiter
	if cfg.RateLimit.Enabled {
		rateLimiter = middleware.NewRateLimiter(
			middleware.RateLimiterConfig{
				RequestsPerSecond: cfg.RateLimit.RequestsPerSecond,
				BurstSize:         cfg.RateLimit.BurstSize,
				Enabled:           cfg.RateLimit.Enabled,
				CleanupInterval:   5 * time.Minute,
			},
			m,
			log.Logger,
		)
		defer rateLimiter.Stop()
		log.Info().
			Float64("requests_per_second", cfg.RateLimit.RequestsPerSecond).
			Int("burst_size", cfg.RateLimit.BurstSize).
			Msg("Rate limiting enabled")
	}

	// Initialize tracing middleware
	tracing := middleware.NewTracing(m, log.Logger)

	// Initialize auth middleware
	accessKeyStore := service.NewAccessKeyStoreAdapter(iamService)
	bucketACLChecker := service.NewBucketACLAdapter(bucketService)
	authConfig := auth.Config{
		Region:           cfg.Auth.Region,
		Service:          cfg.Auth.Service,
		AllowAnonymous:   false,
		SkipPaths:        []string{"/health", "/healthz", "/readyz"},
		BucketACLChecker: bucketACLChecker,
	}
	authMiddleware := handler.CreateAuthMiddleware(accessKeyStore, authConfig)

	// Initialize handlers
	bucketHandler := handler.NewBucketHandler(bucketService, log.Logger)
	objectHandler := handler.NewObjectHandler(objectService, log.Logger)
	multipartHandler := handler.NewMultipartHandler(multipartService, log.Logger)

	dashboardHandler, err := handler.NewDashboardHandler(handler.DashboardConfig{
		SessionService:   sessionService,
		UserService:      userService,
		BucketService:    bucketService,
		ObjectService:    objectService,
		LifecycleService: lifecycleService,
		Logger:           log.Logger,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize dashboard")
	}
	csrf := middleware.NewCSRFMiddleware(middleware.DefaultCSRFConfig())
	dashboardHTTP := csrf.Handler(dashboardHandler.Handler())
	// server.max_body_size was never applied; cap dashboard form/upload bodies with it (0 = no cap).
	if cfg.Server.MaxBodySize > 0 {
		dashboardHTTP = http.MaxBytesHandler(dashboardHTTP, cfg.Server.MaxBodySize)
	}

	// Initialize health checker
	healthChecker := handler.NewHealthChecker(handler.HealthCheckerConfig{
		DatabaseChecker: dbHealth,
		StorageBackend:  storageBackend,
		Logger:          log.Logger,
		CacheTTL:        5 * time.Second,
	})

	// Initialize router
	router := handler.NewRouter(handler.RouterConfig{
		BucketHandler:    bucketHandler,
		ObjectHandler:    objectHandler,
		MultipartHandler: multipartHandler,
		DashboardHandler: dashboardHandler,
		DashboardHTTP:    dashboardHTTP,
		HealthChecker:    healthChecker,
		AuthMiddleware:   authMiddleware,
		RateLimiter:      rateLimiter,
		CORSOrigins:      cfg.CORS.AllowedOrigins,
		Tracing:          tracing,
		Metrics:          m,
		Logger:           log.Logger,
	})

	// Create HTTP server
	server := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:      router.Handler(),
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}

	// Start metrics server if enabled
	var metricsServer *http.Server
	if cfg.Metrics.Enabled {
		metricsMux := http.NewServeMux()
		metricsMux.Handle(cfg.Metrics.Path, metrics.Handler())
		metricsServer = &http.Server{
			Addr:    fmt.Sprintf(":%d", cfg.Metrics.Port),
			Handler: metricsMux,
		}
		go func() {
			log.Info().
				Int("port", cfg.Metrics.Port).
				Str("path", cfg.Metrics.Path).
				Msg("Metrics server listening")
			if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Error().Err(err).Msg("Metrics server failed")
			}
		}()
	}

	// Start server in goroutine
	go func() {
		log.Info().
			Int("port", cfg.Server.Port).
			Str("region", cfg.Auth.Region).
			Str("console", fmt.Sprintf("http://127.0.0.1:%d/dashboard", cfg.Server.Port)).
			Msg("Server listening")

		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("Server failed")
		}
	}()

	// Wait for shutdown signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	log.Info().Msg("Shutting down server...")

	// Graceful shutdown with timeout
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Shutdown metrics server first
	if metricsServer != nil {
		if err := metricsServer.Shutdown(shutdownCtx); err != nil {
			log.Error().Err(err).Msg("Metrics server shutdown error")
		}
	}

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Error().Err(err).Msg("Server shutdown error")
	}

	log.Info().Msg("Server stopped")
}

func initRepositories(ctx context.Context, cfg *config.Config, logger zerolog.Logger) (*repository.Repositories, repository.DatabaseHealth, error) {
	switch cfg.Database.Driver {
	case "sqlite":
		logger.Info().Str("driver", "sqlite").Str("path", cfg.Database.Path).Msg("Using embedded SQLite database")
		result, err := bootstrap.CreateSQLite(ctx, cfg.Database, logger)
		if err != nil {
			return nil, nil, err
		}
		return result.Repos, result.Database, nil
	default:
		logger.Info().Str("driver", "postgres").Str("host", cfg.Database.Host).Msg("Using PostgreSQL database")
		result, err := bootstrap.CreatePostgres(ctx, cfg.Database, logger)
		if err != nil {
			return nil, nil, err
		}
		return result.Repos, result.Database, nil
	}
}

// initStorageBackend initializes the storage backend based on configuration.
func initStorageBackend(cfg *config.Config, logger zerolog.Logger) (storage.Backend, error) {
	switch cfg.Storage.Backend {
	case "filesystem", "":
		return filesystem.NewStorage(filesystem.Config{
			DataDir: cfg.Storage.DataDir,
			TempDir: cfg.Storage.TempDir,
		}, logger)
	case "s3":
		ctx := context.Background()
		return s3storage.NewStorage(ctx, s3storage.Config{
			Endpoint:        cfg.Storage.S3.Endpoint,
			Region:          cfg.Storage.S3.Region,
			Bucket:          cfg.Storage.S3.Bucket,
			AccessKeyID:     cfg.Storage.S3.AccessKeyID,
			SecretAccessKey: cfg.Storage.S3.SecretAccessKey,
			UseSSL:          cfg.Storage.S3.UseSSL,
			Prefix:          "blobs",
		}, logger)
	default:
		return nil, fmt.Errorf("unsupported storage backend: %s", cfg.Storage.Backend)
	}
}
