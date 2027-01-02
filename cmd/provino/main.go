package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	configkit "github.com/italypaleale/go-kit/config"
	"github.com/italypaleale/go-kit/observability"
	"github.com/italypaleale/go-kit/servicerunner"
	"github.com/italypaleale/go-kit/signals"
	slogkit "github.com/italypaleale/go-kit/slog"

	"github.com/italypaleale/provino/internal/actors"
	"github.com/italypaleale/provino/internal/auth"
	"github.com/italypaleale/provino/internal/authorizer"
	"github.com/italypaleale/provino/internal/buildinfo"
	"github.com/italypaleale/provino/internal/config"
	"github.com/italypaleale/provino/internal/imaging"
	appmetrics "github.com/italypaleale/provino/internal/metrics"
	"github.com/italypaleale/provino/internal/notify"
	"github.com/italypaleale/provino/internal/server"
	"github.com/italypaleale/provino/internal/signing"
	"github.com/italypaleale/provino/internal/store"
)

// @title provino API
// @version 0.1.0
// @description HTTP API for uploading images and generating their variants in durable jobs
// @BasePath /
// @securityDefinitions.apikey Bearer
// @in header
// @name Authorization
// @description `Bearer <token>`, where the token is a JWT from the configured issuer or an API key starting with `pvk_`
func main() {
	// Run a sub-command instead of the service when there's an argument
	// The service itself takes none, and refusing the others keeps a misspelled health check from starting a second instance next to the one it should check
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(runHealthcheck(context.Background(), os.Args[2:], os.Stderr))
		default:
			fmt.Fprintf(os.Stderr, "Error: unexpected argument %q: run provino without arguments to start the service, or with 'healthcheck' to check one that is running\n", os.Args[1])
			os.Exit(1)
		}
	}

	// Init a logger used for initialization only, to report initialization errors
	initLogger := slog.Default().
		With(slog.String("app", buildinfo.AppName)).
		With(slog.String("version", buildinfo.AppVersion))

	// Load config
	cfg := config.Get()
	err := loadConfig(cfg)
	if err != nil {
		ce, ok := errors.AsType[*configkit.ConfigError](err)
		if ok {
			ce.LogFatal(initLogger)
		} else {
			slogkit.FatalError(initLogger, "Failed to load configuration", err)
			return
		}
	}

	// List of services to run
	services := make([]servicerunner.Service, 0, 3)
	shutdowns := &shutdownManager{
		fns: make([]servicerunner.Service, 0, 4),
	}

	// Get a context that is canceled when the application receives a termination signal.
	ctx := signals.SignalContext(context.Background())

	// Get the logger
	log, loggerShutdownFn, err := observability.InitLogs(ctx, observability.InitLogsOpts{
		Config:     cfg,
		Level:      cfg.Logs.Level,
		JSON:       cfg.Logs.JSON,
		AppName:    buildinfo.AppName,
		AppVersion: buildinfo.AppVersion,
	})
	if err != nil {
		slogkit.FatalError(initLogger, "Failed to create logger", err)
		return
	}
	slog.SetDefault(log)
	shutdowns.Add(loggerShutdownFn)

	// Validate the configuration
	err = cfg.Validate(log)
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Invalid configuration", err)
		return
	}

	log.Info("Starting provino", slog.String("build", buildinfo.BuildDescription))

	// Load the credentials callers authenticate with, which fetches the JWT key set before any request is accepted
	authenticators, err := auth.NewSet(ctx, cfg.Auth, cfg.Server.PublicURL)
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to initialize authentication", err)
		return
	}
	shutdowns.Add(authenticators.Close)

	// Init appMetrics
	appMetrics, metricsShutdownFn, err := appmetrics.NewAppMetrics(ctx)
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to init metrics", err)
		return
	}
	shutdowns.Add(metricsShutdownFn)

	// Init tracing
	traceProvider, tracerShutdownFn, err := observability.InitTraces(ctx, observability.InitTracesOpts{
		Config:  cfg,
		AppName: buildinfo.AppName,
	})
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to init tracing", err)
		return
	}
	shutdowns.Add(tracerShutdownFn)

	// Init libvips, which generates the variants
	// It's deliberately not among the shutdown functions, which run together, so an encode still draining can't lose libvips from under it
	err = imaging.Startup(ctx, imaging.Options{
		Logger: log.With(slog.String("scope", "libvips")),
	})
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to init libvips", err)
		return
	}

	encoder := imaging.NewEncoder(cfg.Images.MaxSourcePixels)

	// Init the store where the source images and the variants are kept
	imageStore, err := store.New(store.NewOpts{
		OriginalsDSN: cfg.Storage.Originals,
		VariantsDSN:  cfg.Storage.Variants,
	})
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to init the image store", err)
		return
	}
	log.Info("Storage initialized",
		slog.String("originals", imageStore.OriginalsDescription()),
		slog.String("variants", imageStore.VariantsDescription()),
	)

	// The signing keys, the webhook endpoints, and the authorizer are all set up before the host starts, so a misconfigured one fails startup rather than the first job or upload
	signingKeys, err := signing.LoadKeySet(cfg.Signing)
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to load the signing keys", err)
		return
	}
	notifier, err := notify.New(cfg.Notify, signingKeys)
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to initialize the webhook endpoints", err)
		return
	}
	uploadAuthorizer, err := authorizer.New(cfg.Authorizer, cfg.Images, signingKeys)
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to initialize the authorizer", err)
		return
	}
	if uploadAuthorizer == nil {
		log.Info("Browser uploads are disabled because no authorizer is configured")
	}

	// Create the actor host, which runs the durable jobs
	log.Info("Initializing actor host", slog.String("runtime", cfg.Actors.Runtime))
	actorHost, err := actors.NewHost(actors.NewHostOpts{
		Store:      imageStore,
		Encoder:    encoder,
		AppMetrics: appMetrics,
		Logger:     log,
		Notifier:   notifier,
	})
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to init actor host", err)
		return
	}
	services = append(services, actorHost.Run)

	// Create HTTP server
	log.Info("Initializing API server")
	apiServer, err := server.NewServer(server.NewServerOpts{
		AppMetrics:        appMetrics,
		TraceProvider:     traceProvider,
		Jobs:              actorHost.Jobs(),
		IngestRateLimiter: actorHost.IngestRateLimiter(),
		StatusRateLimiter: actorHost.StatusRateLimiter(),
		Store:             imageStore,
		SourceCache:       actorHost.SourceCache(),
		Measurer:          encoder,
		Authenticator:     authenticators,
		Authorizer:        uploadAuthorizer,
		Notifier:          notifier,
		SigningKeys:       signingKeys,
		Ready:             actorHost.Ready(),
	})
	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to init API server", err)
		return
	}
	services = append(services, apiServer.Run)

	// Run all services
	// This call blocks until the context is canceled
	err = servicerunner.
		NewServiceRunner(services...).
		Run(ctx)

	// A drain requested through the management API stops the actor host for good, so the process exits for its supervisor to start a new one, which joins as a new host
	// It's an expected outcome rather than a failure, but the exit code is still non-zero so supervisors that only restart failed processes start a new one too
	if errors.Is(err, actors.ErrAdministrativeDrain) {
		log.Warn("The actor host was drained through the management API, so the process is exiting for a new one to take its place")
		shutdowns.Run(log)
		os.Exit(1)
	}

	if err != nil {
		shutdowns.Run(log)
		slogkit.FatalError(log, "Failed to run service", err)
		return
	}

	// Run all shutdown sequences
	shutdowns.Run(log)
}

// Load the configuration file into cfg, from the path in the environment or from one of the default folders
func loadConfig(cfg *config.Config) error {
	err := configkit.LoadConfig(cfg, configkit.LoadConfigOpts{
		EnvVar:  "PROVINO_CONFIG",
		DirName: "provino",
	})
	if err != nil {
		return fmt.Errorf("failed to load the configuration: %w", err)
	}
	return nil
}

type shutdownManager struct {
	fns []servicerunner.Service
}

func (s *shutdownManager) Add(fn servicerunner.Service) {
	if fn == nil {
		return
	}
	s.fns = append(s.fns, fn)
}

func (s *shutdownManager) Run(log *slog.Logger) {
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	err := servicerunner.
		NewServiceRunner(s.fns...).
		Run(shutdownCtx)
	if err != nil {
		log.Error("Error shutting down services", slog.Any("error", err))
	}
}
