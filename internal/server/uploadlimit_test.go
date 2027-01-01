//go:build unit

package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/italypaleale/provino/internal/auth"
	"github.com/italypaleale/provino/internal/config"
)

func TestUploadLimiter(t *testing.T) {
	t.Run("refuses a request that didn't go through authentication", func(t *testing.T) {
		handler := newUploadLimiter(1).Middleware(1)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("a request without a caller reached the handler")
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/public/ingest", nil))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("holds all callers together to the limit", func(t *testing.T) {
		l := newUploadLimiter(3)
		assert.True(t, l.acquire("user-1", 2))
		assert.True(t, l.acquire("user-2", 2))
		assert.True(t, l.acquire("user-3", 2))
		assert.False(t, l.acquire("user-4", 2))

		l.release("user-2")
		assert.True(t, l.acquire("user-4", 2))
	})

	// One user with many slow uploads must leave room for the others
	t.Run("holds each caller to its own limit", func(t *testing.T) {
		l := newUploadLimiter(4)
		assert.True(t, l.acquire("user-1", 2))
		assert.True(t, l.acquire("user-1", 2))
		assert.False(t, l.acquire("user-1", 2))
		assert.True(t, l.acquire("user-2", 2))

		l.release("user-1")
		assert.True(t, l.acquire("user-1", 2))
	})

	t.Run("forgets callers with no uploads left", func(t *testing.T) {
		l := newUploadLimiter(2)
		require.True(t, l.acquire("user-1", 2))
		require.True(t, l.acquire("user-1", 2))
		l.release("user-1")
		l.release("user-1")
		assert.Empty(t, l.callers)
		assert.Zero(t, l.total)
	})

	t.Run("makes room again after a handler panics", func(t *testing.T) {
		l := newUploadLimiter(1)
		handler := l.Middleware(1)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic("test")
		}))
		req := httptest.NewRequestWithContext(auth.WithPrincipal(t.Context(), auth.Principal{Subject: "user-1"}), http.MethodPost, "/v1/public/ingest", nil)
		assert.Panics(t, func() { handler.ServeHTTP(httptest.NewRecorder(), req) })
		assert.Zero(t, l.total)
	})
}

// Browser and backend uploads fill the same disk, so they share one limit
func TestConcurrentUploadsAreLimited(t *testing.T) {
	ts := newTestServer(t, testServerOptions{configure: func(c *config.Config) {
		c.Images.MaxConcurrentUploads = 1
	}})
	metadata := map[string]any{"namespace": "default"}

	// Start an upload and leave it waiting for the rest of its body
	// The first write returns only once the handler has read it, so the upload is in progress from then on
	full, contentType := uploadBody(t, nil, pngImage(t, 10, 10))
	body, send := io.Pipe()
	slow := newRequest(t, http.MethodPost, "/v1/public/ingest", browserKey, body, contentType)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- ts.do(t, slow)
	}()
	_, err := send.Write(full.Next(10))
	require.NoError(t, err)

	// Neither route has room for another one
	other, otherType := uploadBody(t, nil, pngImage(t, 10, 10))
	rec := ts.do(t, newRequest(t, http.MethodPost, "/v1/public/ingest", browser2Key, other, otherType))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "too_many_uploads", errorCode(t, rec))
	assert.Equal(t, "5", rec.Header().Get("Retry-After"))

	other, otherType = uploadBody(t, metadata, pngImage(t, 10, 10))
	rec = ts.do(t, newRequest(t, http.MethodPost, "/v1/client/upload", serverKey, other, otherType))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	// The refused browser upload didn't use up any of its caller's rate limit
	assert.Len(t, ts.limiter.keys, 1)

	// Once the first one finishes, there's room again
	_, err = io.Copy(send, full)
	require.NoError(t, err)
	err = send.Close()
	require.NoError(t, err)
	rec = <-done
	assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	other, otherType = uploadBody(t, metadata, pngImage(t, 10, 10))
	rec = ts.do(t, newRequest(t, http.MethodPost, "/v1/client/upload", serverKey, other, otherType))
	assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
}
