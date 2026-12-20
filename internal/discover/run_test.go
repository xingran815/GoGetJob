package discover

// Rules of one discovery run (issue #100), checked here:
//   - The candidates that are due are vetted, oldest first, at most
//     MaxBoardsPerRun of them. A board that is left out after a 429 does not
//     count for that cap; one that was asked counts, also without a result.
//   - Each ATS has one worker: its boards are vetted one after the other, and
//     the workers of two ATSs run at the same time.
//   - A worker pauses before every request except its first.
//   - A board whose status changed during its vet is passed over.
//   - A 429 saves the board as incomplete and stops its host for the run: the
//     whole ATS, one Workday tenant (source.HostPerBoard), or one JSON-LD site
//     (source.PoolNamer).
//   - No request starts while the poll holds its lock, also inside a board. A
//     lock that cannot be read stops the run at its start, and later counts as
//     held.
//   - A cancelled run saves no half result.
//   - A database error stops its worker and is returned.
//
// All boards are made up. Time is fake (testing/synctest): a pause of a minute
// costs nothing.

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

var runNow = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

// testConfig is a run without pauses and without a poll lock that adds no
// board (add_test.go does).
func testConfig(sources map[string]source.Source) Config {
	return Config{
		Vet: match.VetConfig{
			Sources:         sources,
			Prefilter:       match.PrefilterConfig{TitleDrop: []string{"recruiter"}},
			Words:           match.VetWords{Title: []string{"zorb"}},
			WeakNeeded:      3,
			MaxFailedInARow: 3,
			Rules:           store.VetRules{StrongPasses: 2, RevetAfter: 240 * time.Hour, RetryAfter: 24 * time.Hour},
			FetchTimeout:    time.Minute,
			RequestTimeout:  time.Minute,
		},
		MaxBoardsPerRun: 100,
	}
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	return db
}

// addCandidates adds boards like "lever/acme", found one minute after another.
func addCandidates(t *testing.T, db *sql.DB, boards ...string) {
	t.Helper()
	for i, board := range boards {
		ats, slug, _ := strings.Cut(board, "/")
		foundAt := runNow.Add(-24 * time.Hour).Add(time.Duration(i) * time.Minute)
		if _, err := store.AddCandidate(t.Context(), db, store.NewCandidate{ATS: ats, Slug: slug, Source: "manual"}, foundAt); err != nil {
			t.Fatal(err)
		}
	}
}

// candidateStatuses returns the status of every candidate, by "ats/slug".
func candidateStatuses(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT ats || '/' || slug, status FROM candidates`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	statuses := map[string]string{}
	for rows.Next() {
		var board, status string
		if err := rows.Scan(&board, &status); err != nil {
			t.Fatal(err)
		}
		statuses[board] = status
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return statuses
}

// boardRequest is one request to a fake board.
type boardRequest struct {
	slug           string
	sentAt, doneAt time.Time
}

// fakeATS plays a client with one request per board, or two.
type fakeATS struct {
	hasTwoPages bool // a board needs two requests
	answerTime  time.Duration
	titles      map[string][]string // the jobs of a board, by slug; a missing board is empty
	errs        map[string]error    // by slug
	onRequest   func(slug string)   // runs inside every request; nil = nothing

	mu       sync.Mutex
	requests []boardRequest
}

func (f *fakeATS) Name() string { return "fake" }

func (f *fakeATS) Fetch(ctx context.Context, slug string) ([]source.Job, error) {
	if f.hasTwoPages {
		if err := f.answerOneRequest(ctx, slug); err != nil {
			return nil, err
		}
	}
	if err := f.answerOneRequest(ctx, slug); err != nil {
		return nil, err
	}
	var jobs []source.Job
	for _, title := range f.titles[slug] {
		jobs = append(jobs, source.Job{Title: title})
	}
	return jobs, f.errs[slug]
}

// answerOneRequest sends and notes one request, as every real client does.
func (f *fakeATS) answerOneRequest(ctx context.Context, slug string) error {
	if err := source.WaitBeforeRequest(ctx); err != nil {
		return err
	}
	sentAt := time.Now()
	if f.onRequest != nil {
		f.onRequest(slug)
	}
	time.Sleep(f.answerTime)
	f.mu.Lock()
	f.requests = append(f.requests, boardRequest{slug, sentAt, time.Now()})
	f.mu.Unlock()
	return nil
}

// slugs returns the boards asked, in the order of the answers.
func (f *fakeATS) slugs() []string {
	var slugs []string
	for _, request := range f.requests {
		slugs = append(slugs, request.slug)
	}
	return slugs
}

// hostPerBoardATS has a host per tenant, like Workday: "acme/one" → "acme.example.com".
type hostPerBoardATS struct{ fakeATS }

func (f *hostPerBoardATS) BoardHost(slug string) string {
	tenant, _, _ := strings.Cut(slug, "/")
	return tenant + ".example.com"
}

// siteATS names a pool per site, like JSON-LD.
type siteATS struct{ fakeATS }

func (f *siteATS) PoolName(slug string) string {
	site, _, _ := strings.Cut(slug, "/")
	return "jsonld " + site
}

// mustRun runs a discovery that must not fail.
func mustRun(t *testing.T, ctx context.Context, db *sql.DB, cfg Config, now time.Time) Summary {
	t.Helper()
	summary, err := Run(ctx, db, cfg, now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return summary
}

// captureLog sends the log package's output to a buffer for this test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buffer)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buffer
}

var errRateLimited = fmt.Errorf("status 429: %w", source.ErrRateLimited)

// ---------------------------------------------------------------------------
// 1. Which boards, and the summary
// ---------------------------------------------------------------------------

func TestRun_CountsEachResult(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/strong", "lever/weak", "lever/none", "lever/gone", "ashby/down", "ashby/busy", "ashby/after-busy")
	lever := &fakeATS{
		titles: map[string][]string{"strong": {"Zorb Lead", "Zorb Engineer"}, "weak": {"Zorb Lead", "Writer"}, "none": {"Writer"}},
		errs:   map[string]error{"gone": source.ErrNotFound},
	}
	ashby := &fakeATS{errs: map[string]error{"down": fmt.Errorf("status 500"), "busy": errRateLimited}}

	summary := mustRun(t, t.Context(), db, testConfig(map[string]source.Source{"lever": lever, "ashby": ashby}), runNow)

	if want := "discover: vetted=6 approved=1 ask=1 no_match=2 incomplete=2 stopped_hosts=1 added=0 waiting=1"; summary.String() != want {
		t.Errorf("summary = %q\nwant      %q", summary, want)
	}
	want := map[string]string{"lever/strong": "approved", "lever/weak": "ask", "lever/none": "no_match", "lever/gone": "no_match",
		"ashby/down": "incomplete", "ashby/busy": "incomplete", "ashby/after-busy": "new"}
	if got := candidateStatuses(t, db); !reflect.DeepEqual(got, want) {
		t.Errorf("statuses = %v, want %v", got, want)
	}
}

func TestRun_OldestFirstAtMostMaxBoardsPerRun(t *testing.T) {
	for maxBoards, want := range map[int]struct{ lever, ashby []string }{
		0: {nil, nil},
		2: {[]string{"first"}, []string{"second"}}, // 2 in all, not 2 per ATS
		9: {[]string{"first", "third"}, []string{"second"}},
	} {
		db := newTestDB(t)
		addCandidates(t, db, "lever/first", "ashby/second", "lever/third")
		lever, ashby := &fakeATS{}, &fakeATS{}
		cfg := testConfig(map[string]source.Source{"lever": lever, "ashby": ashby})
		cfg.MaxBoardsPerRun = maxBoards

		mustRun(t, t.Context(), db, cfg, runNow)
		if !slices.Equal(lever.slugs(), want.lever) || !slices.Equal(ashby.slugs(), want.ashby) {
			t.Errorf("at most %d boards: asked %q and %q, want %q and %q", maxBoards, lever.slugs(), ashby.slugs(), want.lever, want.ashby)
		}
	}
}

// The first run leaves a no_match (again after 240 h) and an incomplete board
// (again after 24 h).
func TestRun_ASecondRunVetsNoBoardWhoseDateIsInTheFuture(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/none", "lever/down")
	lever := &fakeATS{errs: map[string]error{"down": fmt.Errorf("status 500")}}
	cfg := testConfig(map[string]source.Source{"lever": lever})
	mustRun(t, t.Context(), db, cfg, runNow)

	for _, later := range []struct {
		after time.Duration
		want  []string
	}{
		{time.Hour, nil},
		{24*time.Hour - time.Second, nil},
		{24 * time.Hour, []string{"down"}},
	} {
		lever.requests = nil
		mustRun(t, t.Context(), db, cfg, runNow.Add(later.after))
		if got := lever.slugs(); !slices.Equal(got, later.want) {
			t.Errorf("run %v after the first: asked %q, want %q", later.after, got, later.want)
		}
	}
}

// ---------------------------------------------------------------------------
// 2. One worker per ATS, and the pauses
// ---------------------------------------------------------------------------

func TestRun_OneBoardAtATimePerATSAndTheATSsOverlap(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/a", "ashby/a", "lever/b", "ashby/b", "lever/c", "ashby/c")
	synctest.Test(t, func(t *testing.T) {
		lever, ashby := &fakeATS{answerTime: time.Second}, &fakeATS{answerTime: time.Second}
		start := time.Now()
		mustRun(t, t.Context(), db, testConfig(map[string]source.Source{"lever": lever, "ashby": ashby}), runNow)

		for name, ats := range map[string]*fakeATS{"lever": lever, "ashby": ashby} {
			if got, want := ats.slugs(), []string{"a", "b", "c"}; !slices.Equal(got, want) {
				t.Fatalf("%s: asked %q, want %q", name, got, want)
			}
			for i := 1; i < len(ats.requests); i++ {
				if ats.requests[i].sentAt.Before(ats.requests[i-1].doneAt) {
					t.Errorf("%s: board %d was asked before board %d had answered", name, i+1, i)
				}
			}
		}
		// One after the other: 6 s. A little over 3 s when SQLite waits for a lock.
		if took := time.Since(start); took >= 4*time.Second {
			t.Errorf("2 ATSs with 3 boards of 1 s took %v, want about 3s: at the same time", took)
		}
	})
}

func TestRun_PausesBeforeEveryRequestButTheFirst(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/a", "lever/b", "lever/c")
	synctest.Test(t, func(t *testing.T) {
		lever := &fakeATS{}
		cfg := testConfig(map[string]source.Source{"lever": lever})
		cfg.RequestDelay, cfg.RequestJitter = 5*time.Second, 2*time.Second
		start := time.Now()
		mustRun(t, t.Context(), db, cfg, runNow)

		if waited := lever.requests[0].sentAt.Sub(start); waited != 0 {
			t.Errorf("the first request waited %v, want no pause", waited)
		}
		for i := 1; i < len(lever.requests); i++ {
			if gap := lever.requests[i].sentAt.Sub(lever.requests[i-1].doneAt); gap < 5*time.Second || gap > 7*time.Second {
				t.Errorf("request %d came %v after the answer before it, want 5s to 7s", i+1, gap)
			}
		}
		if took := time.Since(start); took <= 10*time.Second {
			t.Errorf("3 requests took %v, want more than 2 times 5s: request_jitter adds a random part", took)
		}
	})
}

// ---------------------------------------------------------------------------
// 3. A 429
// ---------------------------------------------------------------------------

func TestRun_A429StopsItsHostForTheRun(t *testing.T) {
	boards := []string{"workday/acme/one", "workday/acme/two", "workday/globex/one", "workday/globex/two"}
	busy := fakeATS{errs: map[string]error{"acme/one": errRateLimited}}
	for _, test := range []struct {
		name        string
		client      source.Source
		wantUnasked []string
	}{
		{"one host for all boards", &fakeATS{errs: busy.errs}, []string{"workday/acme/two", "workday/globex/one", "workday/globex/two"}},
		{"a host per board, like Workday", &hostPerBoardATS{fakeATS{errs: busy.errs}}, []string{"workday/acme/two"}},
		{"a pool per site, like JSON-LD", &siteATS{fakeATS{errs: busy.errs}}, []string{"workday/acme/two"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := newTestDB(t)
			addCandidates(t, db, boards...)

			summary := mustRun(t, t.Context(), db, testConfig(map[string]source.Source{"workday": test.client}), runNow)

			want := map[string]string{}
			for _, board := range boards {
				want[board] = "no_match"
				if slices.Contains(test.wantUnasked, board) {
					want[board] = "new"
				}
			}
			want["workday/acme/one"] = "incomplete"
			if got := candidateStatuses(t, db); !reflect.DeepEqual(got, want) {
				t.Errorf("statuses = %v\nwant       %v", got, want)
			}
			if summary.StoppedHosts != 1 || summary.Vetted != len(boards)-len(test.wantUnasked) {
				t.Errorf("summary = %v, want 1 stopped host and %d vetted boards", summary, len(boards)-len(test.wantUnasked))
			}
		})
	}
}

// The boards of the busy host were found first, and there are more of them than
// the cap: in every run they would keep the others waiting.
func TestRun_ABoardLeftOutAfterA429DoesNotUseUpTheCap(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/a", "lever/b", "lever/c", "lever/d", "ashby/e", "ashby/f", "ashby/g")
	synctest.Test(t, func(t *testing.T) {
		lever, ashby := &fakeATS{errs: map[string]error{"a": errRateLimited}}, &fakeATS{}
		cfg := testConfig(map[string]source.Source{"lever": lever, "ashby": ashby})
		cfg.MaxBoardsPerRun, cfg.RequestDelay = 3, time.Minute

		summary := mustRun(t, t.Context(), db, cfg, runNow)

		if got, want := lever.slugs(), []string{"a"}; !slices.Equal(got, want) {
			t.Errorf("asked the busy ATS for %q, want %q", got, want)
		}
		if got, want := ashby.slugs(), []string{"e", "f"}; !slices.Equal(got, want) {
			t.Fatalf("asked the other ATS for %q, want %q: 3 boards in all", got, want)
		}
		if gap := ashby.requests[1].sentAt.Sub(ashby.requests[0].doneAt); gap < time.Minute {
			t.Errorf("the second ashby board was asked %v after the first, want the pause of 1m", gap)
		}
		if summary.Vetted != 3 || summary.StoppedHosts != 1 {
			t.Errorf("summary = %v, want 3 vetted boards and 1 stopped host", summary)
		}
	})
}

// Round 1 is acme/one (429) and acme/two (left out), round 2 is globex/one.
func TestRun_PausesBetweenTwoRounds(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "workday/acme/one", "workday/acme/two", "workday/globex/one")
	synctest.Test(t, func(t *testing.T) {
		workday := &hostPerBoardATS{fakeATS{errs: map[string]error{"acme/one": errRateLimited}}}
		cfg := testConfig(map[string]source.Source{"workday": workday})
		cfg.MaxBoardsPerRun, cfg.RequestDelay = 2, time.Minute

		mustRun(t, t.Context(), db, cfg, runNow)

		if got, want := workday.slugs(), []string{"acme/one", "globex/one"}; !slices.Equal(got, want) {
			t.Fatalf("asked %q, want %q", got, want)
		}
		if gap := workday.requests[1].sentAt.Sub(workday.requests[0].doneAt); gap != time.Minute {
			t.Errorf("round 2 began %v after the last answer, want the pause of 1m", gap)
		}
	})
}

// ---------------------------------------------------------------------------
// 4. The poll
// ---------------------------------------------------------------------------

// holdLock takes the lock of path as the flock of poll.sh does, until release.
func holdLock(t *testing.T, path string) (release func()) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// Not LOCK_NB: another worker may look at the lock in this moment.
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("the test cannot take the poll lock: %v", err)
	}
	return func() { file.Close() }
}

// A poll runs when the run begins, and a second one begins during the first
// request of board a: that request ends, and the second one waits.
func TestRun_NoRequestStartsWhileThePollRuns(t *testing.T) {
	logOutput := captureLog(t)
	db := newTestDB(t)
	addCandidates(t, db, "lever/a", "ashby/a")
	lockPath := filepath.Join(t.TempDir(), "poll.lock")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		release := holdLock(t, lockPath)
		time.AfterFunc(65*time.Second, release)
		lever, ashby := &fakeATS{answerTime: time.Second, hasTwoPages: true}, &fakeATS{}
		lever.onRequest = func(string) {
			if len(lever.requests) == 0 {
				time.AfterFunc(45*time.Second, holdLock(t, lockPath))
			}
		}
		cfg := testConfig(map[string]source.Source{"lever": lever, "ashby": ashby})
		cfg.PollLock, cfg.PollWait = lockPath, 20*time.Second
		cfg.Vet.FetchTimeout = 10 * time.Second // shorter than the wait for the poll

		mustRun(t, t.Context(), db, cfg, runNow)

		// The lock is looked at every 20 s: 0, 20, 40, 60, 80 s. It is free at
		// 65 s. From 80 to 125 s the second poll holds it: 81, 101, 121, 141 s.
		for i, want := range []time.Duration{80 * time.Second, 141 * time.Second} {
			if got := lever.requests[i].sentAt.Sub(start); got != want {
				t.Errorf("lever request %d went out after %v, want %v", i+1, got, want)
			}
		}
		if got := ashby.requests[0].sentAt.Sub(start); got < 65*time.Second {
			t.Errorf("the ashby request went out after %v, while the first poll ran", got)
		}
	})
	if got := candidateStatuses(t, db); got["lever/a"] != "no_match" || got["ashby/a"] != "no_match" {
		t.Errorf("statuses = %v, want both no_match: the wait is not the board's fault", got)
	}
	if !strings.Contains(logOutput.String(), "a poll is running") {
		t.Errorf("the log does not say why the run waits:\n%s", logOutput)
	}
}

func TestRun_EmptyPollLockSwitchesTheCheckOff(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/a")
	defer holdLock(t, filepath.Join(t.TempDir(), "poll.lock"))()
	cfg := testConfig(map[string]source.Source{"lever": &fakeATS{}})
	cfg.PollLock, cfg.PollWait = "", time.Hour

	if summary := mustRun(t, t.Context(), db, cfg, runNow); summary.Vetted != 1 {
		t.Errorf("summary = %v, want 1 vetted board", summary)
	}
}

// Without the file the run goes on, but a wrong path must not stay unseen.
func TestRun_AMissingPollLockFileIsLogged(t *testing.T) {
	logOutput := captureLog(t)
	db := newTestDB(t)
	addCandidates(t, db, "lever/a")
	cfg := testConfig(map[string]source.Source{"lever": &fakeATS{}})
	cfg.PollLock, cfg.PollWait = filepath.Join(t.TempDir(), "pol.lock"), time.Hour

	if summary := mustRun(t, t.Context(), db, cfg, runNow); summary.Vetted != 1 {
		t.Errorf("summary = %v, want 1 vetted board", summary)
	}
	if !strings.Contains(logOutput.String(), cfg.PollLock) {
		t.Errorf("the log does not name the missing file:\n%s", logOutput)
	}
}

// "a file, then /poll.lock" is no missing file: it cannot be read.
func TestRun_APollLockThatCannotBeRead(t *testing.T) {
	notAFolder := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notAFolder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	db := newTestDB(t)
	addCandidates(t, db, "lever/a")
	lever := &fakeATS{}
	cfg := testConfig(map[string]source.Source{"lever": lever})
	cfg.PollLock, cfg.PollWait = filepath.Join(notAFolder, "poll.lock"), time.Second

	if _, err := Run(t.Context(), db, cfg, runNow); err == nil || !strings.Contains(err.Error(), cfg.PollLock) {
		t.Errorf("err = %v, want one that names %s", err, cfg.PollLock)
	}
	if len(lever.requests) != 0 {
		t.Errorf("%d requests were sent, want none", len(lever.requests))
	}

	synctest.Test(t, func(t *testing.T) { // the lock breaks later, during the run
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		lock := &pollLock{path: cfg.PollLock, wait: cfg.PollWait}
		if err := lock.WaitUntilOpen(ctx); err == nil {
			t.Error("the gate opened, want it closed while nobody knows whether a poll runs")
		}
	})
}

// Two workers look at the lock in the same moment: no poll is running.
func TestPollLock_AnotherLookIsNoPoll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "poll.lock")
	holdLock(t, path)()
	otherWorker, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer otherWorker.Close()
	if err := syscall.Flock(int(otherWorker.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}

	if isHeld, err := (&pollLock{path: path}).isHeld(); isHeld || err != nil {
		t.Errorf("isHeld = %v, %v; want false", isHeld, err)
	}
}

// ---------------------------------------------------------------------------
// 5. Stop, a changed status, and a broken database
// ---------------------------------------------------------------------------

// Board a was incomplete before: the cancelled vet must not touch its row.
func TestRun_ACancelledRunSavesNoHalfResult(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/a", "lever/b", "ashby/a")
	lever := &fakeATS{errs: map[string]error{"a": fmt.Errorf("status 500")}}
	ashby := &fakeATS{}
	cfg := testConfig(map[string]source.Source{"lever": lever})
	cfg.MaxBoardsPerRun = 1
	mustRun(t, t.Context(), db, cfg, runNow)
	before, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil || before.Status != store.CandidateIncomplete {
		t.Fatalf("board a = %+v, %v; want it incomplete", before, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lever.errs, lever.titles = nil, map[string][]string{"a": {"Zorb Lead", "Zorb Engineer"}}
	lever.onRequest = func(string) { cancel() } // Ctrl-C while board a answers
	ashby.onRequest = func(string) { <-ctx.Done() }
	lever.requests = nil
	cfg = testConfig(map[string]source.Source{"lever": lever, "ashby": ashby})
	summary := mustRun(t, ctx, db, cfg, runNow.Add(48*time.Hour))

	if summary != (Summary{}) {
		t.Errorf("summary = %v, want nothing vetted", summary)
	}
	if got, want := lever.slugs(), []string{"a"}; !slices.Equal(got, want) {
		t.Errorf("asked %q, want only %q: no new candidate after the cancel", got, want)
	}
	after, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Errorf("board a = %+v, %v\nwant its old row %+v", after, err, before)
	}
	if got := candidateStatuses(t, db); got["lever/b"] != "new" || got["ashby/a"] != "new" {
		t.Errorf("statuses = %v, want lever/b and ashby/a still new", got)
	}

	// ctx is cancelled already: a stop before the first board is no error.
	if summary := mustRun(t, ctx, db, cfg, runNow.Add(48*time.Hour)); summary != (Summary{}) {
		t.Errorf("summary = %v, want nothing vetted", summary)
	}
}

func TestRun_ACancelEndsTheWaitForThePollAtOnce(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/a")
	lockPath := filepath.Join(t.TempDir(), "poll.lock")
	defer holdLock(t, lockPath)()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(time.Minute, cancel)
		cfg := testConfig(map[string]source.Source{"lever": &fakeATS{}})
		cfg.PollLock, cfg.PollWait = lockPath, time.Hour
		start := time.Now()
		mustRun(t, ctx, db, cfg, runNow)
		if took := time.Since(start); took != time.Minute {
			t.Errorf("the run ended after %v, want 1m: with the cancel", took)
		}
	})
	if got := candidateStatuses(t, db)["lever/a"]; got != "new" {
		t.Errorf("status = %q, want it still new", got)
	}
}

// The owner decided on board a while it was vetted: that counts, and the
// worker goes on.
func TestRun_ABoardWhoseStatusChangedIsPassedOver(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/a", "lever/b")
	lever := &fakeATS{onRequest: func(slug string) {
		if _, err := db.Exec(`UPDATE candidates SET status = 'skipped' WHERE slug = 'a'`); err != nil {
			t.Error(err)
		}
	}}

	summary := mustRun(t, t.Context(), db, testConfig(map[string]source.Source{"lever": lever}), runNow)

	want := map[string]string{"lever/a": "skipped", "lever/b": "no_match"}
	if got := candidateStatuses(t, db); !reflect.DeepEqual(got, want) || summary.Vetted != 1 {
		t.Errorf("statuses = %v, summary = %v; want %v and 1 vetted board", got, summary, want)
	}
}

func TestRun_ABoardWithoutASavedResultCountsForTheCap(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/a", "lever/b", "lever/c")
	lever := &fakeATS{onRequest: func(slug string) {
		if _, err := db.Exec(`UPDATE candidates SET status = 'skipped' WHERE slug = ?`, slug); err != nil {
			t.Error(err)
		}
	}}
	cfg := testConfig(map[string]source.Source{"lever": lever})
	cfg.MaxBoardsPerRun = 2

	mustRun(t, t.Context(), db, cfg, runNow)
	if got, want := lever.slugs(), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Errorf("asked %q, want %q", got, want)
	}
}

// Asking board after board without saving anything would only cost requests.
func TestRun_ADatabaseErrorStopsTheWorker(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/a", "lever/b")
	lever := &fakeATS{onRequest: func(string) { db.Close() }}

	summary, err := Run(t.Context(), db, testConfig(map[string]source.Source{"lever": lever}), runNow)

	if err == nil || !strings.Contains(err.Error(), "save vet result of candidate 1") {
		t.Errorf("err = %v, want the failed save of candidate 1", err)
	}
	if summary.Vetted != 0 || len(lever.requests) != 1 {
		t.Errorf("summary = %v after %d requests, want nothing vetted and 1 request", summary, len(lever.requests))
	}
}
