package match

// Failing tests for issue #9: the detail stage (temp DB, fake sources).
// You write the stage, then connect it in adapter_test.go.
//
// The stage looks at every job in state 'kept' that is still listed
// (delisted_at IS NULL), in jobs.id order. Rules these tests check:
//
//   - A source without detail support: no request, state 'detailed',
//     description untouched, state_changed_at = now.
//   - A source with detail support, detail missing (detail_fetched_at NULL)
//     or old (older than content_changed_at): one request with the company's
//     slug and the job's source_job_id and url; it has its own deadline.
//     Success → description and detail_fetched_at (= now) saved, state
//     'detailed', state_changed_at = now, attempts 0, error NULL.
//   - Detail fresh (detail_fetched_at >= content_changed_at, equal counts
//     as fresh): no request, state 'detailed'.
//   - A second run makes no request.
//   - Request fails (also ErrNotFound): the job stays 'kept', attempts + 1,
//     error saved; description, detail_fetched_at and state_changed_at stay.
//   - A job with attempts >= 3 and a request to make: no request, row
//     unchanged ("stuck").
//   - After a later success: attempts 0, error NULL.
//   - ErrRateLimited: the row is left exactly as it is, and the stage makes
//     no more requests to that ATS in this run. Other ATSs go on. The request
//     counts against the cap.
//   - At most maxRequests requests per run, in jobs.id order. Jobs that need
//     no request (no detail support, or fresh) still become 'detailed'.
//   - Jobs in other states, and delisted jobs, cause no request and no change.
//   - One summary line:
//     match: detail checked=N fetched=N failed=N waiting=N stuck=N
//   - No write transaction is open while a request is running.
//
// All data here is made up.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"gogetjob/internal/source"
)

// testDetailTimeout is the deadline the adapter gives each request.
const testDetailTimeout = 50 * time.Millisecond

// oldTime is the time of every row before the stage runs.
const oldTime = "2026-11-01T00:00:00Z"

var (
	detailNow      = time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	detailNowText  = detailNow.Format(time.RFC3339)
	detailLaterRun = detailNow.Add(30 * time.Minute)
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// detailCall is one request the stage made to a fake source.
type detailCall struct {
	slug, sourceJobID, url string
	deadline               time.Duration // time left on the request's context when it started; 0 = no deadline
}

// fakeDetailSource plays an ATS that can answer detail requests. It knows
// nothing about your types: the adapter turns its answers into yours.
type fakeDetailSource struct {
	t    *testing.T
	name string // the ATS name, same as companies.ats

	mu           sync.Mutex
	descriptions map[string]string       // source_job_id → description to return
	fields       map[string]detailFields // source_job_id → other detail fields to return; none = empty
	errs         map[string]error        // source_job_id → error to return
	calls        []detailCall
	duringCall   func() // runs inside every request, before it answers
}

func newFakeDetailSource(t *testing.T, name string) *fakeDetailSource {
	return &fakeDetailSource{t: t, name: name,
		descriptions: map[string]string{}, fields: map[string]detailFields{}, errs: map[string]error{}}
}

// detailFields are what a detail answer brings besides the description
// (source.Detail's other fields). All place names here are made up.
type detailFields struct {
	location       string
	offices        []string
	postedAt       string
	employmentType string
}

// Name is the ATS name this source answers for.
func (f *fakeDetailSource) Name() string { return f.name }

// Fetch must never be called: the detail stage works on rows already saved.
func (f *fakeDetailSource) Fetch(_ context.Context, slug string) ([]source.Job, error) {
	f.t.Errorf("the detail stage called Fetch(%q) on %s, want only detail requests", slug, f.name)
	return nil, errors.New("test: Fetch must not be called")
}

// detail answers one detail request. It records the call first.
func (f *fakeDetailSource) detail(ctx context.Context, slug, sourceJobID, url string) (description string, err error) {
	f.mu.Lock()
	call := detailCall{slug: slug, sourceJobID: sourceJobID, url: url}
	if deadline, ok := ctx.Deadline(); ok {
		call.deadline = time.Until(deadline)
	}
	f.calls = append(f.calls, call)
	hook := f.duringCall
	jobErr := f.errs[sourceJobID]
	text, hasText := f.descriptions[sourceJobID]
	f.mu.Unlock()

	if hook != nil {
		hook()
	}
	if jobErr != nil {
		return "", jobErr
	}
	if !hasText {
		return "Default detail text for job " + sourceJobID + ".", nil
	}
	return text, nil
}

// answerWith makes requests for this job succeed with description.
func (f *fakeDetailSource) answerWith(sourceJobID, description string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.descriptions[sourceJobID] = description
	delete(f.errs, sourceJobID)
}

// answerWithFields makes requests for this job also bring these fields.
func (f *fakeDetailSource) answerWithFields(sourceJobID string, fields detailFields) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fields[sourceJobID] = fields
}

// fieldsOf returns the fields set for this job; none = all empty.
func (f *fakeDetailSource) fieldsOf(sourceJobID string) detailFields {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fields[sourceJobID]
}

// failWith makes requests for this job fail with err.
func (f *fakeDetailSource) failWith(sourceJobID string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[sourceJobID] = err
}

// requests returns a copy of every request so far.
func (f *fakeDetailSource) requests() []detailCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]detailCall(nil), f.calls...)
}

// requestCount returns how many requests were made so far.
func (f *fakeDetailSource) requestCount() int { return len(f.requests()) }

// testDetailSource is a fake plus the choice: with or without detail support.
type testDetailSource struct {
	fake      *fakeDetailSource
	hasDetail bool // false = the source is a plain source.Source
}

// detailJob is one job to insert. Zero values: state 'kept', listed,
// description NULL, content changed at oldTime, never fetched, attempts 0.
type detailJob struct {
	state            string  // applications.state; "" means 'kept'
	description      *string // jobs.description
	contentChangedAt string  // "" means oldTime
	detailFetchedAt  *string // jobs.detail_fetched_at
	delisted         bool
	attempts         int
	location         string  // jobs.location; "" means 'Remote'
	offices          *string // jobs.offices, a JSON list; nil = NULL
	postedAt         *string // jobs.posted_at; nil = NULL
	employmentType   *string // jobs.employment_type; nil = NULL
}

// sourceJobIDOf and urlOf say what addDetailJob stores for job number n.
func sourceJobIDOf(n int) string { return fmt.Sprintf("job-%d", n) }
func urlOf(n int) string         { return fmt.Sprintf("https://example.com/jobs/%d", n) }

// addDetailCompany inserts a company on the given ATS and returns companies.id.
func addDetailCompany(t *testing.T, db *sql.DB, ats, slug string) int64 {
	t.Helper()
	res, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES (?, ?, ?)`, "Acme "+slug, ats, slug)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// addDetailJob inserts a job and its applications row, and returns jobs.id.
// Job number n has source_job_id sourceJobIDOf(n) and url urlOf(n).
func addDetailJob(t *testing.T, db *sql.DB, companyID int64, n int, j detailJob) int64 {
	t.Helper()
	if j.state == "" {
		j.state = "kept"
	}
	if j.contentChangedAt == "" {
		j.contentChangedAt = oldTime
	}
	if j.location == "" {
		j.location = "Remote"
	}
	var delistedAt *string
	if j.delisted {
		delistedAt = str(oldTime)
	}
	res, err := db.Exec(`
		INSERT INTO jobs (company_id, source_job_id, title, location, offices, url, description, content_hash,
		                  first_seen_at, last_seen_at, content_changed_at, detail_fetched_at, delisted_at,
		                  posted_at, employment_type)
		VALUES (?, ?, 'GPU Engineer', ?, ?, ?, ?, 'hash', ?, ?, ?, ?, ?, ?, ?)`,
		companyID, sourceJobIDOf(n), j.location, j.offices, urlOf(n), j.description,
		oldTime, oldTime, j.contentChangedAt, j.detailFetchedAt, delistedAt,
		j.postedAt, j.employmentType)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := db.Exec(`INSERT INTO applications (job_id, state, state_changed_at, attempts) VALUES (?, ?, ?, ?)`,
		id, j.state, oldTime, j.attempts); err != nil {
		t.Fatal(err)
	}
	return id
}

// detailRow is the part of a job the detail stage may change.
type detailRow struct {
	State, StateChangedAt string
	Attempts              int
	Error                 sql.NullString
	Description           sql.NullString
	DetailFetchedAt       sql.NullString
}

func getDetailRow(t *testing.T, db *sql.DB, jobID int64) detailRow {
	t.Helper()
	var r detailRow
	err := db.QueryRow(`
		SELECT a.state, a.state_changed_at, a.attempts, a.error, j.description, j.detail_fetched_at
		FROM applications a JOIN jobs j ON j.id = a.job_id
		WHERE j.id = ?`, jobID).
		Scan(&r.State, &r.StateChangedAt, &r.Attempts, &r.Error, &r.Description, &r.DetailFetchedAt)
	if err != nil {
		t.Fatalf("row of job %d: %v", jobID, err)
	}
	return r
}

// runDetailStage runs the stage and fails the test if it returns an error.
func runDetailStage(t *testing.T, db *sql.DB, sources map[string]testDetailSource, maxRequests int, now time.Time) {
	t.Helper()
	if err := callDetailStage(context.Background(), db, sources, maxRequests, now); err != nil {
		t.Fatalf("detail stage: %v", err)
	}
}

// wantRow checks one job's row against what the test expects.
func wantRow(t *testing.T, what string, got, want detailRow) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got  %+v\n want %+v", what, got, want)
	}
}

// ---------------------------------------------------------------------------
// 1. No detail support, or detail already fresh: no request
// ---------------------------------------------------------------------------

func TestDetail_NoFetcher(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "custom", "acme")
	id := addDetailJob(t, db, company, 1, detailJob{description: str("Stored text.")})
	fake := newFakeDetailSource(t, "custom")
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"custom": {fake, false}}, 10, detailNow)

	if n := fake.requestCount(); n != 0 {
		t.Errorf("%d detail requests, want 0 (the source has no detail support)", n)
	}
	want := detailRow{State: "detailed", StateChangedAt: detailNowText, Description: sql.NullString{String: "Stored text.", Valid: true}}
	wantRow(t, "kept job on a source without detail support", getDetailRow(t, db, id), want)
}

// ---------------------------------------------------------------------------
// 2. Fetch once
// ---------------------------------------------------------------------------

func TestDetail_FetchesOnce(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme-slug")
	id := addDetailJob(t, db, company, 1, detailJob{})
	fake := newFakeDetailSource(t, "ashby")
	fake.answerWith(sourceJobIDOf(1), "We run GPU clusters.")
	sources := map[string]testDetailSource{"ashby": {fake, true}}
	captureLog(t)

	runDetailStage(t, db, sources, 10, detailNow)

	t.Run("one request with the slug, the id and the url", func(t *testing.T) {
		calls := fake.requests()
		if len(calls) != 1 {
			t.Fatalf("%d requests, want 1", len(calls))
		}
		got := calls[0]
		if got.slug != "acme-slug" || got.sourceJobID != sourceJobIDOf(1) || got.url != urlOf(1) {
			t.Errorf("request for slug=%q id=%q url=%q, want slug=%q id=%q url=%q",
				got.slug, got.sourceJobID, got.url, "acme-slug", sourceJobIDOf(1), urlOf(1))
		}
	})

	t.Run("the request has its own deadline", func(t *testing.T) {
		calls := fake.requests()
		if len(calls) != 1 {
			t.Skip("no request to check")
		}
		if left := calls[0].deadline; left <= 0 || left > testDetailTimeout {
			t.Errorf("time left on the request's context = %v, want between 0 and %v (is the timeout passed on?)",
				left, testDetailTimeout)
		}
	})

	t.Run("description saved, job detailed", func(t *testing.T) {
		want := detailRow{State: "detailed", StateChangedAt: detailNowText,
			Description:     sql.NullString{String: "We run GPU clusters.", Valid: true},
			DetailFetchedAt: sql.NullString{String: detailNowText, Valid: true}}
		wantRow(t, "after the fetch", getDetailRow(t, db, id), want)
	})

	t.Run("a second run makes no request", func(t *testing.T) {
		runDetailStage(t, db, sources, 10, detailLaterRun)
		if n := fake.requestCount(); n != 1 {
			t.Errorf("%d requests after two runs, want 1", n)
		}
	})
}

func TestDetail_RefetchAfterChange(t *testing.T) {
	const changedAt = "2026-11-10T00:00:00Z"
	tests := []struct {
		name            string
		detailFetchedAt string
		wantRequests    int
	}{
		{"fetched before the last change: fetch again", "2026-11-05T00:00:00Z", 1},
		{"fetched exactly at the last change: fresh", changedAt, 0},
		{"fetched after the last change: fresh", "2026-11-15T00:00:00Z", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			company := addDetailCompany(t, db, "ashby", "acme")
			id := addDetailJob(t, db, company, 1, detailJob{
				description: str("Old text."), contentChangedAt: changedAt, detailFetchedAt: str(tt.detailFetchedAt)})
			fake := newFakeDetailSource(t, "ashby")
			fake.answerWith(sourceJobIDOf(1), "New text.")
			captureLog(t)

			runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

			if n := fake.requestCount(); n != tt.wantRequests {
				t.Errorf("%d requests, want %d", n, tt.wantRequests)
			}
			want := detailRow{State: "detailed", StateChangedAt: detailNowText,
				Description:     sql.NullString{String: "Old text.", Valid: true},
				DetailFetchedAt: sql.NullString{String: tt.detailFetchedAt, Valid: true}}
			if tt.wantRequests == 1 {
				want.Description.String = "New text."
				want.DetailFetchedAt.String = detailNowText
			}
			wantRow(t, "job after the run", getDetailRow(t, db, id), want)
		})
	}
}

// ---------------------------------------------------------------------------
// 3. A request fails
// ---------------------------------------------------------------------------

func TestDetail_RequestError(t *testing.T) {
	storedDescription := sql.NullString{String: "Old text.", Valid: true}
	// failedRow is the row after one failed request on a job that had attempts = before.
	failedRow := func(before int) detailRow {
		return detailRow{State: "kept", StateChangedAt: oldTime, Attempts: before + 1, Description: storedDescription}
	}

	t.Run("a failed request keeps the job kept and saves the error", func(t *testing.T) {
		db := newTestDB(t)
		company := addDetailCompany(t, db, "ashby", "acme")
		id := addDetailJob(t, db, company, 1, detailJob{description: str("Old text.")})
		fake := newFakeDetailSource(t, "ashby")
		fake.failWith(sourceJobIDOf(1), errors.New("connection reset by test"))
		captureLog(t)

		runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

		got := getDetailRow(t, db, id)
		if !got.Error.Valid || !strings.Contains(got.Error.String, "connection reset by test") {
			t.Errorf("error = %v, want text containing %q", got.Error, "connection reset by test")
		}
		got.Error = sql.NullString{} // checked above; compare the rest
		wantRow(t, "after a failed request", got, failedRow(0))
	})

	t.Run("ErrNotFound counts like any other failure", func(t *testing.T) {
		db := newTestDB(t)
		company := addDetailCompany(t, db, "ashby", "acme")
		id := addDetailJob(t, db, company, 1, detailJob{description: str("Old text.")})
		fake := newFakeDetailSource(t, "ashby")
		fake.failWith(sourceJobIDOf(1), fmt.Errorf("detail of job 1: %w", source.ErrNotFound))
		captureLog(t)

		runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

		got := getDetailRow(t, db, id)
		if !got.Error.Valid || got.Error.String == "" {
			t.Errorf("error = %v, want a non-empty text", got.Error)
		}
		got.Error = sql.NullString{}
		wantRow(t, "after ErrNotFound", got, failedRow(0))
	})

	t.Run("after 3 attempts no more requests", func(t *testing.T) {
		db := newTestDB(t)
		company := addDetailCompany(t, db, "ashby", "acme")
		id := addDetailJob(t, db, company, 1, detailJob{description: str("Old text."), attempts: 3})
		fake := newFakeDetailSource(t, "ashby")
		captureLog(t)
		before := getDetailRow(t, db, id)

		runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

		if n := fake.requestCount(); n != 0 {
			t.Errorf("%d requests for a job with attempts = 3, want 0", n)
		}
		wantRow(t, "stuck job", getDetailRow(t, db, id), before)
	})

	t.Run("a later success resets attempts and error", func(t *testing.T) {
		db := newTestDB(t)
		company := addDetailCompany(t, db, "ashby", "acme")
		id := addDetailJob(t, db, company, 1, detailJob{})
		fake := newFakeDetailSource(t, "ashby")
		fake.failWith(sourceJobIDOf(1), errors.New("connection reset by test"))
		sources := map[string]testDetailSource{"ashby": {fake, true}}
		captureLog(t)
		runDetailStage(t, db, sources, 10, detailNow)
		if got := getDetailRow(t, db, id); got.Attempts != 1 {
			t.Fatalf("setup: attempts = %d after the failed run, want 1", got.Attempts)
		}

		fake.answerWith(sourceJobIDOf(1), "We run GPU clusters.")
		runDetailStage(t, db, sources, 10, detailLaterRun)

		want := detailRow{State: "detailed", StateChangedAt: detailLaterRun.Format(time.RFC3339),
			Description:     sql.NullString{String: "We run GPU clusters.", Valid: true},
			DetailFetchedAt: sql.NullString{String: detailLaterRun.Format(time.RFC3339), Valid: true}}
		wantRow(t, "after the later success", getDetailRow(t, db, id), want)
	})
}

// ---------------------------------------------------------------------------
// 4. Rate limited: stop asking that ATS, change nothing
// ---------------------------------------------------------------------------

func TestDetail_RateLimited(t *testing.T) {
	db := newTestDB(t)
	companyA := addDetailCompany(t, db, "greenhouse", "acme")
	companyB := addDetailCompany(t, db, "lever", "example")
	// A's jobs come first in jobs.id order.
	var idsA, idsB []int64
	for n := 1; n <= 3; n++ {
		idsA = append(idsA, addDetailJob(t, db, companyA, n, detailJob{}))
	}
	for n := 4; n <= 5; n++ {
		idsB = append(idsB, addDetailJob(t, db, companyB, n, detailJob{}))
	}
	fakeA := newFakeDetailSource(t, "greenhouse")
	fakeB := newFakeDetailSource(t, "lever")
	for n := 1; n <= 3; n++ {
		fakeA.failWith(sourceJobIDOf(n), fmt.Errorf("detail of job %d: %w", n, source.ErrRateLimited))
	}
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"greenhouse": {fakeA, true}, "lever": {fakeB, true}}, 10, detailNow)

	if n := fakeA.requestCount(); n != 1 {
		t.Errorf("%d requests to the rate-limited ATS, want exactly 1", n)
	}
	for _, id := range idsA {
		wantRow(t, fmt.Sprintf("job %d of the rate-limited ATS", id), getDetailRow(t, db, id),
			detailRow{State: "kept", StateChangedAt: oldTime})
	}
	if n := fakeB.requestCount(); n != 2 {
		t.Errorf("%d requests to the other ATS, want 2", n)
	}
	for _, id := range idsB {
		if got := getDetailRow(t, db, id); got.State != "detailed" {
			t.Errorf("job %d of the other ATS: state %q, want detailed", id, got.State)
		}
	}
}

// ---------------------------------------------------------------------------
// 5. The cap: at most maxRequests requests per run
// ---------------------------------------------------------------------------

func TestDetail_Cap(t *testing.T) {
	t.Run("5 jobs waiting, cap 2: the two lowest ids are fetched", func(t *testing.T) {
		db := newTestDB(t)
		company := addDetailCompany(t, db, "ashby", "acme")
		var ids []int64
		for n := 1; n <= 5; n++ {
			ids = append(ids, addDetailJob(t, db, company, n, detailJob{}))
		}
		fake := newFakeDetailSource(t, "ashby")
		captureLog(t)

		runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 2, detailNow)

		var asked []string
		for _, call := range fake.requests() {
			asked = append(asked, call.sourceJobID)
		}
		if want := []string{sourceJobIDOf(1), sourceJobIDOf(2)}; strings.Join(asked, ",") != strings.Join(want, ",") {
			t.Errorf("requests for %v, want %v (cap 2, lowest ids first)", asked, want)
		}
		for i, id := range ids {
			wantState := "kept"
			if i < 2 {
				wantState = "detailed"
			}
			if got := getDetailRow(t, db, id); got.State != wantState {
				t.Errorf("job number %d: state %q, want %q", i+1, got.State, wantState)
			}
		}
		for _, id := range ids[2:] {
			wantRow(t, "job over the cap", getDetailRow(t, db, id), detailRow{State: "kept", StateChangedAt: oldTime})
		}
	})

	t.Run("a job that needs no request is detailed even after the cap is used up", func(t *testing.T) {
		db := newTestDB(t)
		withDetail := addDetailCompany(t, db, "ashby", "acme")
		listOnly := addDetailCompany(t, db, "custom", "example")
		first := addDetailJob(t, db, withDetail, 1, detailJob{})
		second := addDetailJob(t, db, withDetail, 2, detailJob{})
		third := addDetailJob(t, db, listOnly, 3, detailJob{})
		fakeDetail := newFakeDetailSource(t, "ashby")
		fakeListOnly := newFakeDetailSource(t, "custom")
		captureLog(t)

		runDetailStage(t, db, map[string]testDetailSource{
			"ashby": {fakeDetail, true}, "custom": {fakeListOnly, false}}, 1, detailNow)

		for _, c := range []struct {
			name      string
			id        int64
			wantState string
		}{
			{"first job (used the one request)", first, "detailed"},
			{"second job (over the cap)", second, "kept"},
			{"third job (no request needed)", third, "detailed"},
		} {
			if got := getDetailRow(t, db, c.id); got.State != c.wantState {
				t.Errorf("%s: state %q, want %q", c.name, got.State, c.wantState)
			}
		}
	})

	t.Run("a rate-limited request counts against the cap", func(t *testing.T) {
		db := newTestDB(t)
		companyA := addDetailCompany(t, db, "greenhouse", "acme")
		companyB := addDetailCompany(t, db, "lever", "example")
		addDetailJob(t, db, companyA, 1, detailJob{})
		jobB := addDetailJob(t, db, companyB, 2, detailJob{})
		fakeA := newFakeDetailSource(t, "greenhouse")
		fakeB := newFakeDetailSource(t, "lever")
		fakeA.failWith(sourceJobIDOf(1), fmt.Errorf("detail of job 1: %w", source.ErrRateLimited))
		captureLog(t)

		runDetailStage(t, db, map[string]testDetailSource{"greenhouse": {fakeA, true}, "lever": {fakeB, true}}, 1, detailNow)

		if n := fakeB.requestCount(); n != 0 {
			t.Errorf("%d requests to the other ATS, want 0 (cap 1 was used by the rate-limited request)", n)
		}
		wantRow(t, "job of the other ATS", getDetailRow(t, db, jobB), detailRow{State: "kept", StateChangedAt: oldTime})
	})
}

// ---------------------------------------------------------------------------
// 6. Jobs the stage must ignore
// ---------------------------------------------------------------------------

func TestDetail_SkipsOtherJobs(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	ids := map[string]int64{
		"new":                addDetailJob(t, db, company, 1, detailJob{state: "new"}),
		"filtered_out":       addDetailJob(t, db, company, 2, detailJob{state: "filtered_out"}),
		"detailed":           addDetailJob(t, db, company, 3, detailJob{state: "detailed"}),
		"scored":             addDetailJob(t, db, company, 4, detailJob{state: "scored"}),
		"kept but delisted":  addDetailJob(t, db, company, 5, detailJob{delisted: true}),
		"detailed, no fetch": addDetailJob(t, db, company, 6, detailJob{state: "detailed", description: str("Text.")}),
	}
	before := map[string]detailRow{}
	for name, id := range ids {
		before[name] = getDetailRow(t, db, id)
	}
	fake := newFakeDetailSource(t, "ashby")
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

	if n := fake.requestCount(); n != 0 {
		t.Errorf("%d requests, want 0 (no job is kept and listed)", n)
	}
	for name, id := range ids {
		wantRow(t, name, getDetailRow(t, db, id), before[name])
	}
}

// ---------------------------------------------------------------------------
// 7. The summary log line
// ---------------------------------------------------------------------------

// Jobs, in jobs.id order, with cap 3:
//
//	job 1  ATS "greenhouse" (detail)   never fetched, request works  → fetched
//	job 2  ATS "greenhouse" (detail)   never fetched, request fails  → failed
//	job 3  ATS "greenhouse" (detail)   attempts = 3                  → stuck
//	job 4  ATS "custom"         no detail support             → detailed, no request
//	job 5  ATS "lever" (detail)   request is rate limited       → left alone (request 3 of 3)
//	job 6  ATS "lever" (detail)   asked to wait: rate limit     → waiting
//	job 7  ATS "greenhouse" (detail)   detail already fresh          → detailed, no request
//	job 8  ATS "greenhouse" (detail)   never fetched, cap is used up → waiting
//	job 9  ATS "greenhouse" (detail)   kept but delisted             → not loaded, not counted
//
// checked = 8 (kept and listed: jobs 1 to 8), fetched = 1, failed = 1
// (the rate limit is not counted), waiting = 2 (jobs 6 and 8), stuck = 1.
func TestDetail_SummaryLogLine(t *testing.T) {
	db := newTestDB(t)
	companyA := addDetailCompany(t, db, "greenhouse", "acme")
	companyB := addDetailCompany(t, db, "lever", "example")
	companyListOnly := addDetailCompany(t, db, "custom", "other")
	addDetailJob(t, db, companyA, 1, detailJob{})
	addDetailJob(t, db, companyA, 2, detailJob{})
	addDetailJob(t, db, companyA, 3, detailJob{attempts: 3})
	addDetailJob(t, db, companyListOnly, 4, detailJob{})
	addDetailJob(t, db, companyB, 5, detailJob{})
	addDetailJob(t, db, companyB, 6, detailJob{})
	addDetailJob(t, db, companyA, 7, detailJob{description: str("Text."), detailFetchedAt: str(oldTime)})
	addDetailJob(t, db, companyA, 8, detailJob{})
	addDetailJob(t, db, companyA, 9, detailJob{delisted: true})
	fakeA := newFakeDetailSource(t, "greenhouse")
	fakeB := newFakeDetailSource(t, "lever")
	fakeListOnly := newFakeDetailSource(t, "custom")
	fakeA.failWith(sourceJobIDOf(2), errors.New("connection reset by test"))
	fakeB.failWith(sourceJobIDOf(5), fmt.Errorf("detail of job 5: %w", source.ErrRateLimited))
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{
		"greenhouse": {fakeA, true}, "lever": {fakeB, true}, "custom": {fakeListOnly, false}}, 3, detailNow)

	want := "match: detail checked=8 fetched=1 dropped=0 failed=1 waiting=2 stuck=1"
	if out := logOutput.String(); !strings.Contains(out, want) {
		t.Errorf("log is missing %q\nlog:\n%s", want, out)
	}
}

// ---------------------------------------------------------------------------
// 8. No write transaction during a request
// ---------------------------------------------------------------------------

// Inside the request, the test writes to the same DB. If the stage held a
// write transaction open across the network call, this write would wait for
// busy_timeout (5 s in store.Open) and fail. The write gives up after 1 s,
// so the test fails fast. (A transaction that has only read does not block
// the write in WAL mode; this test catches an open write transaction.)
func TestDetail_NoOpenTransactionDuringRequest(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	addDetailJob(t, db, company, 1, detailJob{})
	fake := newFakeDetailSource(t, "ashby")
	var writeErr error
	fake.duringCall = func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, writeErr = db.ExecContext(ctx, `UPDATE companies SET name = name WHERE id = ?`, company)
	}
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

	if n := fake.requestCount(); n != 1 {
		t.Fatalf("%d requests, want 1 (the check needs a request to run in)", n)
	}
	if writeErr != nil {
		t.Errorf("a write during the request failed: %v\nwant it to succeed: the stage must not hold a write transaction across a request", writeErr)
	}
}

// ---------------------------------------------------------------------------
// 9. Failures that are not the job's fault, and answers that are no answer
// ---------------------------------------------------------------------------

// A cancelled run (cron kill, Ctrl-C) says nothing about the jobs: the
// stage returns the error and no job gets attempts + 1.
func TestDetail_CancelledRunChangesNoRow(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	first := addDetailJob(t, db, company, 1, detailJob{})
	second := addDetailJob(t, db, company, 2, detailJob{})
	fake := newFakeDetailSource(t, "ashby")
	fake.failWith(sourceJobIDOf(1), context.Canceled) // what a client returns when its context ends
	ctx, cancel := context.WithCancel(context.Background())
	fake.duringCall = cancel // the run is cancelled while the first request is out
	captureLog(t)
	before := []detailRow{getDetailRow(t, db, first), getDetailRow(t, db, second)}

	err := callDetailStage(ctx, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want it to wrap context.Canceled", err)
	}
	if n := fake.requestCount(); n != 1 {
		t.Errorf("%d requests, want 1 (no request after the cancel)", n)
	}
	wantRow(t, "job whose request was cancelled", getDetailRow(t, db, first), before[0])
	wantRow(t, "job after the cancel", getDetailRow(t, db, second), before[1])
}

// A request that runs into its own deadline is a failed request of that
// job; the run goes on to the next job.
func TestDetail_RequestTimeoutIsAFailureNotAStop(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	slow := addDetailJob(t, db, company, 1, detailJob{})
	next := addDetailJob(t, db, company, 2, detailJob{})
	fake := newFakeDetailSource(t, "ashby")
	fake.failWith(sourceJobIDOf(1), context.DeadlineExceeded) // the request's own deadline; the run's context is alive
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

	if got := getDetailRow(t, db, slow); got.State != "kept" || got.Attempts != 1 || !got.Error.Valid {
		t.Errorf("timed-out job: state %q attempts %d error %v, want kept, 1, an error text", got.State, got.Attempts, got.Error)
	}
	if got := getDetailRow(t, db, next); got.State != "detailed" {
		t.Errorf("next job: state %q, want detailed (the stage must go on)", got.State)
	}
}

// An empty description is no detail: saving it would send the job to
// scoring with nothing to score.
func TestDetail_EmptyDescriptionIsAFailure(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	id := addDetailJob(t, db, company, 1, detailJob{description: str("Old text.")})
	fake := newFakeDetailSource(t, "ashby")
	fake.answerWith(sourceJobIDOf(1), " \n\t ")
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

	got := getDetailRow(t, db, id)
	if !got.Error.Valid || got.Error.String == "" {
		t.Errorf("error = %v, want a non-empty text", got.Error)
	}
	got.Error = sql.NullString{}
	wantRow(t, "after an empty description", got,
		detailRow{State: "kept", StateChangedAt: oldTime, Attempts: 1, Description: sql.NullString{String: "Old text.", Valid: true}})
}

// A job that failed before and now needs no request (its detail is fresh)
// arrives in 'detailed' without the old failure.
func TestDetail_ReadyJobDropsItsOldError(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "custom", "acme")
	id := addDetailJob(t, db, company, 1, detailJob{description: str("Stored text."), attempts: 2})
	if _, err := db.Exec(`UPDATE applications SET error = 'old failure' WHERE job_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	fake := newFakeDetailSource(t, "custom")
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"custom": {fake, false}}, 10, detailNow)

	wantRow(t, "ready job with an old failure", getDetailRow(t, db, id),
		detailRow{State: "detailed", StateChangedAt: detailNowText, Description: sql.NullString{String: "Stored text.", Valid: true}})
}

// --- decideAfterDetail ---

// Issue #22 part B: a Workday job listed as "2 Locations" is kept by the
// pre-filter (the text names no place). Its detail brings the real places,
// and decideAfterDetail judges the job again on them. A new employment
// type is judged too (Workday's list has none); title and departments come
// from the list, so the pre-filter judged them already.
// The word lists are `words` from prefilter_test.go (made up).
func TestDecideAfterDetail(t *testing.T) {
	tests := []struct {
		name           string
		savedLocation  string // jobs.location, as loadKeptJobs reads it
		detailLocation string // source.Detail.Location
		wantState      string
		wantReason     string
	}{
		// --- no new location: not judged again ---
		{"detail has no location", "2 Locations", "", stateDetailed, ""},
		{"detail location is only spaces", "2 Locations", "   ", stateDetailed, ""},
		{"same location as saved", "Seattle", "Seattle", stateDetailed, ""},
		{"same location, spaces around it", "Seattle", "  Seattle ", stateDetailed, ""},

		// --- new location: judged with decideLocation ---
		{"new location on the keep list", "2 Locations", "Remote - Europe", stateDetailed, ""},
		{"new location on the drop list", "2 Locations", "Seattle", stateFilteredOut, "location: seattle"},
		{"one keep part keeps the job", "2 Locations", "Seattle; Remote - Europe", stateDetailed, ""},
		{"new location names nothing known: kept", "2 Locations", "Example City", stateDetailed, ""},
		{"saved location was empty (NULL)", "", "Seattle", stateFilteredOut, "location: seattle"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := keptJob{ID: 1, Location: tc.savedLocation}
			detail := source.Detail{Description: "About the job", Location: tc.detailLocation}

			gotState, gotReason := decideAfterDetail(job, detail, detailWords())
			if gotState != tc.wantState || gotReason != tc.wantReason {
				t.Errorf("decideAfterDetail(saved %q, detail %q) = (%q, %q), want (%q, %q)",
					tc.savedLocation, tc.detailLocation, gotState, gotReason, tc.wantState, tc.wantReason)
			}
		})
	}
}

// detailWords are `words` from prefilter_test.go, as the detail stage gets them.
func detailWords() DetailConfig {
	return DetailConfig{EmploymentTypeDrop: words.EmploymentTypeDrop, Location: toConfig(words).Location}
}

// The detail brings an employment type the list did not have. All rows
// keep the location the same, so only the type can drop the job.
func TestDecideAfterDetail_NewEmploymentType(t *testing.T) {
	tests := []struct {
		name       string
		savedType  string // jobs.employment_type, as loadKeptJobs reads it
		detailType string // source.Detail.EmploymentType
		wantState  string
		wantReason string
	}{
		// --- new type: judged with decideEmploymentType ---
		{"new type on the drop list", "", "Intern", stateFilteredOut, "employment_type: Intern"},
		{"drop list ignores case", "", "intern", stateFilteredOut, "employment_type: Intern"},
		{"new type not on the drop list", "", "Full time", stateDetailed, ""},

		// --- no new type: not judged again ---
		{"detail has no type", "", "", stateDetailed, ""},
		{"same type as saved", "Intern", " Intern ", stateDetailed, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := keptJob{ID: 1, Location: "Remote - Europe", EmploymentType: tc.savedType}
			detail := source.Detail{Description: "About the job", Location: "Remote - Europe", EmploymentType: tc.detailType}

			gotState, gotReason := decideAfterDetail(job, detail, detailWords())
			if gotState != tc.wantState || gotReason != tc.wantReason {
				t.Errorf("decideAfterDetail(saved %q, detail %q) = (%q, %q), want (%q, %q)",
					tc.savedType, tc.detailType, gotState, gotReason, tc.wantState, tc.wantReason)
			}
		})
	}
}

// A new type that drops the job wins over places that keep it: the
// pre-filter checks the type first too.
func TestDecideAfterDetail_TypeIsJudgedBeforeLocation(t *testing.T) {
	job := keptJob{ID: 1, Location: "2 Locations"}
	detail := source.Detail{Description: "About the job", Location: "Remote - Europe", EmploymentType: "Intern"}

	gotState, gotReason := decideAfterDetail(job, detail, detailWords())
	if gotState != stateFilteredOut || gotReason != "employment_type: Intern" {
		t.Errorf("decideAfterDetail = (%q, %q), want (%q, %q)", gotState, gotReason, stateFilteredOut, "employment_type: Intern")
	}
}

// Without word lists (no profile/prefilter.yaml) nothing is dropped, the
// same as when the pre-filter stage is skipped.
func TestDecideAfterDetail_NoWordListsDropsNothing(t *testing.T) {
	job := keptJob{ID: 1, Location: "2 Locations"}
	detail := source.Detail{Description: "About the job", Location: "Seattle"}

	detail.EmploymentType = "Intern"
	gotState, gotReason := decideAfterDetail(job, detail, DetailConfig{})
	if gotState != stateDetailed || gotReason != "" {
		t.Errorf("decideAfterDetail with no word lists = (%q, %q), want (%q, \"\")", gotState, gotReason, stateDetailed)
	}
}

// ---------------------------------------------------------------------------
// 10. A detail that brings the real places (issue #22 part B)
// ---------------------------------------------------------------------------

// placesRow is what the detail stage stores about a job's places.
type placesRow struct {
	Location string
	Offices  sql.NullString // JSON list
	State    string
	Reason   sql.NullString
}

func getPlacesRow(t *testing.T, db *sql.DB, jobID int64) placesRow {
	t.Helper()
	var r placesRow
	err := db.QueryRow(`
		SELECT j.location, j.offices, a.state, a.reason
		FROM applications a JOIN jobs j ON j.id = a.job_id
		WHERE j.id = ?`, jobID).
		Scan(&r.Location, &r.Offices, &r.State, &r.Reason)
	if err != nil {
		t.Fatalf("places of job %d: %v", jobID, err)
	}
	return r
}

// listedAsTwoPlaces is a kept job as the Workday list saves it.
var listedAsTwoPlaces = detailJob{location: "2 Locations", offices: str(`["2 Locations"]`)}

func TestDetail_NewPlacesKeptAreSaved(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "workday", "acme")
	id := addDetailJob(t, db, company, 1, listedAsTwoPlaces)
	fake := newFakeDetailSource(t, "workday")
	fake.answerWithFields(sourceJobIDOf(1), detailFields{
		location: "Remote - Europe; Example City",
		offices:  []string{"Remote - Europe", "Example City"},
	})
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"workday": {fake, true}}, 10, detailNow)

	got := getPlacesRow(t, db, id)
	want := placesRow{
		Location: "Remote - Europe; Example City",
		Offices:  sql.NullString{String: `["Remote - Europe","Example City"]`, Valid: true},
		State:    "detailed",
	}
	if got != want {
		t.Errorf("places:\n got  %+v\n want %+v", got, want)
	}
	if out := logOutput.String(); strings.Contains(out, "detail drop") {
		t.Errorf("a kept job was logged as dropped:\n%s", out)
	}
}

func TestDetail_NewPlacesDroppedAreSavedWithReason(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "workday", "acme")
	id := addDetailJob(t, db, company, 1, listedAsTwoPlaces)
	fake := newFakeDetailSource(t, "workday")
	fake.answerWithFields(sourceJobIDOf(1), detailFields{
		location: "Seattle; Other City",
		offices:  []string{"Seattle", "Other City"},
	})
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"workday": {fake, true}}, 10, detailNow)

	got := getPlacesRow(t, db, id)
	want := placesRow{
		Location: "Seattle; Other City",
		Offices:  sql.NullString{String: `["Seattle","Other City"]`, Valid: true},
		State:    "filtered_out",
		Reason:   sql.NullString{String: "location: seattle", Valid: true},
	}
	if got != want {
		t.Errorf("places:\n got  %+v\n want %+v", got, want)
	}
	// The description is saved too: the drop happens after a working request.
	if row := getDetailRow(t, db, id); !row.Description.Valid || !row.DetailFetchedAt.Valid {
		t.Errorf("description or detail_fetched_at not saved: %+v", row)
	}
	out := logOutput.String()
	for _, want := range []string{
		fmt.Sprintf("match: detail drop job=%d reason=location: seattle", id),
		"match: detail checked=1 fetched=1 dropped=1 failed=0 waiting=0 stuck=0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log is missing %q\nlog:\n%s", want, out)
		}
	}
}

// source.Detail: nil Offices = keep the list's value. The new location is
// still saved and judged.
func TestDetail_DetailWithoutOfficesKeepsTheListOffices(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "workday", "acme")
	id := addDetailJob(t, db, company, 1, listedAsTwoPlaces)
	fake := newFakeDetailSource(t, "workday")
	fake.answerWithFields(sourceJobIDOf(1), detailFields{location: "Example City"}) // no offices
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"workday": {fake, true}}, 10, detailNow)

	got := getPlacesRow(t, db, id)
	want := placesRow{
		Location: "Example City",
		Offices:  sql.NullString{String: `["2 Locations"]`, Valid: true}, // untouched
		State:    "detailed",
	}
	if got != want {
		t.Errorf("places:\n got  %+v\n want %+v", got, want)
	}
}

// The same location as saved writes no place, not even new offices.
func TestDetail_SameLocationWritesNoPlaces(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "workday", "acme")
	id := addDetailJob(t, db, company, 1, listedAsTwoPlaces)
	fake := newFakeDetailSource(t, "workday")
	fake.answerWithFields(sourceJobIDOf(1), detailFields{location: "2 Locations", offices: []string{"Other City"}})
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"workday": {fake, true}}, 10, detailNow)

	got := getPlacesRow(t, db, id)
	want := placesRow{
		Location: "2 Locations",
		Offices:  sql.NullString{String: `["2 Locations"]`, Valid: true},
		State:    "detailed",
	}
	if got != want {
		t.Errorf("places:\n got  %+v\n want %+v", got, want)
	}
}

// ---------------------------------------------------------------------------
// 11. Posted date and employment type from the detail (issue #22 part B)
// ---------------------------------------------------------------------------

// datesRow is the posted date and employment type stored for a job.
type datesRow struct {
	PostedAt       sql.NullString
	EmploymentType sql.NullString
}

func getDatesRow(t *testing.T, db *sql.DB, jobID int64) datesRow {
	t.Helper()
	var r datesRow
	if err := db.QueryRow(`SELECT posted_at, employment_type FROM jobs WHERE id = ?`, jobID).
		Scan(&r.PostedAt, &r.EmploymentType); err != nil {
		t.Fatalf("dates of job %d: %v", jobID, err)
	}
	return r
}

func TestDetail_PostedAtAndEmploymentType(t *testing.T) {
	tests := []struct {
		name   string
		stored detailJob    // what the list saved
		answer detailFields // what the detail brings
		want   datesRow
	}{
		{
			name:   "the detail fills what the list did not know",
			stored: detailJob{},
			answer: detailFields{postedAt: "2026-11-26T00:00:00Z", employmentType: "Full time"},
			want:   datesRow{PostedAt: sql.NullString{String: "2026-11-26T00:00:00Z", Valid: true}, EmploymentType: sql.NullString{String: "Full time", Valid: true}},
		},
		{
			name:   "the detail's exact date replaces the list's estimate",
			stored: detailJob{postedAt: str("2026-11-25T00:00:00Z")},
			answer: detailFields{postedAt: "2026-11-26T00:00:00Z"},
			want:   datesRow{PostedAt: sql.NullString{String: "2026-11-26T00:00:00Z", Valid: true}},
		},
		{
			name:   "an empty detail keeps what the list wrote",
			stored: detailJob{postedAt: str("2026-11-25T00:00:00Z"), employmentType: str("Contract")},
			answer: detailFields{postedAt: "  ", employmentType: ""},
			want:   datesRow{PostedAt: sql.NullString{String: "2026-11-25T00:00:00Z", Valid: true}, EmploymentType: sql.NullString{String: "Contract", Valid: true}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			company := addDetailCompany(t, db, "workday", "acme")
			id := addDetailJob(t, db, company, 1, tc.stored)
			fake := newFakeDetailSource(t, "workday")
			fake.answerWithFields(sourceJobIDOf(1), tc.answer)
			captureLog(t)

			runDetailStage(t, db, map[string]testDetailSource{"workday": {fake, true}}, 10, detailNow)

			if got := getDatesRow(t, db, id); got != tc.want {
				t.Errorf("posted_at, employment_type:\n got  %+v\n want %+v", got, tc.want)
			}
		})
	}
}

// A Workday list has no employment type; its detail does. The stage reads
// the saved type, so only a new one is judged: a saved "Intern" was the
// pre-filter's to drop, and it is not judged twice.
func TestDetail_NewEmploymentTypeIsJudged(t *testing.T) {
	tests := []struct {
		name       string
		savedType  *string // jobs.employment_type; nil = NULL
		wantState  string
		wantReason sql.NullString
	}{
		{"new type on the drop list: dropped", nil, "filtered_out",
			sql.NullString{String: "employment_type: Intern", Valid: true}},
		{"same type as saved: not judged again", str("Intern"), "detailed", sql.NullString{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			company := addDetailCompany(t, db, "workday", "acme")
			id := addDetailJob(t, db, company, 1, detailJob{employmentType: tc.savedType})
			fake := newFakeDetailSource(t, "workday")
			fake.answerWithFields(sourceJobIDOf(1), detailFields{employmentType: "Intern"})
			captureLog(t)

			runDetailStage(t, db, map[string]testDetailSource{"workday": {fake, true}}, 10, detailNow)

			if got := getPlacesRow(t, db, id); got.State != tc.wantState || got.Reason != tc.wantReason {
				t.Errorf("state, reason = %q, %+v; want %q, %+v", got.State, got.Reason, tc.wantState, tc.wantReason)
			}
		})
	}
}

// Another run moves the job while its request is out (it must not happen
// while poll runs one at a time, but the stage must not lie when it does):
// nothing of the detail is saved, no drop is counted, no drop is logged.
func TestDetail_JobMovedDuringRequestSavesNothing(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "workday", "acme")
	id := addDetailJob(t, db, company, 1, listedAsTwoPlaces)
	fake := newFakeDetailSource(t, "workday")
	fake.answerWithFields(sourceJobIDOf(1), detailFields{location: "Seattle"}) // would drop it
	fake.duringCall = func() {
		if _, err := db.Exec(`UPDATE applications SET state = 'new' WHERE job_id = ?`, id); err != nil {
			t.Errorf("move the job: %v", err)
		}
	}
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"workday": {fake, true}}, 10, detailNow)

	if got := getPlacesRow(t, db, id); got.State != "new" || got.Location != "2 Locations" || got.Reason.Valid {
		t.Errorf("row = %+v, want state 'new', the list's location and no reason", got)
	}
	if row := getDetailRow(t, db, id); row.DetailFetchedAt.Valid {
		t.Errorf("detail_fetched_at = %q, want NULL: nothing of the detail is saved", row.DetailFetchedAt.String)
	}
	out := logOutput.String()
	for _, want := range []string{
		fmt.Sprintf("match: detail skip job=%d", id),
		"match: detail checked=1 fetched=0 dropped=0 failed=0 waiting=0 stuck=0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log misses %q\nlog:\n%s", want, out)
		}
	}
	if strings.Contains(out, "match: detail drop") {
		t.Errorf("log shows a drop that was not saved:\n%s", out)
	}
}
