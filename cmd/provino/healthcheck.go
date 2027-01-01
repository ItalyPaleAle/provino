package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/italypaleale/provino/internal/config"
)

// It's shorter than the timeout of the image's HEALTHCHECK, so a request that hangs is reported as a failed check rather than killed
const defaultHealthcheckTimeout = 3 * time.Second

// Request a health endpoint of a running provino and return the exit code that reports the outcome, which is 0 only if the service answered with a success status
// It's the health check of the container image, which has no shell and no HTTP client to run one with
func runHealthcheck(ctx context.Context, args []string, stderr io.Writer) int {
	var (
		baseURL            string
		ready              bool
		insecureSkipVerify bool
		timeout            time.Duration
	)
	fs := flag.NewFlagSet("provino healthcheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&baseURL, "url", "", "URL of the server to check, such as http://provino:3000; defaults to this machine, as the configuration file says the server listens")
	fs.BoolVar(&ready, "ready", false, "Check that the server can run jobs (/readyz), and not only that it answers (/healthz)")
	fs.BoolVar(&insecureSkipVerify, "insecure-skip-verify", false, "Accept any TLS certificate from the server set with -url")
	fs.DurationVar(&timeout, "timeout", defaultHealthcheckTimeout, "How long to wait for an answer")
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		// The flag package has already printed the error
		return 1
	}

	path := "/healthz"
	if ready {
		path = "/readyz"
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch {
	case fs.NArg() > 0:
		// Without this, a URL passed without its flag would be ignored, and the check would report on the local server instead
		err = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case baseURL != "":
		err = checkHealth(ctx, strings.TrimRight(baseURL, "/")+path, insecureSkipVerify)
	default:
		err = checkLocalHealth(ctx, path)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Health check failed: %v\n", err)
		return 1
	}

	return 0
}

// Check the server on this machine, which the configuration says how to reach, so the check needs no changes when the port does or when TLS is turned on
func checkLocalHealth(ctx context.Context, path string) error {
	baseURL, err := localServerURL()
	if err != nil {
		return err
	}

	// The certificate is for the server's public name rather than for the local address, and the request carries nothing secret
	return checkHealth(ctx, baseURL+path, true)
}

// Return the URL that reaches the server from the machine it runs on, from the same configuration file the server loads
func localServerURL() (string, error) {
	cfg := config.GetDefaultConfig()
	err := loadConfig(cfg)
	if err != nil {
		return "", err
	}

	tlsEnabled, err := cfg.TLSEnabled()
	if err != nil {
		return "", fmt.Errorf("invalid TLS configuration: %w", err)
	}
	scheme := "http"
	if tlsEnabled {
		scheme = "https"
	}

	// A server that listens on all interfaces is reached over loopback, and any other address is the only one it answers on
	host := cfg.Server.Bind
	addr, err := netip.ParseAddr(host)
	if host == "" || (err == nil && addr.IsUnspecified()) {
		host = "127.0.0.1"
	}

	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(cfg.Server.Port)), nil
}

// Request a health endpoint and return an error unless it answers with a success status
func checkHealth(ctx context.Context, endpoint string, insecureSkipVerify bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}

	client := &http.Client{
		// No proxy is set, so the answer always comes from the server itself, even when the service uses a proxy for its own requests
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: insecureSkipVerify, //nolint:gosec // Only for the local server, or when asked for with a flag
			},
		},
		// The health endpoints never redirect, so a redirect means that something else answered
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()

	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("no answer from the server: %w", err)
	}
	defer res.Body.Close() //nolint:errcheck

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("%s answered with status %d", endpoint, res.StatusCode)
	}

	return nil
}
