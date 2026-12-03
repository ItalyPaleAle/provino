package actors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/italypaleale/francis/actor"
	"github.com/italypaleale/francis/builtin/ratelimit"
	"github.com/italypaleale/francis/components"
	"github.com/italypaleale/francis/host"
	"github.com/italypaleale/francis/host/local"
	"github.com/italypaleale/francis/host/remote"
	"github.com/italypaleale/go-kit/httpserver/tlsconfig"
	"github.com/italypaleale/go-kit/utils"

	"github.com/italypaleale/provino/internal/config"
	"github.com/italypaleale/provino/internal/imaging"
	"github.com/italypaleale/provino/internal/metrics"
	"github.com/italypaleale/provino/internal/notify"
	"github.com/italypaleale/provino/internal/sourcecache"
	"github.com/italypaleale/provino/internal/store"
)

// Runtime contains everything the actors need to do their work
// It's shared by every actor instance the host creates, since the actors themselves are short-lived
type Runtime struct {
	Store *store.Store
	// Local copy of the source image every variant of a job is encoded from, so the job downloads it once instead of once per variant
	SourceCache *sourcecache.Cache
	Encoder     *imaging.Encoder
	Metrics     *metrics.AppMetrics
	Log         *slog.Logger
	// Webhook endpoints jobs report their outcome to, or nil when none are configured
	Notifier *notify.Notifier
	// Actor service, which a job uses to tell its image's actor that it finished
	Service *actor.Service

	// How long each forward or compensation handler may execute after a worker starts it
	WorkflowTimeout time.Duration
	// How long the status of a finished job is retained
	// Zero retains it indefinitely
	CompletedWorkflowRetention time.Duration
}

// ErrAdministrativeDrain is returned by Run after the host was drained through the management API
// A drained host can't run again, so the process should exit for a new one to take its place
var ErrAdministrativeDrain = host.ErrAdministrativeDrain

// Host runs the Francis actor host that executes the jobs
//
// The runtime backing it is chosen by "actors.runtime": embedded in this process (Francis' "local" topology), which needs no control plane to be deployed alongside the service, or a standalone Francis runtime this process only connects to (the "remote" topology), which is what scaling past a handful of instances wants
// Both hosts implement the same host.Host interface, so everything below this line is identical in either topology
type Host struct {
	// The Francis host every actor call is forwarded to, and the service built on it, which is the one the API, the jobs, and the rate limiters use
	// Run replaces the Francis host while an earlier registration at the same address is in the way, and the service keeps working across the replacement
	current *currentHost
	service *actor.Service
	// Creates a Francis host with provino's actors registered on it, which Run calls again for every attempt at registering
	newFrancisHost func() (host.Host, error)

	// Closed once a Francis host has registered, whichever attempt that took
	// The API reads it for /readyz from before Run starts, so it can't be the channel of any one Francis host
	ready     chan struct{}
	readyOnce sync.Once

	// Address the actor host registers at, and how long a registration there lives without health checks
	address             string
	healthCheckDeadline time.Duration
	log                 *slog.Logger

	jobs              *hostJobs
	ingestRateLimiter *ratelimit.RateLimitService
	statusRateLimiter *ratelimit.RateLimitService
	sourceCache       *sourcecache.Cache

	// Starts reloading the management API's TLS certificate when its files change, or nil when there's nothing to watch
	managementCertWatch tlsconfig.CertWatchFn
}

// How long Run waits between attempts at registering while an earlier registration at the same address hasn't expired yet
const registrationRetryInterval = time.Second

// NewHostOpts contains the options for NewHost
type NewHostOpts struct {
	Store      *store.Store
	Encoder    *imaging.Encoder
	AppMetrics *metrics.AppMetrics
	Logger     *slog.Logger
	Notifier   *notify.Notifier

	// Overrides used by the tests only, so a test doesn't run on the production intervals
	alarmsPollInterval      time.Duration
	hostHealthCheckDeadline time.Duration
}

// NewHost creates the actor host and registers the image actor and the job workflow
func NewHost(opts NewHostOpts) (*Host, error) {
	cfg := config.Get()

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	// The cache is created before the runtime because every actor shares it, and a folder that can't be created is a failure worth reporting at startup rather than on the first job
	// Derive the cache age from the handler budget so abandoned files remain bounded while later workers can still download a swept source again
	sourceCache, err := sourcecache.New(sourcecache.Options{
		Source:  opts.Store,
		Dir:     cfg.Storage.SourceCache,
		MaxSize: cfg.Images.MaxUploadSize,
		MaxAge:  2 * cfg.Actors.WorkflowTimeout,
		Logger:  logger,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create the source image cache: %w", err)
	}

	// The embedded runtime is given its deadline explicitly, because it's also what bounds how long Run waits for a crashed host's registration to expire
	healthCheckDeadline := utils.PositiveOr(opts.hostHealthCheckDeadline, components.DefaultHostHealthCheckDeadline)

	// The topology decides how a Francis host is created, and nothing else
	// Only the embedded runtime can serve the management API, so only it can have a certificate to watch
	var (
		createHost          func() (host.Host, error)
		managementCertWatch tlsconfig.CertWatchFn
	)
	switch cfg.Actors.Runtime {
	case config.ActorRuntimeExternal:
		createHost = externalHostFactory(cfg, logger)
	default:
		createHost, managementCertWatch, err = embeddedHostFactory(cfg, logger, opts.alarmsPollInterval, healthCheckDeadline)
	}
	if err != nil {
		return nil, err
	}

	// Everything in provino reaches the actors through this service, which forwards to whichever Francis host is current
	current := &currentHost{}
	service := actor.NewService(current)

	rt := &Runtime{
		Store:                      opts.Store,
		SourceCache:                sourceCache,
		Encoder:                    opts.Encoder,
		Metrics:                    opts.AppMetrics,
		Log:                        logger.With(slog.String("scope", "actors")),
		Notifier:                   opts.Notifier,
		Service:                    service,
		WorkflowTimeout:            cfg.Actors.WorkflowTimeout,
		CompletedWorkflowRetention: cfg.Actors.CompletedWorkflowRetention,
	}

	// Create the shared per-caller limiters so every topology routes checks through Francis
	// Uploads and status lookups each get a limiter of their own, so polling the jobs of a batch of uploads never uses up the budget of the uploads
	ingestRateLimiter, err := newRateLimiter("provino-ingest", cfg.RateLimit.Rate, cfg.RateLimit.Per, cfg.RateLimit.Burst)
	if err != nil {
		return nil, err
	}
	statusRateLimiter, err := newRateLimiter("provino-status", cfg.RateLimit.Status.Rate, cfg.RateLimit.Status.Per, cfg.RateLimit.Status.Burst)
	if err != nil {
		return nil, err
	}

	// Francis owns placement and shares this strict per-host budget across every worker queue in the workflow
	// The cap is sized for encodes, which are the expensive step
	maxConcurrentEncodes := cfg.Images.MaxConcurrentEncodes
	if maxConcurrentEncodes == 0 {
		// GOMAXPROCS follows a container's CPU limit
		maxConcurrentEncodes = runtime.GOMAXPROCS(0)
	}

	jobWorkflow, err := NewJobWorkflow(rt, maxConcurrentEncodes)
	if err != nil {
		return nil, err
	}

	jobs := &jobService{
		workflow: jobWorkflow.Service(service),
		runtime:  rt,
	}

	// The image actor is what serializes the jobs of one image, so it starts every workflow
	imageActorFactory := newImageActorFactory(rt, jobs)

	// Every Francis host gets the same actors, since Francis supports registering one definition on several hosts
	// That's what lets a host that replaces another during startup run the same jobs, with the same per-host budget
	newFrancisHost := func() (host.Host, error) {
		h, err := createHost()
		if err != nil {
			return nil, err
		}

		err = h.RegisterBuiltInActor(ingestRateLimiter)
		if err != nil {
			return nil, fmt.Errorf("failed to register the rate limiter '%s': %w", ingestRateLimiter.ActorType(), err)
		}

		err = h.RegisterBuiltInActor(statusRateLimiter)
		if err != nil {
			return nil, fmt.Errorf("failed to register the rate limiter '%s': %w", statusRateLimiter.ActorType(), err)
		}

		err = h.RegisterBuiltInActor(jobWorkflow)
		if err != nil {
			return nil, fmt.Errorf("failed to register the job workflow '%s': %w", jobWorkflow.Name(), err)
		}

		err = h.RegisterActor(imageActorType, imageActorFactory)
		if err != nil {
			return nil, fmt.Errorf("failed to register the image actor: %w", err)
		}

		return h, nil
	}

	// The first Francis host is created here rather than in Run, so a configuration it rejects fails startup before the API server starts
	first, err := newFrancisHost()
	if err != nil {
		return nil, err
	}
	current.set(first)

	return &Host{
		current:             current,
		service:             service,
		newFrancisHost:      newFrancisHost,
		ready:               make(chan struct{}),
		address:             cfg.Actors.Address,
		healthCheckDeadline: healthCheckDeadline,
		log:                 logger.With(slog.String("scope", "actor-host")),
		jobs: &hostJobs{
			service: service,
			jobs:    jobs,
		},
		ingestRateLimiter:   ingestRateLimiter.Service(service),
		statusRateLimiter:   statusRateLimiter.Service(service),
		sourceCache:         sourceCache,
		managementCertWatch: managementCertWatch,
	}, nil
}

// Create a per-caller rate limiter, which every Francis host registers
func newRateLimiter(name string, rate int, per time.Duration, burst int) (*ratelimit.RateLimit, error) {
	limiter, err := ratelimit.New(name,
		ratelimit.WithRate(rate),
		ratelimit.WithPer(per),
		ratelimit.WithBurst(burst),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create the rate limiter '%s': %w", name, err)
	}

	return limiter, nil
}

// Jobs returns what the API handlers use to start jobs and read their status
func (h *Host) Jobs() Jobs {
	return h.jobs
}

// IngestRateLimiter returns the Francis service used to protect browser uploads
func (h *Host) IngestRateLimiter() *ratelimit.RateLimitService {
	return h.ingestRateLimiter
}

// StatusRateLimiter returns the Francis service used to protect the job status lookups
func (h *Host) StatusRateLimiter() *ratelimit.RateLimitService {
	return h.statusRateLimiter
}

// SourceCache returns the local cache of source images, which the upload handler writes into as an upload streams by
func (h *Host) SourceCache() *sourcecache.Cache {
	return h.sourceCache
}

// Ready returns a channel that is closed once the actor host has registered itself and can execute workflows
func (h *Host) Ready() <-chan struct{} {
	return h.ready
}

// Run the actor host
// Note this function is blocking, and will return only when the host is shut down via context cancellation.
func (h *Host) Run(ctx context.Context) error {
	// The janitor of the source image cache lives exactly as long as the host, because the files it reclaims are the ones this host's workflows left behind
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Watch the management API's certificate for as long as the host serves the API, so a renewed certificate is picked up without a restart
	// The watcher runs in the background until the context is canceled, and failing to start it is fatal, as it is for the API server's certificate
	// Every Francis host shares the same TLS configuration, so one watcher covers any host that replaces another during startup
	if h.managementCertWatch != nil {
		err := h.managementCertWatch(ctx)
		if err != nil {
			return fmt.Errorf("failed to watch for the management API's TLS certificate: %w", err)
		}
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = h.sourceCache.Run(ctx)
	})

	err := h.runFrancisHost(ctx)

	// Cancel the context to stop the janitor
	// Waiting for it keeps it from outliving the call that started it
	cancel()
	wg.Wait()

	return err
}

// Run the Francis host, replacing it for as long as an earlier registration at the same address stands in the way
// A process that was killed never unregistered, so the provider refuses a host at its address until that registration's health checks expire
// Waiting for that keeps a restarted process up, answering 503 on /readyz, rather than exiting and being restarted in a loop until the registration expires
func (h *Host) runFrancisHost(ctx context.Context) error {
	// The registration expires at most one deadline after the first refusal, because the provider deletes it once its last health check is older than that
	// The margin covers the retry interval and the clocks of hosts that share a database, so a refusal that outlasts it comes from a host that's still running
	maxWait := h.healthCheckDeadline + h.healthCheckDeadline/2

	fh := h.current.get()
	var waitingSince time.Time
	for {
		registered, err := h.runAttempt(ctx, fh, waitingSince)

		// Only a registration refused because of an earlier one at the same address is worth another attempt
		// Once a host has registered, or the process is shutting down, what Run returned is the outcome
		if registered || ctx.Err() != nil || !errors.Is(err, components.ErrHostAlreadyRegistered) {
			//nolint:wrapcheck
			return err
		}

		// Say once why the host isn't ready, and give up once the wait is longer than any stale registration can last
		now := time.Now()
		switch {
		case waitingSince.IsZero():
			waitingSince = now
			h.log.WarnContext(ctx, "A previous instance at this address may not have shut down cleanly - waiting for its registration to expire",
				slog.String("address", h.address),
				slog.Duration("maxWait", maxWait),
			)
		case now.Sub(waitingSince) >= maxWait:
			return fmt.Errorf("the actor address '%s' was still registered to another host after waiting %v for its registration to expire, so another running instance may be configured with the same 'actors.address': %w", h.address, maxWait, err)
		default:
			h.log.DebugContext(ctx, "The previous registration at this address hasn't expired yet", slog.String("address", h.address))
		}

		// Wait before the next attempt, unless the process is shut down meanwhile
		select {
		case <-time.After(registrationRetryInterval):
		case <-ctx.Done():
			return nil
		}

		// A Francis host that failed to register can't run again, so the next attempt is made by a new one, which the service forwards to from now on
		fh, err = h.newFrancisHost()
		if err != nil {
			return err
		}
		h.current.set(fh)
	}
}

// Run one Francis host until it returns, and report whether it had registered
// The host's readiness is relayed to the channel Ready returns, which has to outlive any one Francis host
func (h *Host) runAttempt(ctx context.Context, fh host.Host, waitingSince time.Time) (bool, error) {
	relayCtx, stopRelay := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-fh.Ready():
			if !waitingSince.IsZero() {
				h.log.InfoContext(ctx, "The previous registration at this address expired", slog.String("address", h.address), slog.Duration("waited", time.Since(waitingSince)))
			}
			h.readyOnce.Do(func() { close(h.ready) })
		case <-relayCtx.Done():
		}
	})

	err := fh.Run(ctx)
	stopRelay()
	wg.Wait()

	// A Francis host closes its ready channel only once it has registered, so a host that returns with it still open failed while starting
	var registered bool
	select {
	case <-fh.Ready():
		registered = true
	default:
	}

	//nolint:wrapcheck
	return registered, err
}

// Return the function that creates a host running the actor runtime inside this process
// This process is both the actor host and its own control plane, which is why it's the one that needs a database
// The options are built once, so a host created to replace another during startup is configured exactly like it, and shares its management API certificate
// It also returns the function that watches the management API's certificate, which is nil unless the API loads one from a folder
func embeddedHostFactory(cfg *config.Config, logger *slog.Logger, pollIntervalOverride time.Duration, healthCheckDeadline time.Duration) (func() (host.Host, error), tlsconfig.CertWatchFn, error) {
	providerOpt, err := providerOption(cfg)
	if err != nil {
		return nil, nil, err
	}

	pollInterval := utils.PositiveOr(pollIntervalOverride, 30*time.Second)

	// The runtime PSK derives the cluster CA the hosts use to authenticate each other with mTLS, which only matters once a second instance shares the same database
	hostOpts := []local.HostOption{
		local.WithAddress(cfg.Actors.Address),
		local.WithBindAddress(cfg.Actors.BindAddress),
		local.WithBindPort(cfg.Actors.BindPort),
		local.WithRuntimePSKs(cfg.GetRuntimePSK()),
		local.WithLogger(logger.With(slog.String("scope", "actor-host"))),
		local.WithHostHealthCheckDeadline(healthCheckDeadline),
		local.WithAlarmsPollInterval(pollInterval),
		local.WithAlarmsFetchAheadInterval(pollInterval),
		providerOpt,
	}

	// The management API is served by the host itself, which runs it for as long as the host runs
	var certWatch tlsconfig.CertWatchFn
	if cfg.Actors.Management.Enabled {
		var managementOpt local.HostOption
		managementOpt, certWatch, err = managementOption(cfg.Actors.Management)
		if err != nil {
			return nil, nil, err
		}
		hostOpts = append(hostOpts, managementOpt)
	}

	create := func() (host.Host, error) {
		h, err := local.NewHost(hostOpts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create the actor host: %w", err)
		}
		return h, nil
	}

	return create, certWatch, nil
}

// Build the host option that enables the Francis management API, along with the function that watches its certificate
// The configuration has already checked the tokens and the TLS options, so loading the certificate is the only thing left that can fail here
func managementOption(mgmt config.ConfigActorsManagement) (local.HostOption, tlsconfig.CertWatchFn, error) {
	// A nil TLS configuration serves plain HTTP, which is the case when neither a folder nor PEM values were configured
	tlsConfig, certWatch, err := tlsconfig.Load(mgmt.TLS.Path, mgmt.TLS.CertPEM, mgmt.TLS.KeyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load the management API's TLS configuration: %w", err)
	}

	opt := local.WithManagementAPI(local.ManagementOptions{
		Bind:             mgmt.Bind,
		ReadOnlyTokens:   mgmt.ReadOnlyTokens,
		ManagementTokens: mgmt.ManagementTokens,
		AllowedOrigins:   mgmt.AllowedOrigins,
		TLSConfig:        tlsConfig,
	})

	return opt, certWatch, nil
}

// Return the function that creates a host connecting to a standalone Francis runtime
// The runtime owns placement, durable job and alarm scheduling, and the database, so this process only contributes the actors it registers
// A remote host keeps retrying its registration on its own, so the function is only called once
func externalHostFactory(cfg *config.Config, logger *slog.Logger) func() (host.Host, error) {
	external := cfg.Actors.External

	opts := []remote.HostOption{
		remote.WithAddress(cfg.Actors.Address),
		remote.WithBindAddress(cfg.Actors.BindAddress),
		remote.WithBindPort(cfg.Actors.BindPort),
		remote.WithRuntimeAddresses(external.Addresses...),
		remote.WithLogger(logger.With(slog.String("scope", "actor-host"))),
	}

	// The runtime authenticates this host with exactly one of the two methods, and the configuration has already established that only one is set
	if external.BootstrapPSK != "" {
		opts = append(opts, remote.WithHostBootstrapPSK([]byte(external.BootstrapPSK)))
	} else {
		opts = append(opts, remote.WithHostBootstrapJWTFile(external.BootstrapTokenFile))
	}

	// Pinning the cluster CA is what closes the trust gap on the first connection, so opting out of it is deliberate
	caPEM := cfg.GetExternalCAPEM()
	if len(caPEM) > 0 {
		opts = append(opts, remote.WithPinnedCA(caPEM))
	} else {
		opts = append(opts, remote.WithUnsafeNoPinnedCA())
	}

	return func() (host.Host, error) {
		h, err := remote.NewHost(opts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create the actor host: %w", err)
		}
		return h, nil
	}
}

// Build the host option for the database the embedded runtime persists actor state, jobs, and alarms to
func providerOption(cfg *config.Config) (local.HostOption, error) {
	database := cfg.GetDatabase()

	switch database.Kind {
	case config.DatabaseKindSQLite:
		// The database file is created by the provider, but the folder that contains it isn't
		err := createSQLiteFolder(database)
		if err != nil {
			return nil, err
		}

		return local.WithSQLiteProvider(local.SQLiteProviderOptions{
			ConnectionString: database.ConnectionString,
		}), nil
	case config.DatabaseKindPostgres:
		return local.WithPostgresProvider(local.PostgresProviderOptions{
			ConnectionString: database.ConnectionString,
		}), nil
	default:
		return nil, fmt.Errorf("unsupported database '%s' for the embedded actor runtime", database.Kind)
	}
}

// Create the folder that contains the SQLite database file
// Connection strings that aren't plain paths are left to the provider, which knows how to parse them
func createSQLiteFolder(database config.Database) error {
	if !database.IsFilePath() {
		return nil
	}

	dir := filepath.Dir(database.ConnectionString)
	if dir == "" || dir == "." {
		return nil
	}

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		return fmt.Errorf("failed to create folder '%s' for the SQLite database: %w", dir, err)
	}

	return nil
}
