//go:build unit

package actors

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/italypaleale/francis/components"
	"github.com/italypaleale/francis/components/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/italypaleale/provino/internal/config"
)

// The health check deadline of the tests that wait for a registration to expire
// The SQLite provider requires it to be longer than its query timeout, which is 5s by default
const testHealthCheckDeadline = 6 * time.Second

// Register a host at the test host's address the way a killed process leaves its registration behind: registered once, and never health-checked again
// It returns the provider and the host ID, so a test can keep the registration alive instead
func plantRegistration(t *testing.T) (*sqlite.SQLiteProvider, string) {
	t.Helper()

	cfg := config.Get()
	providerCfg := components.NewProviderConfig()
	providerCfg.HostHealthCheckDeadline = testHealthCheckDeadline
	provider, err := sqlite.NewSQLiteProvider(slog.New(slog.DiscardHandler), sqlite.SQLiteProviderOptions{
		ConnectionString: cfg.GetDatabase().ConnectionString,
	}, providerCfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = provider.Close()
	})

	err = provider.Init(t.Context())
	require.NoError(t, err)

	res, err := provider.RegisterHost(t.Context(), components.RegisterHostReq{Address: cfg.Actors.Address})
	require.NoError(t, err)

	return provider, res.HostID
}

// A process restarted at the address of one that was killed waits for the killed one's registration to expire, reporting itself not ready meanwhile, and then runs jobs
func TestHostWaitsForAStaleRegistrationToExpire(t *testing.T) {
	// Once the host registers it runs the peer server, which races with itself while shutting down
	if raceDetectorEnabled {
		t.Skip("skipped under the race detector: the francis peer server races with itself while shutting down")
	}

	host := newTestHost(t, testHostOptions{healthCheckDeadline: testHealthCheckDeadline})
	plantRegistration(t)
	planted := time.Now()

	runErrCh := host.run(t)

	// The registration holds the address, so the host waits rather than failing, and isn't ready
	select {
	case <-host.Ready():
		t.Fatal("the host was ready while another registration held its address")
	case err := <-runErrCh:
		t.Fatalf("the host stopped while another registration held its address: %v", err)
	case <-time.After(testHealthCheckDeadline / 2):
	}

	// The provider removes the registration once its health check is older than the deadline, and the host registers after that
	select {
	case <-host.Ready():
	case err := <-runErrCh:
		t.Fatalf("the host stopped instead of registering once the other registration expired: %v", err)
	case <-time.After(3 * testHealthCheckDeadline):
		t.Fatal("timed out waiting for the host to register once the other registration expired")
	}
	assert.GreaterOrEqual(t, time.Since(planted), testHealthCheckDeadline, "the host registered before the other registration expired")

	// The API's rate limiters and jobs were created before the host that registered, and reach it all the same
	allowed, _, err := host.IngestRateLimiter().Allow(t.Context(), "test")
	require.NoError(t, err)
	assert.True(t, allowed)

	imageID := uuid.NewV4()
	source := host.upload(t, imageID, 800, 600)
	jobID := host.startJob(t, JobRequest{ImageID: imageID.String(), Source: &source, Variants: []VariantSpec{webpSpec(100, 100)}})
	host.waitForJob(t, imageID, jobID, StatusCompleted)
}

// Shutting down while the host waits for a stale registration to expire is a clean exit rather than a failure
func TestHostStopsCleanlyWhileWaitingForARegistration(t *testing.T) {
	host := newTestHost(t, testHostOptions{healthCheckDeadline: testHealthCheckDeadline})
	plantRegistration(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- host.Run(ctx)
	}()

	// Give the host time to be refused, while the registration is still far from expiring
	select {
	case err := <-runErrCh:
		t.Fatalf("the host stopped while another registration held its address: %v", err)
	case <-time.After(testHealthCheckDeadline / 2):
	}

	cancel()
	select {
	case err := <-runErrCh:
		require.NoError(t, err)
	case <-time.After(testHealthCheckDeadline):
		t.Fatal("the host didn't stop while waiting for the other registration to expire")
	}
}

// A registration that keeps sending health checks belongs to a host that's still running, so the host gives up once no stale registration could have lasted that long
func TestHostGivesUpOnALiveRegistration(t *testing.T) {
	host := newTestHost(t, testHostOptions{healthCheckDeadline: testHealthCheckDeadline})
	provider, hostID := plantRegistration(t)

	// Keep the registration healthy, as another running instance configured with the same address does
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	wg.Go(func() {
		ticker := time.NewTicker(testHealthCheckDeadline / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_, _ = provider.UpdateActorHost(ctx, hostID, components.UpdateActorHostReq{UpdateLastHealthCheck: true})
			case <-ctx.Done():
				return
			}
		}
	})

	start := time.Now()
	runErrCh := host.run(t)

	select {
	case err := <-runErrCh:
		require.ErrorIs(t, err, components.ErrHostAlreadyRegistered)
		require.ErrorContains(t, err, "actors.address")
	case <-time.After(3 * testHealthCheckDeadline):
		t.Fatal("the host kept waiting for a registration that never expires")
	}

	// Giving up sooner than the deadline could fail a restart whose stale registration was about to expire
	assert.GreaterOrEqual(t, time.Since(start), testHealthCheckDeadline)

	select {
	case <-host.Ready():
		t.Error("the host reported itself ready although it never registered")
	default:
	}
}
