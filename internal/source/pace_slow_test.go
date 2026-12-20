package source

// Rules of the slow pacer of a discovery run (issue #100), checked here:
//   - The pause before a request is delay plus a random part up to jitter.
//   - Before every request, also the first one, the gate must be open. It is
//     asked once per request, after the pause.
//   - WithAnswerTimeout counts only the time a board takes to answer: its
//     clock stands still in a pause and while the gate is closed.
//   - The JSON-LD client, which pauses on its own, follows these rules too.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// fakeGate notes when it is asked and then stays closed for closedFor.
type fakeGate struct {
	closedFor time.Duration
	askedAt   []time.Time
}

func (g *fakeGate) WaitUntilOpen(ctx context.Context) error {
	g.askedAt = append(g.askedAt, time.Now())
	return sleepContext(ctx, g.closedFor)
}

func TestSlowRequestPacer_PauseIsDelayPlusARandomPart(t *testing.T) {
	const delay, jitter = 5 * time.Second, 2 * time.Second
	synctest.Test(t, func(t *testing.T) {
		ctx := WithRequestPacer(t.Context(), NewSlowRequestPacer(delay, jitter, nil))
		differentPauses := map[time.Duration]bool{}
		for i := range 50 {
			start := time.Now()
			if err := WaitBeforeRequest(ctx); err != nil {
				t.Fatal(err)
			}
			waited := time.Since(start)
			if i == 0 {
				if waited != 0 {
					t.Errorf("the first request waited %v, want no pause", waited)
				}
				continue
			}
			if waited < delay || waited > delay+jitter {
				t.Errorf("request %d waited %v, want %v to %v", i+1, waited, delay, delay+jitter)
			}
			differentPauses[waited] = true
		}
		if len(differentPauses) < 10 {
			t.Errorf("49 pauses had only %d different lengths, want random ones", len(differentPauses))
		}
	})
}

func TestSlowRequestPacer_AsksTheGateOncePerRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := &fakeGate{closedFor: time.Minute}
		ctx := WithRequestPacer(t.Context(), NewSlowRequestPacer(time.Second, 0, gate))
		start := time.Now()
		for range 3 {
			PauseBeforeDeadline(ctx) // asks the gate
			if err := WaitBeforeRequest(ctx); err != nil {
				t.Fatal(err)
			}
		}
		var askedAfter []time.Duration
		for _, askedAt := range gate.askedAt {
			askedAfter = append(askedAfter, askedAt.Sub(start))
		}
		// Request 1 goes out at 60 s, request 2 at 121 s. A gate asked before
		// the pause of 1 s could close during it.
		if want := []time.Duration{0, 61 * time.Second, 122 * time.Second}; !slices.Equal(askedAfter, want) {
			t.Errorf("3 requests asked the gate after %v, want %v: once each, after the pause", askedAfter, want)
		}
		if took, want := time.Since(start), 3*time.Minute+2*time.Second; took != want {
			t.Errorf("3 requests took %v, want %v: 3 closed gates and 2 pauses", took, want)
		}
	})
}

// The last request of a board was never sent, e.g. because of a broken URL, and
// the next board comes an hour later: the old answer of the gate says nothing.
func TestSlowRequestPacer_ANewBoardAsksTheGateAgain(t *testing.T) {
	gate := &fakeGate{}
	ctx := WithRequestPacer(t.Context(), NewSlowRequestPacer(0, 0, gate))
	PauseBeforeDeadline(ctx)

	ctx, cancel := WithAnswerTimeout(ctx, time.Minute)
	defer cancel()
	if err := WaitBeforeRequest(ctx); err != nil {
		t.Fatal(err)
	}
	if len(gate.askedAt) != 2 {
		t.Errorf("the gate was asked %d times, want 2: again for the new board", len(gate.askedAt))
	}
}

func TestSlowRequestPacer_CancelEndsTheWaitForTheGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		ctx = WithRequestPacer(ctx, NewSlowRequestPacer(0, 0, &fakeGate{closedFor: time.Hour}))
		time.AfterFunc(time.Minute, cancel)
		start := time.Now()
		if err := WaitBeforeRequest(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		if waited := time.Since(start); waited != time.Minute {
			t.Errorf("waited %v, want it to end with the cancel after 1m", waited)
		}
	})
}

func TestWithAnswerTimeout_PausesDoNotCount(t *testing.T) {
	const timeout, answerTime = 8 * time.Second, 3 * time.Second
	synctest.Test(t, func(t *testing.T) {
		ctx := WithRequestPacer(t.Context(), NewSlowRequestPacer(time.Minute, 0, &fakeGate{closedFor: time.Hour}))
		ctx, cancel := WithAnswerTimeout(ctx, timeout)
		defer cancel()
		for i := range 2 { // 6 s of answers: they fit
			if err := WaitBeforeRequest(ctx); err != nil {
				t.Fatalf("request %d: %v", i+1, err)
			}
			time.Sleep(answerTime)
		}

		if err := WaitBeforeRequest(ctx); err != nil {
			t.Fatalf("request 3: %v", err)
		}
		start := time.Now()
		<-ctx.Done()
		if left, want := time.Since(start), timeout-2*answerTime; left != want {
			t.Errorf("request 3 had %v left, want %v", left, want)
		}
		if cause := context.Cause(ctx); !errors.Is(cause, context.DeadlineExceeded) {
			t.Errorf("cause = %v, want context.DeadlineExceeded", cause)
		}
		if err := WaitBeforeRequest(ctx); err == nil {
			t.Error("a request may go out after the timeout, want an error")
		}
	})
}

// Without a pacer it is a plain timeout, and the caller's cancel ends it.
func TestWithAnswerTimeout_EndsLikeAPlainTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := WithAnswerTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		<-ctx.Done()
		if took := time.Since(start); took != time.Second {
			t.Errorf("ended after %v, want 1s", took)
		}

		parent, cancelParent := context.WithCancel(t.Context())
		ctx, cancel = WithAnswerTimeout(parent, time.Second)
		defer cancel()
		cancelParent()
		<-ctx.Done()
		if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
			t.Errorf("after the caller's cancel: cause = %v, want context.Canceled", cause)
		}
	})
}

// The list, robots.txt and 3 job pages: 5 requests. The pauses alone are
// longer than the timeout.
func TestJSONLDFetch_FollowsTheSlowPacer(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c")
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
	j.pageDelay = 0
	gate := &fakeGate{}
	const pause = 700 * time.Millisecond

	ctx, cancel := WithAnswerTimeout(WithRequestPacer(t.Context(), NewSlowRequestPacer(pause, 0, gate)), 2*time.Second)
	defer cancel()
	jobs, err := j.Fetch(ctx, s.url("/list"))
	if err != nil || len(jobs) != 3 {
		t.Fatalf("Fetch = %d jobs, %v; want 3: the pauses must not use up the timeout", len(jobs), err)
	}
	if sent := len(s.seen()) + s.robotsRequests(); len(gate.askedAt) != sent || sent != 5 {
		t.Errorf("%d requests, the gate was asked %d times; want 5 and 5", sent, len(gate.askedAt))
	}
}

// A job page never answers: the error names the deadline, not a cancel.
func TestJSONLDFetch_SaysThatTheAnswerTimeoutStoppedIt(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	s.handle("/jobs/a", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	ctx, cancel := WithAnswerTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err := j.Fetch(ctx, s.url("/list"))
	if err == nil || !strings.Contains(err.Error(), "stopped by the fetch deadline") || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it to say that the fetch deadline stopped it", err)
	}
}
