package poller

// Rules these tests check (issue #29):
//   - Each pool (an ATS, or one JSON-LD site) has its own workers: never
//     more than WorkersPerATS fetches of one pool at the same time, and the
//     pools run side by side, so a slow ATS never holds up another one.
//   - Two JSON-LD boards on different hosts are in different pools; two on
//     the same host share one.
//   - A worker's first request has no pause; every later one starts at
//     least RequestDelay after the answer before it.
//   - The pause between two boards is not part of the next board's fetch
//     deadline; a cancelled run ends it at once.
//   - The run summary line keeps its shape and its counts.

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gogetjob/internal/source"
)

// poolSource plays one ATS whose boards are all empty. Each Fetch waits for
// release to be closed, and counts itself in done when it ends.
type poolSource struct {
	release chan struct{}
	done    atomic.Int32 // finished fetches
}

func (s *poolSource) Name() string { return "pool" }

func (s *poolSource) Fetch(ctx context.Context, slug string) ([]source.Job, error) {
	defer s.done.Add(1)
	select {
	case <-s.release:
		return []source.Job{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// waitUntil polls condition every 5 ms until it holds or 5 s have passed.
func waitUntil(condition func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return condition()
}

// --- A. one worker pool per ATS ---

func TestRun_AtMostWorkersPerATSFetchesOfOneATS(t *testing.T) {
	db := newTestDB(t)
	sources := map[string]source.Source{}
	fakes := map[string]*fakeSource{}
	for _, ats := range []string{"greenhouse", "lever", "workday"} {
		fakes[ats] = newFakeSource()
		fakes[ats].delay = 30 * time.Millisecond
		sources[ats] = fakes[ats]
		for i := range 5 {
			addCompany(t, db, fmt.Sprintf("%s-%d", ats, i), ats, true)
		}
	}

	cfg := Config{WorkersPerATS: 2, FetchTimeout: 5 * time.Second, Now: func() time.Time { return t1 }}
	if err := New(db, sources, cfg).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	for ats, fake := range fakes {
		if fake.maxInFlight != 2 {
			t.Errorf("%s: at most %d fetches at the same time, want 2 (WorkersPerATS)", ats, fake.maxInFlight)
		}
		if len(fake.calls) != 5 {
			t.Errorf("%s: %d boards fetched, want 5", ats, len(fake.calls))
		}
	}
}

// Three slow boards come first in id order and block until released: they
// fill their pool's 2 workers, but the other ATS's 4 boards are still
// fetched. With one shared pool of 3 workers, nothing else would run.
func TestRun_SlowATSDoesNotDelayAnotherATS(t *testing.T) {
	db := newTestDB(t)
	slow := &poolSource{release: make(chan struct{})}
	fast := &poolSource{release: make(chan struct{})}
	close(fast.release)
	for i := range 3 {
		addCompany(t, db, fmt.Sprintf("slow-%d", i), "workday", true)
	}
	for i := range 4 {
		addCompany(t, db, fmt.Sprintf("fast-%d", i), "greenhouse", true)
	}

	cfg := Config{WorkersPerATS: 2, FetchTimeout: 30 * time.Second, Now: func() time.Time { return t1 }}
	companyPoller := New(db, map[string]source.Source{"workday": slow, "greenhouse": fast}, cfg)
	runErr := make(chan error, 1)
	go func() { runErr <- companyPoller.Run(context.Background()) }()

	fastFinished := waitUntil(func() bool { return fast.done.Load() == 4 })
	slowStillRunning := slow.done.Load() == 0
	close(slow.release)
	if err := <-runErr; err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !fastFinished {
		t.Errorf("fast ATS: %d of 4 boards fetched while the slow ATS was busy, want all 4", fast.done.Load())
	}
	if !slowStillRunning {
		t.Error("the slow boards finished before they were released; the test proves nothing")
	}
}

func TestNew_TwoWorkersPerATSByDefault(t *testing.T) {
	for _, workers := range []int{0, -1} {
		if got := New(nil, nil, Config{WorkersPerATS: workers}).cfg.WorkersPerATS; got != 2 {
			t.Errorf("WorkersPerATS %d: got %d, want the default 2", workers, got)
		}
	}
}

func TestGroupByPool_JSONLDBoardsArePooledByHost(t *testing.T) {
	jsonLD := source.NewJSONLD(nil, 0, source.JSONLDConfig{CacheDir: t.TempDir()})
	p := New(nil, map[string]source.Source{"jsonld": jsonLD, "greenhouse": newFakeSource()}, Config{})
	companies := []company{ // made up
		{ID: 1, ATS: "jsonld", Slug: "https://jobs.example.com/sitemap.xml#/engineering/"},
		{ID: 2, ATS: "greenhouse", Slug: "acme"},
		{ID: 3, ATS: "jsonld", Slug: "https://careers.example.org/jobs"},
		{ID: 4, ATS: "jsonld", Slug: "https://JOBS.example.com/sitemap.xml#/research/"},
		{ID: 5, ATS: "greenhouse", Slug: "globex"},
		{ID: 6, ATS: "jsonld", Slug: "https://jobs.example.com.:443/other.xml"},
		{ID: 7, ATS: "jsonld", Slug: "not a URL"},
	}

	idsByPool := map[string][]int64{}
	for name, pool := range p.groupByPool(companies) {
		for _, comp := range pool {
			idsByPool[name] = append(idsByPool[name], comp.ID)
		}
	}
	want := map[string][]int64{
		"jsonld jobs.example.com":    {1, 4, 6}, // same host (case, port and a trailing dot do not count): one pool
		"jsonld careers.example.org": {3},       // another host: its own pool
		"greenhouse":                 {2, 5},    // a plain ATS: one pool, id order
		"jsonld":                     {7},       // a slug that does not parse: its fetch fails
	}
	if !reflect.DeepEqual(idsByPool, want) {
		t.Errorf("pools = %v, want %v", idsByPool, want)
	}
}

// --- B. a pause before every request but a worker's first ---

// pacedSource sends requests (WaitBeforeRequest, then an answer that takes
// answerTime) and records when each was sent and answered, and how much of
// the fetch deadline was left when a board's first request went out.
type pacedSource struct {
	requestsPerBoard int
	answerTime       time.Duration
	onAnswer         func() // called after every answer; nil = nothing

	mu           sync.Mutex
	sent         []time.Time
	answered     []time.Time
	deadlineLeft []time.Duration // per board, at its first request
}

func (s *pacedSource) Name() string { return "paced" }

func (s *pacedSource) Fetch(ctx context.Context, slug string) ([]source.Job, error) {
	for i := range s.requestsPerBoard {
		if err := source.WaitBeforeRequest(ctx); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.sent = append(s.sent, time.Now())
		if deadline, ok := ctx.Deadline(); ok && i == 0 {
			s.deadlineLeft = append(s.deadlineLeft, time.Until(deadline))
		}
		s.mu.Unlock()

		time.Sleep(s.answerTime)

		s.mu.Lock()
		s.answered = append(s.answered, time.Now())
		s.mu.Unlock()
		if s.onAnswer != nil {
			s.onAnswer()
		}
	}
	return []source.Job{}, nil
}

// newPacedPoller returns a Poller for boards companies of one ATS, all
// fetched from src, with one worker unless cfg names more.
func newPacedPoller(t *testing.T, src *pacedSource, boards int, cfg Config) *Poller {
	t.Helper()
	db := newTestDB(t)
	for i := range boards {
		addCompany(t, db, fmt.Sprintf("board-%d", i), "greenhouse", true)
	}
	if cfg.WorkersPerATS == 0 {
		cfg.WorkersPerATS = 1
	}
	cfg.Now = func() time.Time { return t1 }
	return New(db, map[string]source.Source{"greenhouse": src}, cfg)
}

// runPaced polls boards companies of one ATS with one worker.
func runPaced(t *testing.T, ctx context.Context, src *pacedSource, boards int, cfg Config) error {
	t.Helper()
	return newPacedPoller(t, src, boards, cfg).Run(ctx)
}

// Two workers, one board each, a pause of an hour and a 1 s deadline: a
// pause before a worker's first request, or one shared by both workers,
// would be cut by the deadline and that request would never go out.
func TestRun_FirstRequestOfEachWorkerHasNoPause(t *testing.T) {
	src := &pacedSource{requestsPerBoard: 1, answerTime: 200 * time.Millisecond} // so the second worker takes the second board
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)      // a test failure, not a 1 h hang
	defer cancel()
	cfg := Config{WorkersPerATS: 2, FetchTimeout: time.Second, RequestDelay: time.Hour}
	if err := runPaced(t, ctx, src, 2, cfg); err != nil {
		t.Fatalf("Run: %v", err)
	}

	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.sent) != 2 {
		t.Fatalf("%d requests went out, want 2: each worker's first request without a pause", len(src.sent))
	}
}

// 3 boards of 2 requests each, one worker: 6 requests, each later one at
// least RequestDelay after the answer before it, inside a board and
// between two boards.
func TestRun_EveryLaterRequestWaitsAfterTheAnswer(t *testing.T) {
	const delay = 40 * time.Millisecond
	src := &pacedSource{requestsPerBoard: 2, answerTime: 5 * time.Millisecond}
	if err := runPaced(t, context.Background(), src, 3, Config{FetchTimeout: 5 * time.Second, RequestDelay: delay}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.sent) != 6 {
		t.Fatalf("%d requests, want 6", len(src.sent))
	}
	for i := 1; i < len(src.sent); i++ {
		if gap := src.sent[i].Sub(src.answered[i-1]); gap < delay {
			t.Errorf("request %d went out %v after the answer before it, want at least %v", i+1, gap, delay)
		}
	}
}

// The pause before board 2 (400 ms) comes before its 1 s deadline starts:
// board 2's first request still has about the whole second left.
func TestRun_PauseBetweenBoardsIsOutsideTheDeadline(t *testing.T) {
	const (
		delay   = 400 * time.Millisecond
		timeout = time.Second
	)
	src := &pacedSource{requestsPerBoard: 1}
	if err := runPaced(t, context.Background(), src, 2, Config{FetchTimeout: timeout, RequestDelay: delay}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.deadlineLeft) != 2 {
		t.Fatalf("%d boards with a deadline, want 2", len(src.deadlineLeft))
	}
	if left := src.deadlineLeft[1]; left < timeout-delay/2 {
		t.Errorf("board 2's first request had %v of its %v deadline left, want nearly all of it (the %v pause is outside)", left, timeout, delay)
	}
	if gap := src.sent[1].Sub(src.answered[0]); gap < delay {
		t.Errorf("board 2's request went out %v after board 1's answer, want at least %v", gap, delay)
	}
}

// Board 1's answer starts a cancel 100 ms later: it comes while the worker
// pauses (an hour) before board 2.
func TestRun_CancelEndsThePauseAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &pacedSource{requestsPerBoard: 1, onAnswer: func() { time.AfterFunc(100*time.Millisecond, cancel) }}
	companyPoller := newPacedPoller(t, src, 2, Config{FetchTimeout: time.Second, RequestDelay: time.Hour})

	runEnded := make(chan struct{})
	go func() {
		_ = companyPoller.Run(ctx) // a cancelled run may report DB errors
		close(runEnded)
	}()
	select {
	case <-runEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("the run still pauses 5 s after the cancel, want it to end at once")
	}
}

// --- the summary line ---

// captureLog sends the log package's output to a buffer for this test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buffer)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buffer
}

func TestRun_SummaryLineKeepsItsShape(t *testing.T) {
	db := newTestDB(t)
	src := newFakeSource()
	src.set("good", job("1", "A"), job("2", "B"))
	src.fail("broken", fmt.Errorf("lever broken: unexpected status 500"))
	src.fail("busy", fmt.Errorf("ashby busy: status 429 (no Retry-After): %w", source.ErrRateLimited))
	addCompany(t, db, "good", "greenhouse", true)
	addCompany(t, db, "broken", "lever", true)
	addCompany(t, db, "busy", "ashby", true)
	logOutput := captureLog(t)

	cfg := Config{FetchTimeout: time.Second, Now: func() time.Time { return t1 }}
	if err := New(db, map[string]source.Source{"greenhouse": src, "lever": src, "ashby": src}, cfg).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := "poll: 3 companies: 1 ok, 1 failed, 1 rate limited, 2 jobs fetched, 2 new, 0 changed"
	if !strings.Contains(logOutput.String(), want) {
		t.Errorf("log:\n%s\nwant a line %q", logOutput, want)
	}
}
