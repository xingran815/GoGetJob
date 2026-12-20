package source

import (
	"context"
	"fmt"
	"math/rand/v2"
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
	delay        time.Duration // pause before a request; 0 = no pause
	jitter       time.Duration // longest random part on top of delay; 0 = none
	gate         RequestGate   // must be open before every request; nil = always open
	isPauseDue   bool          // a request was sent since the last pause
	isGatePassed bool          // the gate was open, and no request was sent since
}

// RequestGate holds back the requests of a worker, e.g. while a poll runs.
type RequestGate interface {
	// WaitUntilOpen returns nil when the next request may go out, and an
	// error only when ctx has ended.
	WaitUntilOpen(ctx context.Context) error
}

// NewRequestPacer returns a pacer for one worker. delay <= 0 never pauses.
func NewRequestPacer(delay time.Duration) *RequestPacer {
	return &RequestPacer{delay: delay}
}

// NewSlowRequestPacer returns a pacer for one worker of a discovery run
// (#100): each pause is delay plus a random part up to jitter, and no request
// goes out before gate is open. A nil gate is always open.
func NewSlowRequestPacer(delay, jitter time.Duration, gate RequestGate) *RequestPacer {
	return &RequestPacer{delay: delay, jitter: jitter, gate: gate}
}

// Pause waits the pause that is due (duePause), then until the gate is open.
// Without a pause due and without a gate it returns at once. A cancelled ctx
// ends the pause at once.
func (p *RequestPacer) Pause(ctx context.Context) {
	if p == nil {
		return
	}
	_ = p.pauseFor(ctx, p.duePause()) // its error is ctx's: the next request sees it
}

// pauseFor is Pause with another length, for a client that pauses on its own.
// The clock of WithAnswerTimeout stands still meanwhile. err is not nil only
// when ctx ended. A nil pacer pauses too, but has no gate.
func (p *RequestPacer) pauseFor(ctx context.Context, pause time.Duration) error {
	clock := answerClockFrom(ctx)
	clock.stop()
	defer clock.start()

	if p != nil {
		p.isPauseDue = false
	}
	if err := sleepContext(ctx, pause); err != nil {
		return err
	}
	if p == nil || p.gate == nil || p.isGatePassed {
		return nil
	}
	if err := p.gate.WaitUntilOpen(ctx); err != nil {
		return err
	}
	p.isGatePassed = true
	return nil
}

// duePause is the pause before the next request: delay and a new random part
// when a request was sent since the last pause, else 0.
func (p *RequestPacer) duePause() time.Duration {
	if p == nil || !p.isPauseDue {
		return 0
	}
	if p.jitter <= 0 {
		return p.delay
	}
	return p.delay + rand.N(p.jitter)
}

// markRequestSent records that a request goes out now, so the next one
// pauses first and asks the gate again.
func (p *RequestPacer) markRequestSent() {
	if p != nil {
		p.isPauseDue = true
		p.isGatePassed = false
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

// answerClock ends a ctx after the time a board may take to answer. The pacer
// stops it during a pause. Like the pacer, it belongs to one worker. A nil
// clock does nothing.
type answerClock struct {
	timer     *time.Timer // ends the ctx
	timeLeft  time.Duration
	startedAt time.Time // when it began to run with timeLeft
}

// stop makes the clock stand still.
func (c *answerClock) stop() {
	if c != nil && c.timer.Stop() {
		c.timeLeft -= time.Since(c.startedAt)
	}
}

// start lets the clock go on with the time that is left.
func (c *answerClock) start() {
	if c != nil {
		c.startedAt = time.Now()
		c.timer.Reset(c.timeLeft)
	}
}

// answerClockKey is the context key of the answerClock.
type answerClockKey struct{}

// answerClockFrom returns the clock in ctx, or nil when there is none.
func answerClockFrom(ctx context.Context) *answerClock {
	clock, _ := ctx.Value(answerClockKey{}).(*answerClock)
	return clock
}

// WithAnswerTimeout is context.WithTimeout for a board that is read slowly:
// the pauses of the pacer, and the wait for its gate, do not count.
//
//	request 3 s ─▶ pause 6 s ─▶ request 3 s ─▶ poll runs 10 min ─▶ request    6 s are used up
//
// When the time is used up, context.Cause says context.DeadlineExceeded
// (ctx.Err() says context.Canceled). The ctx has no Deadline(): nobody knows
// how long the pauses will be. So the JSON-LD client plans no pages by it, and
// its last page can be cut off.
func WithAnswerTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if pacer := requestPacerFrom(ctx); pacer != nil {
		pacer.isGatePassed = false // that was for the board before, maybe hours ago
	}
	ctx, cancel := context.WithCancelCause(ctx)
	clock := &answerClock{timeLeft: timeout, startedAt: time.Now()}
	clock.timer = time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	return context.WithValue(ctx, answerClockKey{}, clock), func() {
		clock.timer.Stop()
		cancel(context.Canceled)
	}
}
