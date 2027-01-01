//go:build unit

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Run the health check in this process and return its exit code and what it printed
func healthcheck(t *testing.T, args ...string) (int, string) {
	t.Helper()

	var stderr bytes.Buffer
	code := runHealthcheck(t.Context(), args, &stderr)
	return code, stderr.String()
}

func TestRunHealthcheck(t *testing.T) {
	// A server that answers, but isn't ready to run jobs
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusNoContent)
		case "/readyz":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	t.Run("succeeds without printing anything", func(t *testing.T) {
		code, output := healthcheck(t, "-url", srv.URL)
		assert.Equal(t, 0, code)
		assert.Empty(t, output)
	})

	t.Run("ready checks /readyz", func(t *testing.T) {
		code, output := healthcheck(t, "-url", srv.URL+"/", "-ready")
		assert.Equal(t, 1, code)
		assert.Contains(t, output, "/readyz answered with status 503")
	})

	t.Run("fails when nothing listens", func(t *testing.T) {
		closed := httptest.NewServer(handler)
		closed.Close()

		code, output := healthcheck(t, "-url", closed.URL)
		assert.Equal(t, 1, code)
		assert.Contains(t, output, "Health check failed")
	})

	t.Run("fails when the server doesn't answer in time", func(t *testing.T) {
		release := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			<-release
		}))
		t.Cleanup(slow.Close)
		t.Cleanup(func() { close(release) })

		code, output := healthcheck(t, "-url", slow.URL, "-timeout", "50ms")
		assert.Equal(t, 1, code)
		assert.Contains(t, output, "deadline exceeded")
	})

	t.Run("doesn't follow redirects", func(t *testing.T) {
		redirect := httptest.NewServer(http.RedirectHandler(srv.URL+"/healthz", http.StatusFound))
		t.Cleanup(redirect.Close)

		code, output := healthcheck(t, "-url", redirect.URL)
		assert.Equal(t, 1, code)
		assert.Contains(t, output, "status 302")
	})

	t.Run("verifies the certificate unless told otherwise", func(t *testing.T) {
		secure := httptest.NewTLSServer(handler)
		t.Cleanup(secure.Close)

		code, output := healthcheck(t, "-url", secure.URL)
		assert.Equal(t, 1, code)
		assert.Contains(t, output, "certificate")

		code, _ = healthcheck(t, "-url", secure.URL, "-insecure-skip-verify")
		assert.Equal(t, 0, code)
	})

	t.Run("refuses arguments it doesn't know", func(t *testing.T) {
		code, output := healthcheck(t, srv.URL)
		assert.Equal(t, 1, code)
		assert.Contains(t, output, "unexpected argument")

		code, _ = healthcheck(t, "-unknown")
		assert.Equal(t, 1, code)
	})
}

func TestLocalServerURL(t *testing.T) {
	tests := map[string]struct {
		server string
		files  []string
		want   string
	}{
		"the defaults":              {server: "{}", want: "http://127.0.0.1:3000"},
		"another port":              {server: "{ port: 8080 }", want: "http://127.0.0.1:8080"},
		"all IPv6 interfaces":       {server: "{ bind: '::' }", want: "http://127.0.0.1:3000"},
		"one address":               {server: "{ bind: 10.0.0.5 }", want: "http://10.0.0.5:3000"},
		"one IPv6 address":          {server: "{ bind: '::1' }", want: "http://[::1]:3000"},
		"TLS from the options":      {server: "{ tls: { certPEM: cert, keyPEM: key } }", want: "https://127.0.0.1:3000"},
		"TLS from the config's dir": {server: "{}", files: []string{"tls-cert.pem", "tls-key.pem"}, want: "https://127.0.0.1:3000"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			err := os.WriteFile(path, []byte("server: "+tc.server+"\n"), 0o600)
			require.NoError(t, err)
			for _, file := range tc.files {
				err = os.WriteFile(filepath.Join(dir, file), []byte("pem"), 0o600)
				require.NoError(t, err)
			}
			t.Setenv("PROVINO_CONFIG", path)

			got, err := localServerURL()
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("fails without a configuration file", func(t *testing.T) {
		t.Setenv("PROVINO_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))

		code, output := healthcheck(t)
		assert.Equal(t, 1, code)
		assert.Contains(t, output, "failed to load the configuration")
	})
}

// The image's HEALTHCHECK runs `provino healthcheck` next to the service, with the same configuration and nothing else to tell it where the service is
func TestHealthcheckCommand(t *testing.T) {
	tests := map[string]bool{
		"over HTTP": false,
		"over TLS":  true,
	}
	for name, useTLS := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := map[string]any{
				"auth": map[string]any{"apiKeys": []any{map[string]any{"id": "test", "key": testAPIKey, "scopes": []any{"server"}}}},
			}
			useFreePorts(t, cfg)
			writeConfig(t, dir, cfg)
			if useTLS {
				writeCertificate(t, dir)
			}

			p := startProvino(t, dir)
			require.Eventually(t, func() bool {
				code, _ := runProvino(t, dir, "healthcheck", "-ready")
				return code == 0
			}, waitTimeout, 100*time.Millisecond, "the service never became ready")

			code, output := runProvino(t, dir, "healthcheck")
			assert.Equal(t, 0, code, output)

			p.signal(t, syscall.SIGTERM)
			assert.Equal(t, 0, p.wait(t))
			code, output = runProvino(t, dir, "healthcheck")
			assert.Equal(t, 1, code)
			assert.Contains(t, output, "Health check failed")
		})
	}
}

// Without this, a health check with a typo in it would start another instance of the service every time it runs
func TestUnknownArgumentDoesNotStartTheService(t *testing.T) {
	code, output := runProvino(t, t.TempDir(), "healthchek")
	assert.Equal(t, 1, code)
	assert.Contains(t, output, `unexpected argument "healthchek"`)
}

// Write a self-signed certificate next to the configuration, where provino looks for one
// It's for the service's public name, so it doesn't match the local address that the health check connects to
func writeCertificate(t *testing.T, dir string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "images.example.com"},
		DNSNames:     []string{"images.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(dir, "tls-cert.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "tls-key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)
	require.NoError(t, err)
}
