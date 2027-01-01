//go:build unit

package integration

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/italypaleale/provino/webhook"
)

// The secret the HMAC endpoints in these tests sign with
const testWebhookSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw" //nolint:gosec // A test fixture, not a credential

// delivery is one webhook request the receiver accepted
type delivery struct {
	// The webhook-id header, which stays the same across the attempts of one event
	ID    string
	Event webhook.Event
}

// receiver is an application's webhook endpoint, built with webhook.HandleEvent the way an application builds one
// Its verifier can be set after the stack starts, because a JWKS verifier fetches the keys provino publishes
type receiver struct {
	*httptest.Server

	verifier  atomic.Pointer[webhook.Verifier]
	accepted  chan delivery
	attempts  atomic.Int64
	rejecting atomic.Bool
}

// Start a receiver whose verifier checks HMAC signatures made with testWebhookSecret
func newHMACReceiver(t *testing.T) *receiver {
	t.Helper()

	v, err := webhook.NewVerifier(t.Context(), webhook.WithHMACSecrets(testWebhookSecret), webhook.WithEndpoint("app"))
	require.NoError(t, err)
	r := newReceiver(t)
	r.verifier.Store(v)
	return r
}

// Start a receiver without a verifier, which answers 503 until one is set
func newReceiver(t *testing.T) *receiver {
	t.Helper()

	r := &receiver{accepted: make(chan delivery, 64)}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.attempts.Add(1)

		v := r.verifier.Load()
		if v == nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}

		webhook.HandleEvent(v, func(req *http.Request, e *webhook.Event) error {
			// An error makes provino retry, which is how an application that's down or failing looks to it
			if r.rejecting.Load() {
				return errors.New("the receiver is rejecting deliveries")
			}
			r.accepted <- delivery{ID: req.Header.Get(webhook.HeaderID), Event: *e}
			return nil
		}).ServeHTTP(w, req)
	}))
	t.Cleanup(r.Close)
	return r
}

// Wait for the next event the receiver accepted
func (r *receiver) next(t *testing.T) delivery {
	t.Helper()

	select {
	case d := <-r.accepted:
		return d
	case <-time.After(waitTimeout):
		t.Fatalf("no event was delivered (%d attempts reached the receiver)", r.attempts.Load())
		return delivery{}
	}
}

// Check that no other event arrives within a short time, so an event delivered twice is caught
func (r *receiver) requireNoMore(t *testing.T, wait time.Duration) {
	t.Helper()

	select {
	case d := <-r.accepted:
		t.Fatalf("an unexpected event was delivered: %s %s (webhook-id %s)", d.Event.Type, d.Event.Data.JobID, d.ID)
	case <-time.After(wait):
	}
}

// authorizerApp is an application's authorizer endpoint, built with webhook.HandleAuthorize the way an application builds one
type authorizerApp struct {
	*httptest.Server

	verifier atomic.Pointer[webhook.Verifier]

	mu       sync.Mutex
	decide   func(req *webhook.AuthorizeRequest) (*webhook.AuthorizeResponse, bool)
	requests []webhook.AuthorizeRequest
}

// Start an authorizer without a verifier, which answers 503 until one is set
func newAuthorizerApp(t *testing.T, decide func(req *webhook.AuthorizeRequest) (*webhook.AuthorizeResponse, bool)) *authorizerApp {
	t.Helper()

	a := &authorizerApp{decide: decide}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		v := a.verifier.Load()
		if v == nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}

		webhook.HandleAuthorize(v, func(_ *http.Request, ar *webhook.AuthorizeRequest) (*webhook.AuthorizeResponse, bool, error) {
			a.mu.Lock()
			defer a.mu.Unlock()

			a.requests = append(a.requests, *ar)
			res, allowed := a.decide(ar)
			return res, allowed, nil
		}).ServeHTTP(w, req)
	}))
	t.Cleanup(a.Close)
	return a
}

// Return every request the authorizer was asked, in order
func (a *authorizerApp) received() []webhook.AuthorizeRequest {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([]webhook.AuthorizeRequest(nil), a.requests...)
}
