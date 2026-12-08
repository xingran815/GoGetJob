package source

// Rules these tests check (issue #29, part B):
//   - The poller's pause between two boards counts as the pause before the
//     next board's first request: that request does not wait again.
//   - A cancelled ctx ends a pause at once.
//   - Without a pacer in ctx (the detail stage, `company add`) no client
//     pauses.
//   - Every client waits before each request of a board: Workday and
//     SmartRecruiters list pages, Lever's and Personio's second host,
//     Personio's English feed, the SmartRecruiters careers check, JSON-LD's
//     child sitemaps and job pages. Greenhouse and Ashby send one request
//     per board, but record it, so the poller pauses before the next board.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// testPause is the pacer delay of the client tests: long enough to see,
// short enough to keep the tests fast.
const testPause = 50 * time.Millisecond

// pacedContext returns a ctx with a fresh pacer of delay, as the poller
// gives each worker.
func pacedContext(delay time.Duration) (context.Context, *RequestPacer) {
	pacer := NewRequestPacer(delay)
	return WithRequestPacer(context.Background(), pacer), pacer
}

// requestTimes records, for every request a fake server answers, when it
// arrived and when its answer was written. One recorder can wrap the
// handlers of several servers (Lever's two hosts, ...).
type requestTimes struct {
	mu       sync.Mutex
	arrived  []time.Time
	answered []time.Time
}

func (r *requestTimes) wrap(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.arrived = append(r.arrived, time.Now())
		r.mu.Unlock()
		handler(w, req)
		r.mu.Lock()
		r.answered = append(r.answered, time.Now())
		r.mu.Unlock()
	}
}

// wantPausedRequests fails the test unless the servers got wantCount
// requests and each one after the first arrived at least pause after the
// answer before it was written.
func (r *requestTimes) wantPausedRequests(t *testing.T, wantCount int, pause time.Duration) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.arrived) != wantCount {
		t.Fatalf("%d requests, want %d", len(r.arrived), wantCount)
	}
	for i := 1; i < len(r.arrived); i++ {
		if gap := r.arrived[i].Sub(r.answered[i-1]); gap < pause {
			t.Errorf("request %d came %v after the answer to request %d, want at least %v", i+1, gap, i, pause)
		}
	}
}

// ---------------------------------------------------------------------------
// The pacer
// ---------------------------------------------------------------------------

// The poller pauses between two boards; the next board's first request
// then sends at once, and a pause without a request before it is none.
func TestRequestPacer_PauseBetweenBoardsCountsForTheNextRequest(t *testing.T) {
	ctx, pacer := pacedContext(testPause)
	if err := WaitBeforeRequest(ctx); err != nil { // board 1
		t.Fatal(err)
	}

	start := time.Now()
	pacer.Pause(ctx) // between board 1 and board 2
	if waited := time.Since(start); waited < testPause {
		t.Errorf("pause between boards took %v, want at least %v", waited, testPause)
	}
	if due := pacer.duePause(); due != 0 {
		t.Errorf("after the pause between boards, duePause = %v, want 0 (board 2's first request sends at once)", due)
	}

	start = time.Now()
	pacer.Pause(ctx) // a board that sent no request: no second pause
	if waited := time.Since(start); waited >= testPause {
		t.Errorf("a pause with no request since the last one took %v, want none", waited)
	}
}

func TestRequestPacer_CancelEndsThePauseAtOnce(t *testing.T) {
	pacer := NewRequestPacer(time.Hour)
	ctx, cancel := context.WithCancel(WithRequestPacer(context.Background(), pacer))
	if err := WaitBeforeRequest(ctx); err != nil {
		t.Fatal(err)
	}

	time.AfterFunc(20*time.Millisecond, cancel)
	start := time.Now()
	err := WaitBeforeRequest(ctx)
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("a cancelled pause took %v, want it to end at once", waited)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if due := pacer.duePause(); due != 0 {
		t.Errorf("after a cancelled wait, duePause = %v, want 0 (no request went out)", due)
	}
}

func TestRequestPacer_NoPacerNeverPauses(t *testing.T) {
	var nilPacer *RequestPacer
	nilPacer.Pause(context.Background()) // must not panic
	start := time.Now()
	for range 3 {
		if err := WaitBeforeRequest(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if waited := time.Since(start); waited > time.Second {
		t.Errorf("3 requests without a pacer waited %v, want no pause", waited)
	}
}

// ---------------------------------------------------------------------------
// Every client waits before each request of a board
// ---------------------------------------------------------------------------

// A one-request client still records its request, so the poller's pause
// before the next board happens.
func TestGreenhouseAndAshby_RecordTheirRequest(t *testing.T) {
	t.Run("greenhouse", func(t *testing.T) {
		ctx, pacer := pacedContext(testPause)
		g := newFakeGreenhouse(t, serveFile(t, "testdata/greenhouse_small.json"))
		if _, err := g.Fetch(ctx, "acme"); err != nil {
			t.Fatal(err)
		}
		if due := pacer.duePause(); due != testPause {
			t.Errorf("after one board, duePause = %v, want %v", due, testPause)
		}
	})
	t.Run("ashby", func(t *testing.T) {
		ctx, pacer := pacedContext(testPause)
		a := newFakeAshby(t, serveFile(t, "testdata/ashby_small.json"))
		if _, err := a.Fetch(ctx, "acme"); err != nil {
			t.Fatal(err)
		}
		if due := pacer.duePause(); due != testPause {
			t.Errorf("after one board, duePause = %v, want %v", due, testPause)
		}
	})
}

func TestLeverFetch_PausesBeforeTheEUHost(t *testing.T) {
	var times requestTimes
	global := httptest.NewServer(times.wrap(leverNotFound))
	t.Cleanup(global.Close)
	eu := httptest.NewServer(times.wrap(serveFile(t, "testdata/lever_small.json")))
	t.Cleanup(eu.Close)
	l := NewLever(global.Client(), DefaultMaxBodyBytes)
	l.baseURL, l.euBaseURL = global.URL, eu.URL

	ctx, _ := pacedContext(testPause)
	if _, err := l.Fetch(ctx, "acme"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	times.wantPausedRequests(t, 2, testPause)
}

func TestPersonioFetch_PausesBeforeTheComHost(t *testing.T) {
	var times requestTimes
	f := newFakePersonio(t, times.wrap(personioNotFound), times.wrap(serveXML(testFeed(described("1")))))

	ctx, _ := pacedContext(testPause)
	if _, err := f.Fetch(ctx, "acme"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	times.wantPausedRequests(t, 2, testPause)
}

func TestPersonioFetch_PausesBeforeTheEnglishFeed(t *testing.T) {
	var times requestTimes
	var de feedLog
	f := newFakePersonio(t,
		times.wrap(de.route(serveXML(testFeed(undescribed("1"))), serveXML(testFeed(englishOf(described("1")))))),
		nil)

	ctx, _ := pacedContext(testPause)
	if _, err := f.Fetch(ctx, "acme"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	de.check(t, ".de", 1, 1)
	times.wantPausedRequests(t, 2, testPause)
}

// A board of 20 jobs at 2 per page: 10 list pages, a pause before each
// page after the first, all inside the client's own deadline (part C).
func TestSmartRecruitersFetch_PausesBeforeEachListPage(t *testing.T) {
	var times requestTimes
	f := newFakeSR(t, times.wrap(srBoard(20)), nil)
	f.pageSize = 2

	ctx, _ := pacedContext(testPause)
	ctx, cancel := context.WithTimeout(ctx, f.FetchTimeout())
	defer cancel()
	jobs, err := f.Fetch(ctx, "acme")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(jobs) != 20 {
		t.Errorf("got %d jobs, want 20", len(jobs))
	}
	times.wantPausedRequests(t, 10, testPause)
}

func TestSmartRecruitersFetch_PausesBeforeTheCareersCheck(t *testing.T) {
	var times requestTimes
	f := newFakeSR(t, times.wrap(srServe(srPage(0, 100, 0))), times.wrap(srStatus(http.StatusOK)))

	ctx, _ := pacedContext(testPause)
	if _, err := f.Fetch(ctx, "acme"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	times.wantPausedRequests(t, 2, testPause)
}

// With the poll's 1 s pause a list page takes about 1.3 s: 2 minutes fit
// a board of about 9,000 jobs (#29, part C).
func TestSmartRecruitersFetchTimeout(t *testing.T) {
	if got := NewSmartRecruiters(nil, 0).FetchTimeout(); got != 2*time.Minute {
		t.Errorf("FetchTimeout() = %v, want 2m", got)
	}
}

// A board of 45 jobs, read whole (no location.keep words): 3 list pages.
func TestWorkdayFetch_PausesBeforeEachListPage(t *testing.T) {
	var times requestTimes
	client, _ := newTestWorkday(t, times.wrap(wdWholeBoard(wdIDs("JR", 45), "")))

	ctx, _ := pacedContext(testPause)
	if _, err := client.Fetch(ctx, "acme/wd1/AcmeCareers"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	times.wantPausedRequests(t, 3, testPause)
}

// The list, then 3 job pages: the first job page waits the pacer's pause,
// the later ones page_delay or the pacer's pause, whichever is longer.
func TestJSONLDFetch_PausesBeforeEachJobPage(t *testing.T) {
	for _, tt := range []struct {
		name      string
		pageDelay time.Duration
		wantGap   time.Duration // the least gap between two job pages
	}{
		{name: "page_delay shorter than the poll's pause", pageDelay: 0, wantGap: testPause},
		{name: "page_delay longer than the poll's pause", pageDelay: 2 * testPause, wantGap: 2 * testPause},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newJLSite(t)
			s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c")
			j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
			j.pageDelay = tt.pageDelay

			ctx, _ := pacedContext(testPause)
			if _, err := j.Fetch(ctx, s.url("/list")); err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			jlWantRequests(t, s, "/list", "/jobs/a", "/jobs/b", "/jobs/c")
			// jlSite records arrivals only: the gap from one arrival to the
			// next is never shorter than the gap from the answer.
			s.mu.Lock()
			defer s.mu.Unlock()
			if gap := s.times[1].Sub(s.times[0]); gap < testPause {
				t.Errorf("first job page came %v after the list, want at least %v", gap, testPause)
			}
			for i := 2; i < len(s.times); i++ {
				if gap := s.times[i].Sub(s.times[i-1]); gap < tt.wantGap {
					t.Errorf("job page %d came %v after the one before, want at least %v", i, gap, tt.wantGap)
				}
			}
		})
	}
}

func TestJSONLDFetch_PausesBeforeEachChildSitemap(t *testing.T) {
	s := newJLSite(t)
	s.handle("/jobs/a", jlHTML(jlJobPage(jlPosting("A"))))
	s.handle("/jobs/b", jlHTML(jlJobPage(jlPosting("B"))))
	s.handle("/child-1.xml", jlXML(jlURLSet(s.url("/jobs/a"))))
	s.handle("/child-2.xml", jlXML(jlURLSet(s.url("/jobs/b"))))
	s.handle("/index.xml", jlXML(jlSitemapIndex(s.url("/child-1.xml"), s.url("/child-2.xml"))))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	ctx, _ := pacedContext(testPause)
	if _, err := j.Fetch(ctx, s.url("/index.xml")); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	jlWantRequests(t, s, "/index.xml", "/child-1.xml", "/child-2.xml", "/jobs/a", "/jobs/b")
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 1; i < len(s.times); i++ {
		if gap := s.times[i].Sub(s.times[i-1]); gap < testPause {
			t.Errorf("request %d (%s) came %v after the one before, want at least %v", i+1, s.requests[i], gap, testPause)
		}
	}
}
