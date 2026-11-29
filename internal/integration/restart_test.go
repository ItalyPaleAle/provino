//go:build unit

package integration

import (
	"bytes"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/italypaleale/provino/client"
	"github.com/italypaleale/provino/imagekeys"
	"github.com/italypaleale/provino/manifest"
	"github.com/italypaleale/provino/variant"
	"github.com/italypaleale/provino/webhook"
)

// An event whose delivery was still being retried when the service stopped is delivered by the service that starts next, as the same message
// The webhook-id is what receivers deduplicate on, so it has to survive the restart too
func TestAnUndeliveredEventSurvivesARestart(t *testing.T) {
	rcv := newHMACReceiver(t)
	rcv.rejecting.Store(true)
	s := newStack(t, stackOptions{configure: withHMACEndpoint(rcv.URL)})
	c := s.client(t)

	accepted, err := c.Upload(t.Context(), client.UploadMetadata{
		Namespace: testNamespace,
		Variants:  []variant.Spec{webp(200, 200)},
		Notify:    &webhook.Notify{},
	}, bytes.NewReader(testPNG(t, 800, 600)))
	require.NoError(t, err)

	// The first attempt failing means the variants and the manifest are stored, and only the delivery of the event is left
	// The notify step is the job's last, and the job stays running while it retries, so the service stops in the middle of the job
	require.Eventually(t, func() bool {
		return rcv.attempts.Load() > 0
	}, waitTimeout, 10*time.Millisecond, "the event was never attempted")
	m := s.manifest(t, testNamespace, accepted.ImageID)
	require.Equal(t, manifest.StatusCompleted, m.Status)
	s.restart(t)
	rcv.rejecting.Store(false)

	d := rcv.next(t)
	assert.Equal(t, accepted.JobID+".image.optimized", d.ID)
	assert.Equal(t, webhook.EventImageOptimized, d.Event.Type)
	assert.Equal(t, accepted.JobID, d.Event.Data.JobID)
	require.NotNil(t, d.Event.Data.Manifest)
	assert.Equal(t, m.Variants, d.Event.Data.Manifest.Variants)

	// The journal is in the database, so the new service finishes the job the old one started
	status := s.waitForJob(t, accepted.ImageID, accepted.JobID)
	assert.Equal(t, client.JobCompleted, status.Status, status.Error)
	assert.Equal(t, 1, status.Completed)

	rcv.requireNoMore(t, time.Second)
}

// A job the service was in the middle of when it stopped is finished by the service that starts next
// Encoding retried on another host overwrites the key prepare journaled, so the stores end up exactly as if the job had never been interrupted
func TestAnInterruptedJobFinishesAfterARestart(t *testing.T) {
	rcv := newHMACReceiver(t)
	s := newStack(t, stackOptions{configure: withHMACEndpoint(rcv.URL)})
	c := s.client(t)

	// Enough variants of a large enough image that the job is still running when the service stops
	variants := []variant.Spec{webp(1800, 1800), webp(1400, 1400), webp(1000, 1000), webp(600, 600), webp(300, 300)}
	for i := range variants {
		variants[i].Effort = new(6)
	}
	accepted, err := c.Upload(t.Context(), client.UploadMetadata{
		Namespace: testNamespace,
		Variants:  variants,
		Notify:    &webhook.Notify{},
	}, bytes.NewReader(testPNG(t, 2400, 2400)))
	require.NoError(t, err)

	// Stop as soon as the first variant is done, which is the middle of the job
	require.Eventually(t, func() bool {
		status, err := c.Job(t.Context(), testNamespace, accepted.ImageID, accepted.JobID)
		return err == nil && (status.Completed > 0 || status.Status != client.JobRunning)
	}, waitTimeout, 10*time.Millisecond)
	interrupted, err := c.Job(t.Context(), testNamespace, accepted.ImageID, accepted.JobID)
	require.NoError(t, err)
	s.restart(t)
	if interrupted.Status != client.JobRunning || interrupted.Completed == interrupted.Total {
		t.Logf("the job got to %d of %d variants before the service stopped, so the restart may not have interrupted it", interrupted.Completed, interrupted.Total)
	}

	status := s.waitForJob(t, accepted.ImageID, accepted.JobID)
	require.Equal(t, client.JobCompleted, status.Status, status.Error)
	assert.Equal(t, len(variants), status.Completed)

	d := rcv.next(t)
	assert.Equal(t, accepted.JobID, d.Event.Data.JobID)
	rcv.requireNoMore(t, time.Second)

	m := s.manifest(t, testNamespace, accepted.ImageID)
	assert.Equal(t, manifest.StatusCompleted, m.Status)
	require.Len(t, m.Variants, len(variants))
	for _, entry := range m.Variants {
		assertStoredVariant(t, s, entry)
	}

	// The variants store holds the manifest and the files it lists, and nothing that an interrupted attempt left behind
	imageID, err := uuid.Parse(accepted.ImageID)
	require.NoError(t, err)
	assert.Equal(t, imagekeys.ManifestKey(testNamespace, imageID), d.Event.Data.ManifestKey)
	assert.Equal(t, len(m.Variants)+1, s.countFiles(t, "variants"), "the store holds files the manifest doesn't list")
}
