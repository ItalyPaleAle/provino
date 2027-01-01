//go:build unit

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/italypaleale/provino/client"
	"github.com/italypaleale/provino/manifest"
	"github.com/italypaleale/provino/variant"
	"github.com/italypaleale/provino/webhook"
)

const (
	testWebhookSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw" //nolint:gosec // A test fixture, not a credential
	testAPIKey        = "pvk_test0123456789abcdefghijklmnopqr"   //nolint:gosec // A test fixture, not a credential
)

// Read the configuration of the quick start out of the README, so the test fails when the README stops describing a configuration that works
// It's returned as the README has it, because decoding it would lose the `!file` tag that the key is read with
func readmeConfig(t *testing.T) string {
	t.Helper()

	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	require.NoError(t, err)

	const start = "```yaml\n# config.yaml\n"
	_, block, found := strings.Cut(string(readme), start)
	require.True(t, found, "the README has no YAML block starting with '# config.yaml', which this test reads the quick start from")
	block, _, found = strings.Cut(block, "```")
	require.True(t, found)
	return block
}

// The quick start of the README, step by step: the same configuration, the same upload a curl command sends, and the manifest at the path the README names
func TestReadmeQuickStart(t *testing.T) {
	dir := t.TempDir()

	// echo "pvk_$(openssl rand -hex 24)" > api-key
	const key = "pvk_0123456789abcdef0123456789abcdef0123456789abcdef" //nolint:gosec // A test fixture, not a credential
	err := os.WriteFile(filepath.Join(dir, "api-key"), []byte(key+"\n"), 0o600)
	require.NoError(t, err)

	// Only the ports change, since the defaults may be taken; the storage and the database keep their relative paths, which resolve inside the working folder
	// The README has to bind the server to the loopback interface, so trying provino out never opens it to the network
	const bind = "server:\n  bind: 127.0.0.1\n"
	cfg := readmeConfig(t)
	require.Contains(t, cfg, bind)
	ports := map[string]any{}
	baseURL := useFreePorts(t, ports)
	overrides, err := yaml.Marshal(ports)
	require.NoError(t, err)
	cfg = strings.Replace(cfg, bind, string(overrides), 1)
	err = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o600)
	require.NoError(t, err)

	p := startProvino(t, dir)
	p.waitReady(t, baseURL)

	// curl -F 'image=@photo.jpg' sends a single part named "image", with the file name and a content type
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="image"; filename="photo.jpg"`)
	header.Set("Content-Type", "image/jpeg")
	part, err := mw.CreatePart(header)
	require.NoError(t, err)
	_, err = part.Write(testJPEG(t, 1200, 800))
	require.NoError(t, err)
	err = mw.Close()
	require.NoError(t, err)

	status, res := call(t, http.MethodPost, baseURL+"/v1/public/ingest", key, mw.FormDataContentType(), &body)
	require.Equal(t, http.StatusAccepted, status, string(res))
	var accepted client.JobAccepted
	err = json.Unmarshal(res, &accepted)
	require.NoError(t, err)
	assert.Equal(t, "default", accepted.Namespace)
	assert.Equal(t, client.JobRunning, accepted.Status)

	// Follow the job with the route the README shows
	var job client.JobStatus
	require.Eventually(t, func() bool {
		status, res := call(t, http.MethodGet, fmt.Sprintf("%s/v1/client/images/default/%s/jobs/%s", baseURL, accepted.ImageID, accepted.JobID), key, "", nil)
		if status != http.StatusOK {
			return false
		}
		err := json.Unmarshal(res, &job)
		return err == nil && job.Status != client.JobRunning
	}, waitTimeout, 100*time.Millisecond)
	require.Equal(t, client.JobCompleted, job.Status, job.Error)

	// "Once the job completes, the manifest at data/variants/default/<id[0:2]>/<id[2:4]>/<imageId>_manifest.json lists every variant and its key"
	id := accepted.ImageID
	content, err := os.ReadFile(filepath.Join(dir, "data", "variants", "default", id[0:2], id[2:4], id+"_manifest.json")) //nolint:gosec // The path is in the test's own folder
	require.NoError(t, err, "the manifest isn't where the README says it is")
	m, err := manifest.Parse(content)
	require.NoError(t, err)
	assert.Equal(t, manifest.StatusCompleted, m.Status)
	require.Len(t, m.Variants, 2, "the README's static authorizer asks for two variants")
	for _, entry := range m.Variants {
		assert.Equal(t, variant.FormatWebP, entry.Format)
		info, err := os.Stat(filepath.Join(dir, "data", "variants", filepath.FromSlash(entry.Key)))
		require.NoError(t, err, "the variant %s isn't stored", entry.Key)
		assert.Equal(t, entry.Size, info.Size())
	}

	// The database is where the README's default puts it
	_, err = os.Stat(filepath.Join(dir, "data", "actors.db"))
	require.NoError(t, err)

	// A termination signal shuts the service down cleanly
	p.signal(t, syscall.SIGTERM)
	assert.Equal(t, 0, p.wait(t), "provino didn't exit cleanly on SIGTERM")
}

// A configuration that can't work stops the process at startup, with a non-zero code and a message that says what's wrong
func TestStartupFailures(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]any
		want   string
	}{
		{
			name:   "no configuration file",
			config: nil,
			want:   "Could not find a configuration file",
		},
		{
			name: "an API key without the prefix",
			config: map[string]any{
				"auth": map[string]any{"apiKeys": []any{map[string]any{"id": "k", "key": "not-a-provino-key", "scopes": []any{"server"}}}},
			},
			want: "Invalid configuration",
		},
		{
			name: "a webhook endpoint without authentication",
			config: map[string]any{
				"notify": map[string]any{"endpoints": map[string]any{"app": map[string]any{"url": "https://app.example/hooks"}}},
			},
			want: "Invalid configuration",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.config != nil {
				useFreePorts(t, tt.config)
				writeConfig(t, dir, tt.config)
			}

			p := startProvino(t, dir)
			code := p.wait(t)
			assert.NotEqual(t, 0, code, "provino started with an invalid configuration")
			assert.Contains(t, p.output.String(), tt.want)
		})
	}
}

// The configuration of a service that stores everything in dir and reports to an HMAC endpoint
func crashTestConfig(t *testing.T, receiverURL string) (map[string]any, string) {
	t.Helper()

	cfg := map[string]any{
		"auth": map[string]any{"apiKeys": []any{map[string]any{"id": "test", "key": testAPIKey, "scopes": []any{"server"}}}},
		"notify": map[string]any{"endpoints": map[string]any{"app": map[string]any{
			"url":  receiverURL,
			"auth": map[string]any{"type": "hmac", "hmac": map[string]any{"secrets": []any{testWebhookSecret}}},
		}}},
	}
	baseURL := useFreePorts(t, cfg)
	return cfg, baseURL
}

// A job whose process is killed before it finishes is finished by the next process to start on the same database, which is what a crash or an eviction looks like
// The process gets no chance to shut down, so nothing but the durable state carries the job over
func TestAJobSurvivesAKilledProcess(t *testing.T) {
	// A rescheduled pod comes back at another address, so the killed host's registration doesn't stand in the way of the new one
	t.Run("restarted at another address", func(t *testing.T) {
		testAJobSurvivesAKilledProcess(t, false)
	})

	// A restarted container, or a single instance on a fixed address, comes back at the same address, which the killed host's registration holds until it expires
	t.Run("restarted at the same address", func(t *testing.T) {
		testAJobSurvivesAKilledProcess(t, true)
	})
}

func testAJobSurvivesAKilledProcess(t *testing.T, sameAddress bool) {
	t.Helper()

	// The receiver fails every delivery until the first process is gone, so the job is still running when it's killed
	verifier, err := webhook.NewVerifier(t.Context(), webhook.WithHMACSecrets(testWebhookSecret), webhook.WithEndpoint("app"))
	require.NoError(t, err)
	var rejecting atomic.Bool
	rejecting.Store(true)
	var attempts atomic.Int64
	delivered := make(chan string, 8)
	rcv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		webhook.HandleEvent(verifier, func(r *http.Request, e *webhook.Event) error {
			if rejecting.Load() {
				return assert.AnError
			}
			delivered <- r.Header.Get(webhook.HeaderID)
			return nil
		}).ServeHTTP(w, r)
	}))
	t.Cleanup(rcv.Close)

	dir := t.TempDir()
	cfg, baseURL := crashTestConfig(t, rcv.URL)
	writeConfig(t, dir, cfg)

	first := startProvino(t, dir)
	first.waitReady(t, baseURL)

	c, err := client.New(baseURL, client.WithAPIKey(testAPIKey))
	require.NoError(t, err)
	imageID := uuid.NewV4().String()
	accepted, err := c.Upload(t.Context(), client.UploadMetadata{
		Namespace: "default",
		ImageID:   imageID,
		Variants:  []variant.Spec{{Format: variant.FormatWebP, Quality: 80, Size: variant.Resolution{Width: 300, Height: 300}}},
		Notify:    &webhook.Notify{},
	}, bytes.NewReader(testJPEG(t, 900, 600)))
	require.NoError(t, err)

	// The first failed delivery means the variants are stored and only the notification is left, so the job is mid-flight
	require.Eventually(t, func() bool { return attempts.Load() > 0 }, waitTimeout, 10*time.Millisecond, "the event was never attempted")
	first.signal(t, syscall.SIGKILL)
	assert.Equal(t, -int(syscall.SIGKILL), first.wait(t))
	rejecting.Store(false)

	if !sameAddress {
		section(cfg, "actors")["address"] = net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
		writeConfig(t, dir, cfg)
	}
	second := startProvino(t, dir)

	// The killed host never unregistered, so a process at its address waits for that registration to expire, rather than exiting, and isn't ready meanwhile
	if sameAddress {
		second.waitOutput(t, "waiting for the registration to expire")
		status, _ := call(t, http.MethodGet, baseURL+"/readyz", "", "", nil)
		assert.Equal(t, http.StatusServiceUnavailable, status, "the process was ready while the killed host's registration held its address")
	}
	second.waitReady(t, baseURL)

	// The new host picks the job up once the next poll for due alarms finds its retry, which waits for the killed host's registration to expire, and takes about 20 seconds
	select {
	case id := <-delivered:
		assert.Equal(t, accepted.JobID+".image.optimized", id, "the event was redelivered as a different message")
	case <-time.After(2 * time.Minute):
		t.Fatalf("the event was never delivered after the restart (%d attempts reached the receiver)", attempts.Load())
	}

	// Until the killed host's registration expires, Francis can still place an actor on it, such as the status lookup's rate limiter, and a call to that actor fails once it times out
	// A process at the same address registers only after that registration is gone, so it never sees such a failure
	var job client.JobStatus
	if sameAddress {
		job, err = c.WaitForJob(t.Context(), "default", imageID, accepted.JobID, 100*time.Millisecond)
		require.NoError(t, err)
	} else {
		require.Eventually(t, func() bool {
			var waitErr error
			job, waitErr = c.WaitForJob(t.Context(), "default", imageID, accepted.JobID, 100*time.Millisecond)
			return waitErr == nil
		}, waitTimeout, time.Second, "the job's status never became readable once the killed host's registration expired")
	}
	assert.Equal(t, client.JobCompleted, job.Status, job.Error)
	assert.Equal(t, 1, job.Completed)

	second.signal(t, syscall.SIGTERM)
	assert.Equal(t, 0, second.wait(t))
}

// The variants over the limit of concurrent encodes start as soon as the others are done
// They used to wait for a poll that ran every 30 seconds, which only the binary shows because the other tests set a shorter interval
func TestVariantsOverTheEncodeLimitDoNotStall(t *testing.T) {
	dir := t.TempDir()
	cfg := map[string]any{
		"auth":   map[string]any{"apiKeys": []any{map[string]any{"id": "test", "key": testAPIKey, "scopes": []any{"server"}}}},
		"images": map[string]any{"maxConcurrentEncodes": 1},
	}
	baseURL := useFreePorts(t, cfg)
	writeConfig(t, dir, cfg)
	p := startProvino(t, dir)
	p.waitReady(t, baseURL)

	variants := make([]variant.Spec, 4)
	for i := range variants {
		variants[i] = variant.Spec{Format: variant.FormatWebP, Quality: 80, Size: variant.Resolution{Width: 100 * (i + 1)}}
	}
	c, err := client.New(baseURL, client.WithAPIKey(testAPIKey))
	require.NoError(t, err)
	imageID := uuid.NewV4().String()
	accepted, err := c.Upload(t.Context(), client.UploadMetadata{Namespace: "default", ImageID: imageID, Variants: variants}, bytes.NewReader(testJPEG(t, 900, 600)))
	require.NoError(t, err)

	// It takes about 2 seconds, and would take 90 if each of the last three variants waited for 30
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	job, err := c.WaitForJob(ctx, "default", imageID, accepted.JobID, 100*time.Millisecond)
	require.NoError(t, err, "the job stalled")
	assert.Equal(t, client.JobCompleted, job.Status, job.Error)
	assert.Equal(t, len(variants), job.Completed)
}

// Draining the host through the management API makes the process exit with a non-zero code, so a supervisor that only restarts failed processes starts a new one
func TestADrainedProcessExitsWithAnError(t *testing.T) {
	const token = "mgmt-token-0123456789abcdefghijklmnopqrstuv" //nolint:gosec // A test fixture, not a credential

	dir := t.TempDir()
	cfg := map[string]any{
		"auth": map[string]any{"apiKeys": []any{map[string]any{"id": "test", "key": testAPIKey, "scopes": []any{"server"}}}},
	}
	baseURL := useFreePorts(t, cfg)
	managementURL := "http://127.0.0.1:" + strconv.Itoa(freePort(t))
	section(cfg, "actors")["management"] = map[string]any{
		"enabled":          true,
		"bind":             strings.TrimPrefix(managementURL, "http://"),
		"managementTokens": []any{token},
	}
	writeConfig(t, dir, cfg)

	p := startProvino(t, dir)
	p.waitReady(t, baseURL)

	// The process is the only host, so the drain is forced past the check that keeps the last server of an actor type
	status, res := call(t, http.MethodGet, managementURL+"/api/v1/hosts", token, "", nil)
	require.Equal(t, http.StatusOK, status, string(res))
	var hosts struct {
		Items []struct {
			HostID string `json:"hostId"`
		} `json:"items"`
	}
	err := json.Unmarshal(res, &hosts)
	require.NoError(t, err)
	require.Len(t, hosts.Items, 1)

	status, res = call(t, http.MethodPost, managementURL+"/api/v1/hosts/"+hosts.Items[0].HostID+"/drain", token, "application/json", strings.NewReader(`{"force":true,"timeout":"10s","reason":"test"}`))
	require.Less(t, status, 300, string(res))

	assert.Equal(t, 1, p.wait(t), "a drained process must exit with a non-zero code")
	assert.Contains(t, p.output.String(), "drained through the management API")
}
