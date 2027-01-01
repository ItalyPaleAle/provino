//go:build unit

package integration

import (
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/italypaleale/provino/client"
	"github.com/italypaleale/provino/imagekeys"
	"github.com/italypaleale/provino/internal/config"
	"github.com/italypaleale/provino/variant"
	"github.com/italypaleale/provino/webhook"
)

// The context browser-1 attaches to its uploads, which the authorizer allows
const albumContext = `{"album":"a1"}`

// Configure both types of asymmetric key so receivers see the mixed set during a rollout
func withSignedApps(t *testing.T, authorizerURL, receiverURL, authorizerAuth, receiverAuth string) func(c *config.Config) {
	t.Helper()

	_, ed, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	ml, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(ml)
	require.NoError(t, err)

	return func(c *config.Config) {
		c.Signing.Ed25519.Keys = []string{"whsk_" + base64.StdEncoding.EncodeToString(ed.Seed())}
		c.Signing.MLDSA.Keys = []string{string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}
		c.Authorizer = config.ConfigAuthorizer{
			Type: config.AuthorizerHTTP,
			HTTP: config.ConfigAuthorizerHTTP{
				URL: authorizerURL, Timeout: 5 * time.Second, Auth: config.ConfigOutboundAuth{Type: authorizerAuth},
			},
		}
		c.Notify.Endpoints = map[string]config.ConfigNotifyEndpoint{
			"app": {URL: receiverURL, Timeout: 5 * time.Second, Auth: config.ConfigOutboundAuth{Type: receiverAuth}},
		}
	}
}

func (r *receiver) trust(v *webhook.Verifier)      { r.verifier.Store(v) }
func (a *authorizerApp) trust(v *webhook.Verifier) { a.verifier.Store(v) }

// Poll the public status route as a browser does, until the job is no longer running
func (s *stack) waitForPublicJob(t *testing.T, token string, namespace string, imageID string, jobID string) client.JobStatus {
	t.Helper()

	var status client.JobStatus
	require.Eventually(t, func() bool {
		res := s.publicJob(t, token, namespace, imageID, jobID)
		if !assert.Equal(t, http.StatusOK, res.StatusCode, string(res.Body)) {
			return true
		}
		res.decode(t, &status)
		return status.Status != client.JobRunning
	}, waitTimeout, 100*time.Millisecond, "the job did not finish (last seen: %+v)", status)
	require.False(t, t.Failed())
	return status
}

// A browser upload goes through every component an application touches: the authorizer it runs, provino's published keys, the public status route, and the webhook
func TestBrowserUploadDecidedByTheApplication(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authorizer string
		receiver   string
	}{
		{"ed25519", config.OutboundAuthEd25519, config.OutboundAuthEd25519},
		{"mldsa authorizer", config.OutboundAuthMLDSA, config.OutboundAuthEd25519},
		{"mldsa webhook", config.OutboundAuthEd25519, config.OutboundAuthMLDSA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testBrowserUploadDecidedByTheApplication(t, tc.authorizer, tc.receiver)
		})
	}
}

func testBrowserUploadDecidedByTheApplication(t *testing.T, authorizerAuth, receiverAuth string) {
	t.Helper()

	takenID := uuid.NewV4()
	app := newAuthorizerApp(t, func(req *webhook.AuthorizeRequest) (*webhook.AuthorizeResponse, bool) {
		switch {
		case req.Subject == "browser-1" && string(req.Context) == albumContext:
			return &webhook.AuthorizeResponse{
				Namespace: "tenant-b",
				Variants:  []variant.Spec{webp(300, 300)},
				Notify:    &webhook.Notify{Endpoint: "app", Context: json.RawMessage(`{"album":"a1","user":"browser-1"}`)},
			}, true
		case req.Subject == "browser-1":
			// The application picks the ID itself, which is one that's already taken in the second upload below
			return &webhook.AuthorizeResponse{Namespace: "tenant-b", ImageID: takenID.String()}, true
		default:
			return nil, false
		}
	})
	rcv := newReceiver(t)
	s := newStack(t, stackOptions{configure: withSignedApps(t, app.URL, rcv.URL, authorizerAuth, receiverAuth)})

	// Both apps verify the request using the mixed key set the service publishes
	v, err := webhook.NewVerifier(t.Context(), webhook.WithJWKS(s.baseURL+"/.well-known/provino-keys.json", nil), webhook.WithEndpoint("app"))
	require.NoError(t, err)
	t.Cleanup(func() {
		err := v.Close(context.Background())
		assert.NoError(t, err)
	})
	app.trust(v)
	rcv.trust(v)

	// The authorizer decides the namespace and the variants, from the subject and the context the browser sent
	res := s.ingest(t, browserKey, json.RawMessage(albumContext), testPNG(t, 900, 600))
	require.Equal(t, http.StatusAccepted, res.StatusCode, string(res.Body))
	var accepted client.JobAccepted
	res.decode(t, &accepted)
	assert.Equal(t, "tenant-b", accepted.Namespace)
	assert.Equal(t, client.JobRunning, accepted.Status)

	asked := app.received()
	require.Len(t, asked, 1)
	assert.Equal(t, webhook.AuthorizeVersion, asked[0].Version)
	assert.Equal(t, "browser-1", asked[0].Subject)
	assert.JSONEq(t, albumContext, string(asked[0].Context))

	// The browser follows its own job on the public route, which reports it to no one else
	status := s.waitForPublicJob(t, browserKey, "tenant-b", accepted.ImageID, accepted.JobID)
	assert.Equal(t, client.JobCompleted, status.Status, status.Error)
	assert.Equal(t, 1, status.Completed)
	other := s.publicJob(t, browser2Key, "tenant-b", accepted.ImageID, accepted.JobID)
	assert.Equal(t, http.StatusNotFound, other.StatusCode)
	assert.Equal(t, "job_not_found", other.errorCode(t))

	// The backend can still read it through the client API
	backendStatus, err := s.client(t).Job(t.Context(), "tenant-b", accepted.ImageID, accepted.JobID)
	require.NoError(t, err)
	assert.Equal(t, status, backendStatus)

	// The event reached the endpoint the authorizer named, with the authorizer's context rather than the browser's
	d := rcv.next(t)
	assert.Equal(t, webhook.EventImageOptimized, d.Event.Type)
	assert.Equal(t, accepted.JobID, d.Event.Data.JobID)
	assert.JSONEq(t, `{"album":"a1","user":"browser-1"}`, string(d.Event.Data.Context))

	m := s.manifest(t, "tenant-b", accepted.ImageID)
	require.Len(t, m.Variants, 1)
	assertStoredVariant(t, s, m.Variants[0])
	assert.Equal(t, [2]int{300, 200}, [2]int{m.Variants[0].Width, m.Variants[0].Height})

	t.Run("the authorizer refuses", func(t *testing.T) {
		before := s.countFiles(t, "originals")

		res := s.ingest(t, browser2Key, nil, testPNG(t, 64, 64))
		assert.Equal(t, http.StatusForbidden, res.StatusCode)
		assert.Equal(t, "upload_refused", res.errorCode(t))
		assert.Equal(t, before, s.countFiles(t, "originals"), "a refused upload stored its image")
	})

	t.Run("the authorizer picks an ID that's taken", func(t *testing.T) {
		// The first upload with the ID stores it, and its job runs with no variants
		res := s.ingest(t, browserKey, json.RawMessage(`{}`), testPNG(t, 64, 64))
		require.Equal(t, http.StatusAccepted, res.StatusCode, string(res.Body))
		var first client.JobAccepted
		res.decode(t, &first)
		assert.Equal(t, takenID.String(), first.ImageID)
		s.waitForPublicJob(t, browserKey, "tenant-b", first.ImageID, first.JobID)

		// The second is refused before its image is read, and the stored original is left as it was
		res = s.ingest(t, browserKey, json.RawMessage(`{}`), testPNG(t, 128, 128))
		assert.Equal(t, http.StatusConflict, res.StatusCode)
		assert.Equal(t, "image_exists", res.errorCode(t))

		m := s.manifest(t, "tenant-b", takenID.String())
		assert.Equal(t, imagekeys.OriginalKey("tenant-b", takenID, "png"), m.SourceKey)
		assert.Equal(t, 64, m.SourceWidth)
	})

	// Every request the authorizer answered and every event the receiver accepted was verified with the published keys
	rcv.requireNoMore(t, 500*time.Millisecond)
}
