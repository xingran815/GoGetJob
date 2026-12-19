package main

// Tests for runPoll: one poll run = load word lists, fetch + save, pre-filter.
//
// Rules these tests check:
//   - Normal run: a job the word lists drop ends in 'filtered_out' with a
//     reason, a job they keep ends in 'detailed'.
//   - Word list file missing: not an error; jobs are saved and stay 'new'.
//   - Word list file empty or with an unknown key: error, and no fetch at all.
//   - One company's save fails: the error wraps errSavesFailed and names the
//     company; the jobs of the other companies are still pre-filtered.
//   - The pre-filter fails: its error is returned, the jobs stay 'new'.
//   - The detail stage runs even without word lists: a job already 'kept' by
//     an earlier poll, on a source with no detail support, becomes 'detailed'.
//   - The detail stage uses the word lists: an employment type or place
//     that only the detail brings can still drop the job.
//
// All companies, titles and places here are made up. No network: the ATS
// is played by fakeSource.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/poller"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// Pipeline states, as stored in applications.state.
const (
	stateNew         = "new"
	stateKept        = "kept"
	stateDetailed    = "detailed"
	stateFilteredOut = "filtered_out"
	stateScored      = "scored"
	stateNotified    = "notified"
)

// fakeATS is the companies.ats value that fakeSource answers for.
const fakeATS = "greenhouse"

// wordLists drops recruiters by title and keeps everything else. // made up
const wordLists = `
title_drop: [recruiter]
location:
  keep: [remote]
  drop_unless_remote: [freedonia]
`

// Two jobs for one board: the word lists drop the first and keep the second.
var (
	droppedJob = source.Job{ // made up
		SourceJobID: "1",
		Title:       "Recruiter, Data Center Operations",
		Location:    "Remote",
		URL:         "https://example.com/jobs/1",
		Description: "Hire people.",
	}
	keptJob = source.Job{ // made up
		SourceJobID: "2",
		Title:       "HPC Engineer",
		Location:    "Remote",
		URL:         "https://example.com/jobs/2",
		Description: "Build GPU clusters.",
	}
)

// fakeSource plays an ATS: per company slug it returns fixed jobs, and it
// counts every Fetch call. Safe for concurrent use.
type fakeSource struct {
	mu         sync.Mutex
	jobsBySlug map[string][]source.Job
	fetchCount int // Fetch calls so far, over all slugs
}

func newFakeSource() *fakeSource {
	return &fakeSource{jobsBySlug: map[string][]source.Job{}}
}

// Name is the ATS name this source answers for.
func (f *fakeSource) Name() string { return fakeATS }

// Fetch returns the jobs set for slug; an unknown slug is an empty board.
func (f *fakeSource) Fetch(_ context.Context, slug string) ([]source.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetchCount++
	return f.jobsBySlug[slug], nil
}

// setJobs makes the board of slug return these jobs.
func (f *fakeSource) setJobs(slug string, jobs ...source.Job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobsBySlug[slug] = jobs
}

// fetches returns how many times Fetch was called.
func (f *fakeSource) fetches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetchCount
}

// newTestDB returns a migrated, empty DB in a temp folder.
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

// addCompany inserts an active company on the fake ATS and returns companies.id.
func addCompany(t *testing.T, db *sql.DB, slug string) int64 {
	t.Helper()
	res, err := db.Exec(`
		INSERT INTO companies (name, ats, ats_slug, active)
		VALUES (?, ?, ?, 1)`,
		slug, fakeATS, slug)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// newTestPoller returns a Poller that fetches every company from fake.
func newTestPoller(db *sql.DB, fake *fakeSource) *poller.Poller {
	return poller.New(db, map[string]source.Source{fakeATS: fake},
		poller.Config{WorkersPerATS: 2, FetchTimeout: time.Second})
}

// testDetailConfig is the detail stage's config for a test run: the same
// fake the poller fetches from. fakeSource has no FetchDetail, so the
// stage makes no request.
func testDetailConfig(fake *fakeSource) match.DetailConfig {
	return match.DetailConfig{
		Sources:        map[string]source.Source{fakeATS: fake},
		MaxPerRun:      10,
		RequestTimeout: time.Second,
	}
}

// writeWordLists writes content as a word list file and returns its path.
func writeWordLists(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prefilter.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// captureLog sends the standard logger's output to a buffer for this test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

// stageRow is the part of an applications row that the pre-filter writes.
type stageRow struct {
	State  string
	Reason sql.NullString
}

// getStage reads the applications row of one fetched job.
func getStage(t *testing.T, db *sql.DB, companyID int64, sourceJobID string) stageRow {
	t.Helper()
	var row stageRow
	err := db.QueryRow(`
		SELECT applications.state, applications.reason
		FROM applications
		JOIN jobs ON jobs.id = applications.job_id
		WHERE jobs.company_id = ? AND jobs.source_job_id = ?`,
		companyID, sourceJobID).
		Scan(&row.State, &row.Reason)
	if err != nil {
		t.Fatalf("applications row of job %d/%s: %v", companyID, sourceJobID, err)
	}
	return row
}

// countJobs returns the number of rows in the jobs table.
func countJobs(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// ---------------------------------------------------------------------------
// 1. Normal run
// ---------------------------------------------------------------------------

func TestRunPoll_FetchedJobsArePrefiltered(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", droppedJob, keptJob)
	captureLog(t)

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake), match.ScoreConfig{}, match.NotifyConfig{})
	if err != nil {
		t.Fatalf("runPoll: %v", err)
	}

	t.Run("a job the word lists drop is filtered_out with a reason", func(t *testing.T) {
		row := getStage(t, db, exampleCo, droppedJob.SourceJobID)
		if row.State != stateFilteredOut {
			t.Errorf("state = %q, want %q", row.State, stateFilteredOut)
		}
		if !strings.HasPrefix(row.Reason.String, "title:") {
			t.Errorf("reason = %v, want it to start with %q", row.Reason, "title:")
		}
	})

	t.Run("a job the word lists keep is detailed with no reason", func(t *testing.T) {
		row := getStage(t, db, exampleCo, keptJob.SourceJobID)
		if row.State != stateDetailed {
			t.Errorf("state = %q, want %q", row.State, stateDetailed)
		}
		if row.Reason.Valid {
			t.Errorf("reason = %q, want NULL", row.Reason.String)
		}
	})
}

// ---------------------------------------------------------------------------
// 2. Word list file missing: skip the pre-filter, not an error
// ---------------------------------------------------------------------------

func TestRunPoll_MissingWordListFileSkipsThePrefilter(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", droppedJob, keptJob)
	logOutput := captureLog(t)
	missingPath := filepath.Join(t.TempDir(), "none.yaml")

	if err := runPoll(context.Background(), db, newTestPoller(db, fake), missingPath, testDetailConfig(fake), match.ScoreConfig{}, match.NotifyConfig{}); err != nil {
		t.Fatalf("runPoll: err = %v, want nil (a missing file is not an error)", err)
	}

	t.Run("jobs are saved and stay new", func(t *testing.T) {
		for _, job := range []source.Job{droppedJob, keptJob} {
			if row := getStage(t, db, exampleCo, job.SourceJobID); row.State != stateNew || row.Reason.Valid {
				t.Errorf("job %s: state %q, reason %v, want %q and NULL",
					job.SourceJobID, row.State, row.Reason, stateNew)
			}
		}
	})

	t.Run("the log says the prefilter was skipped", func(t *testing.T) {
		want := "match: prefilter skipped"
		if out := logOutput.String(); !strings.Contains(out, want) || !strings.Contains(out, missingPath) {
			t.Errorf("log is missing %q with the path %s\nlog:\n%s", want, missingPath, out)
		}
	})
}

// ---------------------------------------------------------------------------
// 3. Unusable word list file: stop before any fetch
// ---------------------------------------------------------------------------

// With empty lists every job would be kept, and a typo in a key would
// silently switch a rule off. Both must stop the run before it fetches.
func TestRunPoll_UnusableWordListFileStopsBeforeAnyFetch(t *testing.T) {
	for name, content := range map[string]string{
		"file with only comments":  "# nothing yet\n",
		"file with an unknown key": "title_dropp: [recruiter]\n",
	} {
		t.Run(name, func(t *testing.T) {
			db := newTestDB(t)
			addCompany(t, db, "exampleco")
			fake := newFakeSource()
			fake.setJobs("exampleco", droppedJob, keptJob)
			captureLog(t)

			err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, content), testDetailConfig(fake), match.ScoreConfig{}, match.NotifyConfig{})
			if err == nil {
				t.Fatal("runPoll: err = nil, want an error about the word list file")
			}
			if errors.Is(err, errSavesFailed) {
				t.Errorf("err = %v, want a word list error, not errSavesFailed", err)
			}

			if fetchCount := fake.fetches(); fetchCount != 0 {
				t.Errorf("source was asked to fetch %d times, want 0", fetchCount)
			}
			if jobCount := countJobs(t, db); jobCount != 0 {
				t.Errorf("%d jobs saved, want 0", jobCount)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. One company's save fails: the others are still pre-filtered
// ---------------------------------------------------------------------------

func TestRunPoll_FailedSaveStillPrefiltersTheOtherCompanies(t *testing.T) {
	db := newTestDB(t)
	brokenCo := addCompany(t, db, "brokenco")
	healthyCo := addCompany(t, db, "healthyco")
	fake := newFakeSource()
	fake.setJobs("brokenco", keptJob)
	fake.setJobs("healthyco", droppedJob, keptJob)
	captureLog(t)

	// Make every job insert of brokenco fail, so its save is rolled back.
	if _, err := db.Exec(fmt.Sprintf(`
		CREATE TRIGGER fail_brokenco_save BEFORE INSERT ON jobs
		WHEN NEW.company_id = %d
		BEGIN SELECT RAISE(ABORT, 'test: insert refused'); END`, brokenCo)); err != nil {
		t.Fatal(err)
	}

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake), match.ScoreConfig{}, match.NotifyConfig{})

	t.Run("the error wraps errSavesFailed", func(t *testing.T) {
		if !errors.Is(err, errSavesFailed) {
			t.Fatalf("err = %v, want it to wrap errSavesFailed", err)
		}
	})

	t.Run("the error names the failed company", func(t *testing.T) {
		if err == nil || !strings.Contains(err.Error(), fakeATS+"/brokenco") {
			t.Errorf("err = %v, want it to name %s/brokenco", err, fakeATS)
		}
		if err != nil && strings.Contains(err.Error(), "healthyco") {
			t.Errorf("err = %v, want it to leave out the saved company healthyco", err)
		}
	})

	t.Run("the error says how to skip the company", func(t *testing.T) {
		if err == nil || !strings.Contains(err.Error(), "gogetjob company deactivate <id>") {
			t.Errorf("err = %v, want it to name `gogetjob company deactivate <id>`", err)
		}
	})

	t.Run("the failed company has no jobs", func(t *testing.T) {
		var jobCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE company_id = ?`, brokenCo).Scan(&jobCount); err != nil {
			t.Fatal(err)
		}
		if jobCount != 0 {
			t.Errorf("brokenco has %d jobs, want 0 (save rolled back)", jobCount)
		}
	})

	t.Run("the other company's jobs are pre-filtered, not left new", func(t *testing.T) {
		if row := getStage(t, db, healthyCo, droppedJob.SourceJobID); row.State != stateFilteredOut {
			t.Errorf("dropped job: state = %q, want %q", row.State, stateFilteredOut)
		}
		if row := getStage(t, db, healthyCo, keptJob.SourceJobID); row.State != stateDetailed {
			t.Errorf("kept job: state = %q, want %q", row.State, stateDetailed)
		}
	})
}

// ---------------------------------------------------------------------------
// 5. The pre-filter itself fails
// ---------------------------------------------------------------------------

// A pre-filter that cannot write is an error of the run, but not a failed
// save: the jobs are in the DB and wait in state 'new' for the next run.
func TestRunPoll_FailedPrefilterReturnsItsErrorAndJobsStayNew(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", droppedJob, keptJob)
	captureLog(t)

	// The poller inserts applications rows; only the pre-filter updates them.
	const refused = "test: update refused"
	if _, err := db.Exec(`
		CREATE TRIGGER fail_prefilter_write BEFORE UPDATE ON applications
		BEGIN SELECT RAISE(ABORT, '` + refused + `'); END`); err != nil {
		t.Fatal(err)
	}

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake), match.ScoreConfig{}, match.NotifyConfig{})
	if err == nil || !strings.Contains(err.Error(), refused) {
		t.Fatalf("err = %v, want the pre-filter's error %q", err, refused)
	}
	if errors.Is(err, errSavesFailed) {
		t.Errorf("err = %v, want no errSavesFailed: every company was saved", err)
	}

	for _, job := range []source.Job{droppedJob, keptJob} {
		if row := getStage(t, db, exampleCo, job.SourceJobID); row.State != stateNew {
			t.Errorf("job %s: state = %q, want %q (pre-filter rolled back)", job.SourceJobID, row.State, stateNew)
		}
	}
}

// A failed pre-filter must not stop the detail stage: a job kept by an
// earlier poll still moves on, and the run still reports the pre-filter's
// error.
func TestRunPoll_FailedPrefilterStillRunsTheDetailStage(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	captureLog(t)
	missingPath := filepath.Join(t.TempDir(), "none.yaml")

	// Poll 1 saves the job. Then act as if an earlier poll had kept it, and
	// add a second job that is still new, so the pre-filter has work to do.
	if err := runPoll(context.Background(), db, newTestPoller(db, fake), missingPath, testDetailConfig(fake), match.ScoreConfig{}, match.NotifyConfig{}); err != nil {
		t.Fatalf("first runPoll: %v", err)
	}
	if _, err := db.Exec(`UPDATE applications SET state = ?`, stateKept); err != nil {
		t.Fatal(err)
	}
	fake.setJobs("exampleco", keptJob, droppedJob)

	// Only the pre-filter's writes are refused: it is the one stage that
	// writes 'filtered_out'. The detail stage writes 'detailed'.
	const refused = "test: pre-filter write refused"
	if _, err := db.Exec(`
		CREATE TRIGGER fail_prefilter_write BEFORE UPDATE ON applications
		WHEN NEW.state = 'filtered_out'
		BEGIN SELECT RAISE(ABORT, '` + refused + `'); END`); err != nil {
		t.Fatal(err)
	}

	// The clock is 30 minutes later, so the kept job does not look changed
	// (see TestRunPoll_KeptJobsBecomeDetailed_EvenWithoutWordLists).
	laterPoller := poller.New(db, map[string]source.Source{fakeATS: fake}, poller.Config{
		WorkersPerATS: 2, FetchTimeout: time.Second,
		Now: func() time.Time { return time.Now().Add(30 * time.Minute) },
	})
	err := runPoll(context.Background(), db, laterPoller, writeWordLists(t, wordLists), testDetailConfig(fake), match.ScoreConfig{}, match.NotifyConfig{})

	if err == nil || !strings.Contains(err.Error(), refused) {
		t.Errorf("err = %v, want the pre-filter's error %q", err, refused)
	}
	if row := getStage(t, db, exampleCo, droppedJob.SourceJobID); row.State != stateNew {
		t.Errorf("new job: state = %q, want %q (pre-filter rolled back)", row.State, stateNew)
	}
	if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateDetailed {
		t.Errorf("kept job: state = %q, want %q (the detail stage must still run)", row.State, stateDetailed)
	}
}

// ---------------------------------------------------------------------------
// 6. The detail stage runs even when the pre-filter is skipped
// ---------------------------------------------------------------------------

// Jobs kept by an earlier poll may still be waiting for the detail stage
// (a cap, a rate limit). A missing word list file must not leave them there.
func TestRunPoll_KeptJobsBecomeDetailed_EvenWithoutWordLists(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	captureLog(t)
	missingPath := filepath.Join(t.TempDir(), "none.yaml")

	// Poll 1 saves the job (no word lists: it stays new). Then act as if an
	// earlier poll with word lists had kept it.
	if err := runPoll(context.Background(), db, newTestPoller(db, fake), missingPath, testDetailConfig(fake), match.ScoreConfig{}, match.NotifyConfig{}); err != nil {
		t.Fatalf("first runPoll: %v", err)
	}
	if _, err := db.Exec(`UPDATE applications SET state = ?`, stateKept); err != nil {
		t.Fatal(err)
	}

	// Poll 2 sees the same job again: its content is unchanged, so it stays kept.
	// Its clock is 30 minutes later: the upsert reads "content changed in
	// this run" from content_changed_at == now, and two polls in the same
	// second would look like a change.
	laterPoller := poller.New(db, map[string]source.Source{fakeATS: fake}, poller.Config{
		WorkersPerATS: 2, FetchTimeout: time.Second,
		Now: func() time.Time { return time.Now().Add(30 * time.Minute) },
	})
	if err := runPoll(context.Background(), db, laterPoller, missingPath, testDetailConfig(fake), match.ScoreConfig{}, match.NotifyConfig{}); err != nil {
		t.Fatalf("second runPoll: err = %v, want nil", err)
	}

	// fakeSource has no detail support, so the job needs no request.
	if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateDetailed {
		t.Errorf("state = %q, want %q (kept, no detail request needed)", row.State, stateDetailed)
	}
}

// ---------------------------------------------------------------------------
// 7. The detail stage judges with the same word lists as the pre-filter
// ---------------------------------------------------------------------------

// fakeDetailSource is a fakeSource with a detail: per job id a fixed Detail.
type fakeDetailSource struct {
	*fakeSource
	detailByJobID map[string]source.Detail
}

// FetchDetail returns the Detail set for the job; an unknown job is gone.
func (f *fakeDetailSource) FetchDetail(_ context.Context, _ string, ref source.JobRef) (source.Detail, error) {
	detail, ok := f.detailByJobID[ref.SourceJobID]
	if !ok {
		return source.Detail{}, source.ErrNotFound
	}
	return detail, nil
}

// A list without employment type or real place lets the pre-filter keep
// a job; the detail then brings them. runPoll hands the word lists to the
// detail stage, so that stage drops the job the pre-filter would have.
func TestRunPoll_DetailStageDropsWithTheWordLists(t *testing.T) {
	const detailWordLists = `
employment_type_drop: [intern]
location:
  keep: [remote]
  drop_unless_remote: [freedonia]
` // made up
	internJob := source.Job{SourceJobID: "3", Title: "HPC Engineer", Location: "Remote", URL: "https://example.com/jobs/3"} // made up
	movedJob := source.Job{SourceJobID: "4", Title: "HPC Engineer", Location: "Remote", URL: "https://example.com/jobs/4"}  // made up

	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := &fakeDetailSource{
		fakeSource: newFakeSource(),
		detailByJobID: map[string]source.Detail{
			internJob.SourceJobID: {Description: "Learn GPU clusters.", EmploymentType: "Intern"},
			movedJob.SourceJobID:  {Description: "Build GPU clusters.", Location: "Freedonia City, Freedonia"},
		},
	}
	fake.setJobs("exampleco", internJob, movedJob)
	sources := map[string]source.Source{fakeATS: fake}
	detailCfg := testDetailConfig(fake.fakeSource)
	detailCfg.Sources = sources
	captureLog(t)

	poll := poller.New(db, sources, poller.Config{WorkersPerATS: 2, FetchTimeout: time.Second})
	if err := runPoll(context.Background(), db, poll, writeWordLists(t, detailWordLists), detailCfg, match.ScoreConfig{}, match.NotifyConfig{}); err != nil {
		t.Fatalf("runPoll: %v", err)
	}

	tests := []struct {
		name       string
		job        source.Job
		wantReason string
	}{
		{"employment type from the detail is judged", internJob, "employment_type: intern"},
		{"location from the detail is judged", movedJob, "location: freedonia"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			row := getStage(t, db, exampleCo, tc.job.SourceJobID)
			if row.State != stateFilteredOut || row.Reason.String != tc.wantReason {
				t.Errorf("state, reason = %q, %q; want %q, %q", row.State, row.Reason.String, stateFilteredOut, tc.wantReason)
			}
		})
	}
}
