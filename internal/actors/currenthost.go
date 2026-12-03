//nolint:wrapcheck // The forwarder returns Francis' errors as they are, because callers match them with errors.Is and wrapping would only add noise to every message
package actors

import (
	"context"
	"io"
	"sync/atomic"

	"github.com/italypaleale/francis/actor"
	"github.com/italypaleale/francis/host"
)

// currentHost is the actor.Host behind the service that the API, the jobs, and the rate limiters use, and it forwards every call to the Francis host that is current
// A Francis host that failed to register can't run again, so Host.Run replaces it while it waits for a stale registration to expire, and everything built on this one keeps working across the replacement
type currentHost struct {
	h atomic.Pointer[host.Host]
}

var _ actor.Host = (*currentHost)(nil)

// Return the Francis host that calls are forwarded to
func (c *currentHost) get() host.Host {
	return *c.h.Load()
}

// Forward every later call to h
func (c *currentHost) set(h host.Host) {
	c.h.Store(&h)
}

func (c *currentHost) Invoke(ctx context.Context, actorType string, actorID string, method string, data any, opts ...actor.InvokeOption) (actor.Envelope, error) {
	return c.get().Invoke(ctx, actorType, actorID, method, data, opts...)
}

func (c *currentHost) InvokeStream(ctx context.Context, actorType string, actorID string, method string, reqContentType string, body io.Reader, opts ...actor.InvokeOption) (string, io.ReadCloser, error) {
	return c.get().InvokeStream(ctx, actorType, actorID, method, reqContentType, body, opts...)
}

func (c *currentHost) Peek(ctx context.Context, actorType string, actorID string, method string, data any, opts ...actor.InvokeOption) (actor.Envelope, error) {
	return c.get().Peek(ctx, actorType, actorID, method, data, opts...)
}

func (c *currentHost) PeekStream(ctx context.Context, actorType string, actorID string, method string, reqContentType string, body io.Reader, opts ...actor.InvokeOption) (string, io.ReadCloser, error) {
	return c.get().PeekStream(ctx, actorType, actorID, method, reqContentType, body, opts...)
}

func (c *currentHost) HaltAll() error {
	return c.get().HaltAll()
}

func (c *currentHost) Halt(actorType string, actorID string) error {
	return c.get().Halt(actorType, actorID)
}

func (c *currentHost) HaltDeferred(actorType string, actorID string) {
	c.get().HaltDeferred(actorType, actorID)
}

func (c *currentHost) GetAlarm(ctx context.Context, actorType string, actorID string, name string) (actor.AlarmProperties, error) {
	return c.get().GetAlarm(ctx, actorType, actorID, name)
}

func (c *currentHost) SetAlarm(ctx context.Context, actorType string, actorID string, name string, properties actor.AlarmProperties) error {
	return c.get().SetAlarm(ctx, actorType, actorID, name, properties)
}

func (c *currentHost) DeleteAlarm(ctx context.Context, actorType string, actorID string, name string) error {
	return c.get().DeleteAlarm(ctx, actorType, actorID, name)
}

func (c *currentHost) Dispatch(ctx context.Context, actorType string, actorID string, method string, data any, properties actor.JobProperties) (string, bool, error) {
	return c.get().Dispatch(ctx, actorType, actorID, method, data, properties)
}

func (c *currentHost) GetJob(ctx context.Context, jobID string) (actor.JobInfo, error) {
	return c.get().GetJob(ctx, jobID)
}

func (c *currentHost) ListJobs(ctx context.Context, actorType string, actorID string) ([]actor.JobInfo, error) {
	return c.get().ListJobs(ctx, actorType, actorID)
}

func (c *currentHost) DeleteJob(ctx context.Context, actorType string, actorID string, jobID string, opts ...actor.DeleteJobOption) error {
	return c.get().DeleteJob(ctx, actorType, actorID, jobID, opts...)
}

func (c *currentHost) RetryJob(ctx context.Context, jobID string) (string, error) {
	return c.get().RetryJob(ctx, jobID)
}

func (c *currentHost) SetState(ctx context.Context, actorType string, actorID string, state any, opts *actor.SetStateOpts) error {
	return c.get().SetState(ctx, actorType, actorID, state, opts)
}

func (c *currentHost) GetState(ctx context.Context, actorType string, actorID string, dest any) error {
	return c.get().GetState(ctx, actorType, actorID, dest)
}

func (c *currentHost) DeleteState(ctx context.Context, actorType string, actorID string) error {
	return c.get().DeleteState(ctx, actorType, actorID)
}

func (c *currentHost) ListStates(ctx context.Context, actorType string, opts *actor.ListStatesOpts) (actor.StateList, error) {
	return c.get().ListStates(ctx, actorType, opts)
}
