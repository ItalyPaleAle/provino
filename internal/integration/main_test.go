//go:build unit

package integration

import (
	"log/slog"
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	// Run the tests in a local zone other than UTC, so a time that crosses from one component to the next without being converted to UTC fails them, even on a machine set to UTC
	time.Local = time.FixedZone("UTC+05:30", 5*60*60+30*60) //nolint:gosmopolitan // Changing the local zone is the point, and nothing runs yet that could read it

	// The request log writes to the default logger, which would print a line for every poll of every job
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	os.Exit(m.Run())
}
