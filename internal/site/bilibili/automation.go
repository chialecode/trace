package bilibili

import (
	"context"

	"github.com/chialecode/trace/internal/site"
)

// WithAutomaticRequests marks scheduled checks, renewal, and auto-cache work.
// Manual calls omit it and retain their explicit user-triggered behavior.
func WithAutomaticRequests(ctx context.Context, source string) context.Context {
	return site.WithAutomaticRequests(ctx, source)
}

func AutomaticRequestSource(ctx context.Context) string {
	return site.AutomaticRequestSource(ctx)
}

func (c *Client) SetAutomaticRequestHandlers(guard func() error, stopped func(string)) {
	c.automationMu.Lock()
	c.automaticGuard, c.automaticStopped = guard, stopped
	c.automaticSourceGuard, c.automaticSourceStopped = nil, nil
	c.automationMu.Unlock()
}

// SetAutomaticRequestHandlersFor wires source-aware automatic request guard and
// circuit-breaker callbacks so callers can distinguish live polling ("live") from
// scheduled checks and background cache queues (DEC-060 ⑤).
func (c *Client) SetAutomaticRequestHandlersFor(guard func(source string) error, stopped func(source, kind string)) {
	c.automationMu.Lock()
	c.automaticSourceGuard, c.automaticSourceStopped = guard, stopped
	c.automaticGuard, c.automaticStopped = nil, nil
	c.automationMu.Unlock()
}

func (c *Client) ReportAutomaticError(ctx context.Context, err error) {
	source := site.AutomaticRequestSource(ctx)
	if source == "" || source == "subscription" {
		return
	}
	kind := KindOf(err)
	if kind != ErrKindRiskControl && kind != ErrKindRateLimited {
		return
	}
	c.automationMu.RLock()
	sourceStopped := c.automaticSourceStopped
	stopped := c.automaticStopped
	c.automationMu.RUnlock()
	if sourceStopped != nil {
		sourceStopped(source, kind)
		return
	}
	if stopped != nil {
		stopped(kind)
	}
}

func (c *Client) allowAutomaticRequest(ctx context.Context) error {
	source := site.AutomaticRequestSource(ctx)
	if source == "" {
		return nil
	}
	c.automationMu.RLock()
	sourceGuard := c.automaticSourceGuard
	guard := c.automaticGuard
	c.automationMu.RUnlock()
	if sourceGuard != nil {
		return sourceGuard(source)
	}
	if guard != nil {
		return guard()
	}
	return nil
}
