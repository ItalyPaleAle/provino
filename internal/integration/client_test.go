//go:build unit

package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"
	"uuid"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/italypaleale/provino/client"
	"github.com/italypaleale/provino/imagekeys"
	"github.com/italypaleale/provino/internal/config"
	"github.com/italypaleale/provino/internal/sniff"
	"github.com/italypaleale/provino/manifest"
	"github.com/italypaleale/provino/variant"
	"github.com/italypaleale/provino/webhook"
)

// Configure an HMAC webhook endpoint named "app" as the default endpoint
func withHMACEndpoint(url string) func(c *config.Config) {
	return func(c *config.Config) {
		c.Notify.Endpoints = map[string]config.ConfigNotifyEndpoint{"app": {
			URL:     url,
			Timeout: 5 * time.Second,
			Auth:    config.ConfigOutboundAuth{Type: config.OutboundAuthHMAC, HMAC: config.ConfigOutboundHMAC{Secrets: []string{testWebhookSecret}}},
		}}
		c.Notify.DefaultEndpoint = "app"
	}
}

func webp(width int, height int) variant.Spec {
	return variant.Spec{Format: variant.FormatWebP, Quality: 80, Effort: new(4), Size: variant.Resolution{Width: width, Height: height}, Fit: variant.FitContain}
}

// Check that a manifest entry names a stored file in the format and at the size the entry records
// The file is decoded independently of the encoder, so an entry that disagrees with its file fails here
func assertStoredVariant(t *testing.T, s *stack, entry manifest.Variant) {
	t.Helper()

	content, err := s.store.ReadVariant(t.Context(), entry.Key)
	require.NoError(t, err, "the variant %s isn't stored", entry.Key)
	assert.Equal(t, entry.Size, int64(len(content)), "the size of %s", entry.Key)

	format, _, ok := sniff.Detect(content)
	require.True(t, ok, "the variant %s isn't an image", entry.Key)
	want := string(entry.Format)
	if entry.Format == variant.FormatJPEG {
		want = "jpg"
	}
	assert.Equal(t, want, format, "the format of %s", entry.Key)

	img, err := vips.NewImageFromBuffer(content)
	require.NoError(t, err)
	defer img.Close()
	assert.Equal(t, entry.Width, img.Width(), "the width of %s", entry.Key)
	assert.Equal(t, entry.Height, img.Height(), "the height of %s", entry.Key)
}

// A backend uploads through the client package and follows its job to the webhook, which is the path most integrations take
func TestClientUploadGeneratesTheVariantsAndNotifies(t *testing.T) {
	rcv := newHMACReceiver(t)
	s := newStack(t, stackOptions{configure: withHMACEndpoint(rcv.URL)})
	c := s.client(t)

	original := testPNG(t, 1600, 1200)
	variants := []variant.Spec{
		webp(400, 400),
		{Format: variant.FormatAVIF, Quality: 40, Effort: new(4), Size: variant.Resolution{Width: 200, Height: 200}, Fit: variant.FitCover},
		{Format: variant.FormatJPEG, Quality: 85, Size: variant.Resolution{Width: 800}},
	}
	accepted, err := c.Upload(t.Context(), client.UploadMetadata{
		Namespace: testNamespace,
		Variants:  variants,
		Notify:    &webhook.Notify{Context: json.RawMessage(`{"post":42}`)},
	}, bytes.NewReader(original))
	require.NoError(t, err)

	// The answer names the keys the application can read the objects from, in the documented layout
	imageID, err := uuid.Parse(accepted.ImageID)
	require.NoError(t, err)
	assert.Equal(t, client.JobRunning, accepted.Status)
	assert.Equal(t, testNamespace, accepted.Namespace)
	assert.Equal(t, imagekeys.OriginalKey(testNamespace, imageID, "png"), accepted.SourceKey)
	assert.Equal(t, imagekeys.ManifestKey(testNamespace, imageID), accepted.ManifestKey)

	status := s.waitForJob(t, accepted.ImageID, accepted.JobID)
	assert.Equal(t, client.JobCompleted, status.Status, status.Error)
	assert.Equal(t, accepted.JobID, status.JobID)
	assert.Equal(t, len(variants), status.Total)
	assert.Equal(t, len(variants), status.Completed)
	for _, ts := range []time.Time{status.RequestedAt, status.StartedAt, status.CompletedAt} {
		assert.Equal(t, time.UTC, ts.Location(), "the job reports %s outside UTC", ts)
	}

	// The event went to the default endpoint, signed, with the context the backend attached
	d := rcv.next(t)
	assert.Equal(t, accepted.JobID+".image.optimized", d.ID)
	assert.Equal(t, webhook.EventImageOptimized, d.Event.Type)
	assert.Equal(t, accepted.JobID, d.Event.Data.JobID)
	assert.Equal(t, accepted.ManifestKey, d.Event.Data.ManifestKey)
	assert.JSONEq(t, `{"post":42}`, string(d.Event.Data.Context))

	// The manifest in the store is the one the event carries, and every variant it lists is a real file
	m := s.manifest(t, testNamespace, accepted.ImageID)
	assert.Equal(t, manifest.StatusCompleted, m.Status)
	assert.Equal(t, accepted.SourceKey, m.SourceKey)
	assert.Equal(t, int64(len(original)), m.SourceSize)
	assert.Equal(t, 1600, m.SourceWidth)
	assert.Equal(t, 1200, m.SourceHeight)
	require.NotNil(t, d.Event.Data.Manifest)
	assert.Equal(t, m.Variants, d.Event.Data.Manifest.Variants)
	require.Len(t, m.Variants, len(variants))
	for _, entry := range m.Variants {
		assert.True(t, imagekeys.OwnsKey(testNamespace, imageID, entry.Key), "the key %s is outside the image", entry.Key)
		assertStoredVariant(t, s, entry)
	}
	assert.Equal(t, [2]int{400, 300}, [2]int{m.Variants[0].Width, m.Variants[0].Height})
	assert.Equal(t, [2]int{200, 200}, [2]int{m.Variants[1].Width, m.Variants[1].Height})
	assert.Equal(t, [2]int{800, 600}, [2]int{m.Variants[2].Width, m.Variants[2].Height})

	// The original is stored byte for byte, since provino doesn't transcode it
	r, err := s.store.OpenOriginal(t.Context(), testNamespace, imageID, "png", true)
	require.NoError(t, err)
	stored, err := io.ReadAll(r)
	_ = r.Close()
	require.NoError(t, err)
	assert.Equal(t, original, stored)

	// The public route only reports a browser's own uploads, so a job started through the client API is not found there
	res := s.publicJob(t, browserKey, testNamespace, accepted.ImageID, accepted.JobID)
	assert.Equal(t, http.StatusNotFound, res.StatusCode)
	assert.Equal(t, "job_not_found", res.errorCode(t))

	rcv.requireNoMore(t, 500*time.Millisecond)
}

// Asking for a new set of variants reuses the files that still match, which is what makes sending the whole set cheap
func TestOptimizeReusesTheVariantsThatStillMatch(t *testing.T) {
	rcv := newHMACReceiver(t)
	s := newStack(t, stackOptions{configure: withHMACEndpoint(rcv.URL)})
	c := s.client(t)

	accepted, err := c.Upload(t.Context(), client.UploadMetadata{Namespace: testNamespace, Variants: []variant.Spec{webp(400, 400)}, Notify: &webhook.Notify{}}, bytes.NewReader(testPNG(t, 1200, 900)))
	require.NoError(t, err)
	s.waitForJob(t, accepted.ImageID, accepted.JobID)
	rcv.next(t)
	first := s.manifest(t, testNamespace, accepted.ImageID)
	require.Len(t, first.Variants, 1)

	// The image's actor is free once the job has stored its manifest, so the next job can start right away
	optimized, err := c.Optimize(t.Context(), client.OptimizeRequest{
		Namespace: testNamespace,
		ImageID:   accepted.ImageID,
		Variants:  []variant.Spec{webp(400, 400), webp(100, 100)},
		Notify:    &webhook.Notify{},
	})
	require.NoError(t, err)
	assert.NotEqual(t, accepted.JobID, optimized.JobID)
	assert.Empty(t, optimized.SourceKey, "only an upload answers with the source key")

	status := s.waitForJob(t, accepted.ImageID, optimized.JobID)
	assert.Equal(t, client.JobCompleted, status.Status, status.Error)
	d := rcv.next(t)
	assert.Equal(t, optimized.JobID, d.Event.Data.JobID)

	second := s.manifest(t, testNamespace, accepted.ImageID)
	assert.Equal(t, optimized.JobID, second.JobID)
	require.Len(t, second.Variants, 2)
	assert.Equal(t, first.Variants[0], second.Variants[0], "the variant that still matched was encoded again")
	assert.NotEqual(t, first.Variants[0].Key, second.Variants[1].Key)
	for _, entry := range second.Variants {
		assertStoredVariant(t, s, entry)
	}
}

// A job for an image whose original isn't stored fails, undoes what it did, and says why in the status and the event
func TestOptimizeAMissingImageFails(t *testing.T) {
	rcv := newHMACReceiver(t)
	s := newStack(t, stackOptions{configure: withHMACEndpoint(rcv.URL)})
	c := s.client(t)

	imageID := uuid.NewV4().String()
	accepted, err := c.Optimize(t.Context(), client.OptimizeRequest{
		Namespace:    testNamespace,
		ImageID:      imageID,
		Variants:     []variant.Spec{webp(100, 100)},
		SourceFormat: "png",
		Notify:       &webhook.Notify{},
	})
	require.NoError(t, err)

	status := s.waitForJob(t, imageID, accepted.JobID)
	assert.Equal(t, client.JobFailed, status.Status)
	assert.Contains(t, status.Error, "image_not_found", "the client package documents this prefix")

	d := rcv.next(t)
	assert.Equal(t, webhook.EventImageFailed, d.Event.Type)
	assert.Equal(t, accepted.JobID, d.Event.Data.JobID)
	assert.NotEmpty(t, d.Event.Data.Error)

	// Nothing is left in either store, not even a manifest
	assert.Zero(t, s.countFiles(t, "variants"), "the failed job left files in the variants store")
	assert.Zero(t, s.countFiles(t, "originals"))
}

// The status lookups are held to the real Francis rate limiter, through the same middleware as production
func TestStatusLookupsAreRateLimited(t *testing.T) {
	s := newStack(t, stackOptions{configure: func(c *config.Config) {
		c.RateLimit.Status.Rate = 1
		c.RateLimit.Status.Per = time.Hour
		c.RateLimit.Status.Burst = 2
	}})
	c := s.client(t)

	accepted, err := c.Upload(t.Context(), client.UploadMetadata{Namespace: testNamespace}, bytes.NewReader(testPNG(t, 64, 64)))
	require.NoError(t, err)

	// The burst is spent by the first two lookups, whatever they find
	for range 2 {
		_, err = c.Job(t.Context(), testNamespace, accepted.ImageID, accepted.JobID)
		require.NoError(t, err)
	}

	_, err = c.Job(t.Context(), testNamespace, accepted.ImageID, accepted.JobID)
	require.Error(t, err)
	assert.True(t, client.IsCode(err, "rate_limited"), "unexpected error: %v", err)

	// The budget belongs to the caller, so another caller with a budget of its own isn't held back by it
	res := s.publicJob(t, browserKey, testNamespace, accepted.ImageID, accepted.JobID)
	assert.Equal(t, http.StatusNotFound, res.StatusCode, "a browser was throttled by the backend's lookups")
}
