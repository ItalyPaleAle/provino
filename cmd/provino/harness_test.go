//go:build unit

package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// When this variable is set, the test binary runs provino's main instead of the tests, which is how the tests start the service as a process of its own
const envRunMain = "PROVINO_TEST_RUN_MAIN"

// How long a test waits for the process to become ready, finish a job, or exit
const waitTimeout = 60 * time.Second

func TestMain(m *testing.M) {
	// Running the test binary as provino, rather than building it with "go build", keeps the tests independent of the toolchain being on the PATH and of the module cache
	if os.Getenv(envRunMain) == "1" {
		main()
		os.Exit(0)
	}

	os.Exit(m.Run())
}

// process is provino running as a separate process, in a working folder of its own
type process struct {
	cmd    *exec.Cmd
	output *syncBuffer
	exited chan struct{}
	// Set once exited is closed
	exitCode int
}

// Start provino with the configuration file in dir, which is also its working folder, so the relative paths of the README resolve inside it
func startProvino(t *testing.T, dir string) *process {
	t.Helper()

	// The process can't run under the race detector, for the same reason the workflow tests skip it: the Francis peer server races with itself while shutting down
	if raceDetectorEnabled {
		t.Skip("skipped under the race detector: the francis peer server races with itself while shutting down")
	}

	cmd := provinoCommand(t, dir)
	p := &process{cmd: cmd, output: &syncBuffer{}, exited: make(chan struct{})}
	cmd.Stdout = p.output
	cmd.Stderr = p.output

	err := cmd.Start()
	require.NoError(t, err)
	go func() {
		err := cmd.Wait()
		p.exitCode = cmd.ProcessState.ExitCode()
		if err != nil && p.exitCode == -1 {
			p.exitCode = -int(cmd.ProcessState.Sys().(syscall.WaitStatus).Signal()) //nolint:forcetypeassert // Always a WaitStatus on Unix
		}
		close(p.exited)
	}()

	t.Cleanup(func() {
		select {
		case <-p.exited:
		default:
			_ = cmd.Process.Kill()
			<-p.exited
		}
		if t.Failed() {
			t.Logf("provino's output:\n%s", p.output.String())
		}
	})

	return p
}

// Run provino with arguments that make it exit by itself, in the working folder dir, and return its exit code and output
func runProvino(t *testing.T, dir string, args ...string) (int, string) {
	t.Helper()

	cmd := provinoCommand(t, dir, args...)
	output, err := cmd.CombinedOutput()
	_, isExitError := errors.AsType[*exec.ExitError](err)
	if !isExitError {
		require.NoError(t, err)
	}
	return cmd.ProcessState.ExitCode(), string(output)
}

// Prepare a command that runs provino in the working folder dir
func provinoCommand(t *testing.T, dir string, args ...string) *exec.Cmd {
	t.Helper()

	exe, err := os.Executable()
	require.NoError(t, err)

	// The source cache defaults to a folder in the system temporary directory, which would be shared with every other process of the machine
	tmp := filepath.Join(dir, "tmp")
	err = os.MkdirAll(tmp, 0o750)
	require.NoError(t, err)

	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), exe, args...) //nolint:gosec // The test binary runs itself
	cmd.Dir = dir
	cmd.Env = append(filteredEnv(), envRunMain+"=1", "TMPDIR="+tmp, "HOME="+dir)
	return cmd
}

// The environment of this process, without the variables that would point provino at a configuration other than the test's
func filteredEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PROVINO_") || strings.HasPrefix(kv, "OTEL_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// Wait until /readyz answers 204, failing the test if the process exits first
func (p *process) waitReady(t *testing.T, baseURL string) {
	t.Helper()

	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-p.exited:
			t.Fatalf("provino exited with code %d before it was ready", p.exitCode)
		default:
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/readyz", nil)
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusNoContent {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("timed out waiting for provino to be ready")
}

// Wait until the process has written text to its output, failing the test if the process exits first
func (p *process) waitOutput(t *testing.T, text string) {
	t.Helper()

	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if strings.Contains(p.output.String(), text) {
			return
		}

		select {
		case <-p.exited:
			t.Fatalf("provino exited with code %d before writing %q", p.exitCode, text)
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for provino to write %q", text)
}

// Send a signal to the process
func (p *process) signal(t *testing.T, sig os.Signal) {
	t.Helper()

	err := p.cmd.Process.Signal(sig)
	require.NoError(t, err)
}

// Wait for the process to exit and return its exit code, or the negated signal that killed it
func (p *process) wait(t *testing.T) int {
	t.Helper()

	select {
	case <-p.exited:
		return p.exitCode
	case <-time.After(waitTimeout):
		t.Fatal("timed out waiting for provino to exit")
		return 0
	}
}

// Write provino's configuration file into dir, as YAML
func writeConfig(t *testing.T, dir string, cfg map[string]any) {
	t.Helper()

	data, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o600)
	require.NoError(t, err)
}

// Return the map under key in m, creating it when it isn't there
func section(m map[string]any, key string) map[string]any {
	s, ok := m[key].(map[string]any)
	if !ok {
		s = map[string]any{}
		m[key] = s
	}
	return s
}

// Point the service's listeners at free ports on the loopback interface, since the defaults are fixed ports that another test or process may hold
// It returns the base URL of the API
func useFreePorts(t *testing.T, cfg map[string]any) string {
	t.Helper()

	port := freePort(t)
	server := section(cfg, "server")
	server["bind"] = "127.0.0.1"
	server["port"] = port
	baseURL := "http://127.0.0.1:" + strconv.Itoa(port)
	server["publicUrl"] = baseURL
	section(cfg, "actors")["address"] = net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
	return baseURL
}

// Pick a port that is free right now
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

// Encode a JPEG of the given size with a gradient, with the standard library rather than libvips
func testJPEG(t *testing.T, width int, height int) []byte {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.Set(x, y, color.RGBA{R: uint8(x * 255 / width), G: uint8(y * 255 / height), B: 96, A: 255}) //nolint:gosec // Both values are below 256
		}
	}

	var buf bytes.Buffer
	err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
	require.NoError(t, err)
	return buf.Bytes()
}

// Send a request and read the whole response
func call(t *testing.T, method string, url string, token string, contentType string, body io.Reader) (int, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, url, body)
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
	return res.StatusCode, data
}

// syncBuffer collects a process's output, which its two pipes write to from goroutines of their own
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p) //nolint:wrapcheck
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
