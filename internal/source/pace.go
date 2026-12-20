package source

import (
	"context"
	"fmt"
	"time"
)

// RequestPacer spaces the requests of one poll worker: no pause before the
// worker's first request, a pause of delay before every later one. Inside a
// board the client pauses; between two boards the poller pauses, before the
// next board's fetch deadline starts:
//
//	board A:  request ─▶ pause ─▶ request
//	poller:                               pause (outside the deadline)
//	board B:                                     request ─▶ pause ─▶ request
//
// One pacer per worker; it is not safe for concurrent use. A nil pacer
// never pauses. The redirect hops inside one request are not paced.
type RequestPacer struct {
	delay      time.Duration // pause before a request; 0 = no pause
	isPauseDue bool          // a request was sent since the last pause
}

// NewRequestPacer returns a pacer for one worker. delay <= 0 never pauses.
func NewRequestPacer(delay time.Duration) *RequestPacer {
	return &RequestPacer{delay: delay}
}

// Pause waits delay when a request was sent since the last pause; else it
// returns at once. A cancelled ctx ends the pause at once.
func (p *RequestPacer) Pause(ctx context.Context) {
	if p == nil {
		return
	}
	_ = sleepContext(ctx, p.duePause()) // its error is ctx's: the next request sees it
	p.isPauseDue = false
}

// duePause is the pause before the next request: delay when a request was
// sent since the last pause, else 0.
func (p *RequestPacer) duePause() time.Duration {
	if p == nil || !p.isPauseDue {
		return 0
	}
	return p.delay
}

// markRequestSent records that a request goes out now, so the next one
// pauses first.
func (p *RequestPacer) markRequestSent() {
	if p != nil {
		p.isPauseDue = true
	}
}

// requestPacerKey is the context key of the worker's pacer. An own type, so
// no other package's key can collide with it.
type requestPacerKey struct{}

// WithRequestPacer returns a ctx that carries the worker's pacer. Every
// Fetch called with it (or with a ctx made from it) spaces its requests
// through that pacer.
func WithRequestPacer(ctx context.Context, pacer *RequestPacer) context.Context {
	return context.WithValue(ctx, requestPacerKey{}, pacer)
}

// requestPacerFrom returns the pacer in ctx, or nil when there is none (the
// detail stage, most tests): nil never pauses.
func requestPacerFrom(ctx context.Context) *RequestPacer {
	pacer, _ := ctx.Value(requestPacerKey{}).(*RequestPacer)
	return pacer
}

// PauseBeforeDeadline makes the pause that is due now, for a caller that gives
// the next request a deadline of its own: call it before the deadline starts,
// so that the pause does not use it up. Without a pacer in ctx it does nothing.
func PauseBeforeDeadline(ctx context.Context) { requestPacerFrom(ctx).Pause(ctx) }

// WaitBeforeRequest is called by every Source right before each request
// it sends: it pauses when the worker's pacer (in ctx) says a pause is due,
// then records the request. When ctx has ended it records nothing and
// returns ctx's error, e.g. "wait before request: context deadline exceeded".
func WaitBeforeRequest(ctx context.Context) error {
	pacer := requestPacerFrom(ctx)
	pacer.Pause(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("wait before request: %w", err)
	}
	pacer.markRequestSent()
	return nil
}
