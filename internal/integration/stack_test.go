//go:build unit

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
	"uuid"

	"github.com/italypaleale/go-kit/servicerunner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/italypaleale/provino/client"
	"github.com/italypaleale/provino/internal/actors"
	"github.com/italypaleale/provino/internal/auth"
	"github.com/italypaleale/provino/internal/authorizer"
	"github.com/italypaleale/provino/internal/config"
	"github.com/italypaleale/provino/internal/imaging"
	"github.com/italypaleale/provino/internal/notify"
	"github.com/italypaleale/provino/internal/server"
	"github.com/italypaleale/provino/internal/signing"
	"github.com/italypaleale/provino/internal/store"
	"github.com/italypaleale/provino/manifest"
)

// API keys the tests authenticate with
// The backend holds the server scope, and the two browsers hold the ingest scope with subjects of their own
const (
	serverKey   = "pvk_server0123456789abcdefghijklmnop"
	browserKey  = "pvk_browser0123456789abcdefghijklmno"
	browser2Key = "pvk_browser20123456789abcdefghijklmn"
)

// The namespace the backend stores its images in, in the tests that don't let an authorizer choose one
const testNamespace = "tenant-a"

// How long a test waits for a job to finish, or for the stack to become ready
// A job in these tests takes well under a second, so the deadline only matters on a slow or overloaded machine
const waitTimeout = 30 * time.Second

// stackOptions changes the configuration a stack runs with
type stackOptions struct {
	configure func(c *config.Config)
}

// stack is a provino service running in this process, with every component wired the way cmd/provino wires it
// It keeps its database and stores in a folder of its own, which survives a restart, so a test can stop the service and start it again on the same state
type stack struct {
	dir     string
	baseURL string

	// A store of its own on the same folders, so a test can look at what the service wrote without going through it
	store *store.Store

	// Stops the running service and waits for it to exit, or nil when it isn't running
	stopFn func(t *testing.T)
}

// Start a stack that is ready to accept requests, which is stopped when the test ends
func newStack(t *testing.T, opts stackOptions) *stack {
	t.Helper()

	// The Francis peer server races with itself while shutting down, which the actors package works around in the same way
	// These tests still run in "make test-e2e"
	if raceDetectorEnabled {
		t.Skip("skipped under the race detector: the francis peer server races with itself while shutting down")
	}

	dir := t.TempDir()
	port := freePort(t)
	s := &stack{
		dir:     dir,
		baseURL: "http://127.0.0.1:" + strconv.Itoa(port),
	}

	// Everything stateful lives in the stack's folder, so a restart finds the same database, stores, and cache
	t.Cleanup(config.SetTestConfig(func(c *config.Config) {
		c.Server.Bind = "127.0.0.1"
		c.Server.Port = port
		c.Server.PublicURL = s.baseURL
		c.Actors.Address = net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
		c.Actors.Runtime = config.ActorRuntimeEmbedded
		c.Actors.Database = "sqlite://" + filepath.Join(dir, "actors.db")
		c.Actors.WorkflowTimeout = waitTimeout
		c.Storage.Originals = filepath.Join(dir, "originals")
		c.Storage.Variants = filepath.Join(dir, "variants")
		c.Storage.SourceCache = filepath.Join(dir, "sources")
		c.Auth.APIKeys = []config.ConfigAPIKey{
			{ID: "server", Key: serverKey, Subject: "backend", Scopes: []string{"server"}},
			{ID: "browser", Key: browserKey, Subject: "browser-1", Scopes: []string{"ingest"}},
			{ID: "browser2", Key: browser2Key, Subject: "browser-2", Scopes: []string{"ingest"}},
		}
		if opts.configure != nil {
			opts.configure(c)
		}
	}))

	var err error
	s.store, err = store.New(store.NewOpts{
		OriginalsDSN: filepath.Join(dir, "originals"),
		VariantsDSN:  filepath.Join(dir, "variants"),
	})
	require.NoError(t, err)

	s.start(t)
	t.Cleanup(func() { s.stop(t) })

	return s
}

// Start the service on the stack's configuration and wait until it's ready
// It follows cmd/provino step by step, leaving out only the logger, metrics, and traces, so a component that's wired wrong there fails here too
func (s *stack) start(t *testing.T) {
	t.Helper()

	require.Nil(t, s.stopFn, "the stack is already running")

	cfg := config.Get()
	logger := slog.Default()

	// Validate the configuration, which also fills in the values derived from others
	err := cfg.Validate(logger)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())

	authenticators, err := auth.NewSet(ctx, cfg.Auth, cfg.Server.PublicURL)
	require.NoError(t, err)

	err = imaging.Startup(ctx, imaging.Options{Logger: logger})
	require.NoError(t, err)
	encoder := imaging.NewEncoder(cfg.Images.MaxSourcePixels)

	imageStore, err := store.New(store.NewOpts{OriginalsDSN: cfg.Storage.Originals, VariantsDSN: cfg.Storage.Variants})
	require.NoError(t, err)

	signingKeys, err := signing.LoadKeySet(cfg.Signing)
	require.NoError(t, err)
	notifier, err := notify.New(cfg.Notify, signingKeys)
	require.NoError(t, err)
	uploadAuthorizer, err := authorizer.New(cfg.Authorizer, cfg.Images, signingKeys)
	require.NoError(t, err)

	// The deadline of a workflow and its retries wait on alarms, so the host polls for them far more often than production does
	hostOpts := actors.NewHostOpts{
		Store:    imageStore,
		Encoder:  encoder,
		Logger:   logger,
		Notifier: notifier,
	}
	hostOpts.SetTestAlarmsPollInterval(200 * time.Millisecond)
	actorHost, err := actors.NewHost(hostOpts)
	require.NoError(t, err)

	apiServer, err := server.NewServer(server.NewServerOpts{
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
	require.NoError(t, err)

	// The host and the server run under one service runner, as in cmd/provino, so either one failing stops both
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- servicerunner.NewServiceRunner(actorHost.Run, apiServer.Run).Run(ctx)
	}()

	s.stopFn = func(t *testing.T) {
		t.Helper()

		cancel()
		select {
		case err := <-runErrCh:
			require.NoError(t, err, "the service stopped with an error")
		case <-time.After(20 * time.Second):
			t.Error("timed out waiting for the service to stop")
		}

		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		err := authenticators.Close(closeCtx)
		assert.NoError(t, err)
	}

	// The readiness route is what a load balancer waits on, so it's what the tests wait on too
	deadline := time.Now().Add(waitTimeout)
	for {
		select {
		case err := <-runErrCh:
			// The service stopped before it was ready, so there's nothing left to stop
			s.stopFn = nil
			cancel()
			require.NoError(t, err, "the service stopped before it was ready")
			t.Fatal("the service stopped before it was ready")
		default:
		}

		if s.ready(t) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the service to be ready")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Report whether the readiness route answers 204
func (s *stack) ready(t *testing.T) bool {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.baseURL+"/readyz", nil)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		// The listener may not be open yet
		return false
	}
	_ = res.Body.Close()
	return res.StatusCode == http.StatusNoContent
}

// Stop the service, if it's running, and wait for it to exit
func (s *stack) stop(t *testing.T) {
	t.Helper()

	if s.stopFn == nil {
		return
	}
	stopFn := s.stopFn
	s.stopFn = nil
	stopFn(t)
}

// Stop the service and start it again on the same database and stores, the way a rolling restart does
func (s *stack) restart(t *testing.T) {
	t.Helper()

	s.stop(t)
	s.start(t)
}

// Return a client of the API, authenticated as the backend
func (s *stack) client(t *testing.T) *client.Client {
	t.Helper()

	c, err := client.New(s.baseURL, client.WithAPIKey(serverKey))
	require.NoError(t, err)
	return c
}

// Wait for a job of an image in testNamespace to finish, through the client API
func (s *stack) waitForJob(t *testing.T, imageID string, jobID string) client.JobStatus {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
	defer cancel()
	status, err := s.client(t).WaitForJob(ctx, testNamespace, imageID, jobID, 100*time.Millisecond)
	require.NoError(t, err, "the job did not finish")
	return status
}

// Read the image's manifest straight from the variants store
func (s *stack) manifest(t *testing.T, namespace string, imageID string) manifest.Manifest {
	t.Helper()

	id, err := uuid.Parse(imageID)
	require.NoError(t, err)
	content, err := s.store.ReadManifestConsistent(t.Context(), namespace, id)
	require.NoError(t, err)
	m, err := manifest.Parse(content)
	require.NoError(t, err)
	return m
}

// apiResponse is the status and body of a request the tests send without the client package, the way a browser does
type apiResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// Decode the body as JSON
func (r apiResponse) decode(t *testing.T, into any) {
	t.Helper()

	err := json.Unmarshal(r.Body, into)
	require.NoError(t, err, "the body isn't JSON: %s", string(r.Body))
}

// Return the error code of an error response
func (r apiResponse) errorCode(t *testing.T) string {
	t.Helper()

	var body client.Error
	r.decode(t, &body)
	return body.Code
}

// Upload an image the way a browser does, with the metadata part first and the image named as a file input names it
func (s *stack) ingest(t *testing.T, token string, uploadContext json.RawMessage, img []byte) apiResponse {
	t.Helper()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if uploadContext != nil {
		metadata, err := json.Marshal(client.IngestMetadata{Context: uploadContext})
		require.NoError(t, err)
		err = mw.WriteField("metadata", string(metadata))
		require.NoError(t, err)
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="image"; filename="photo.png"`)
	header.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(header)
	require.NoError(t, err)
	_, err = part.Write(img)
	require.NoError(t, err)
	err = mw.Close()
	require.NoError(t, err)

	return s.call(t, http.MethodPost, "/v1/public/ingest", token, mw.FormDataContentType(), &body)
}

// Look up a job through the public route, as the browser that started it does
func (s *stack) publicJob(t *testing.T, token string, namespace string, imageID string, jobID string) apiResponse {
	t.Helper()

	return s.call(t, http.MethodGet, fmt.Sprintf("/v1/public/images/%s/%s/jobs/%s", namespace, imageID, jobID), token, "", nil)
}

// Send a request to the service and read its response
func (s *stack) call(t *testing.T, method string, path string, token string, contentType string, body io.Reader) apiResponse {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, s.baseURL+path, body)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	return apiResponse{StatusCode: res.StatusCode, Header: res.Header, Body: data}
}

// Encode a PNG of the given size with a gradient, so every variant has real content to scale
// It's built with the standard library rather than libvips, so the fixture doesn't depend on the code under test
func testPNG(t *testing.T, width int, height int) []byte {
	t.Helper()

	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.Set(x, y, color.NRGBA{R: uint8(x * 255 / width), G: uint8(y * 255 / height), B: 128, A: 255}) //nolint:gosec // Both values are below 256
		}
	}

	var buf bytes.Buffer
	err := png.Encode(&buf, img)
	require.NoError(t, err)
	return buf.Bytes()
}

// Pick a port that is free right now, since the actor host and the server both need an explicit one
func freePort(t *testing.T) int {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx
	require.NoError(t, err)
	addr, ok := l.Addr().(*net.TCPAddr)
	require.True(t, ok)
	err = l.Close()
	require.NoError(t, err)

	return addr.Port
}

// Count the files under a folder of the stack, which is how a test checks that a refused or failed request left nothing behind
func (s *stack) countFiles(t *testing.T, folder string) int {
	t.Helper()

	count := 0
	err := filepath.WalkDir(filepath.Join(s.dir, folder), func(_ string, d os.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		if !d.IsDir() {
			count++
		}
		return nil
	})
	require.NoError(t, err)
	return count
}
