package poller

// Failing tests for the poller. You write poller.go until they pass.
//
// API these tests expect (the smallest surface that lets them run; the
// internals are yours, and you may rename things, just update the tests):
//
//	type Config struct {
//		WorkersPerATS int              // max companies of one ATS fetched at the same time
//		FetchTimeout  time.Duration    // deadline for one company's Fetch
//		RequestDelay  time.Duration    // a worker's pause before each request but its first; 0 = none
//		Now           func() time.Time // clock; tests pass a fixed time
//	}
//
//	func New(db *sql.DB, sources map[string]source.Source, cfg Config) *Poller
//	func (p *Poller) Run(ctx context.Context) error
//
// sources is keyed by companies.ats ("greenhouse", "lever", ...).
// Run returns an error only when the run itself breaks (e.g. the DB);
// a single company failing to fetch is NOT a Run error.
// Times are stored as UTC RFC 3339 text, e.g. "2026-11-22T10:00:00Z".

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

var (
	t1 = time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	t2 = t1.Add(30 * time.Minute)
	t3 = t2.Add(30 * time.Minute)
)

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// fakeSource plays an ATS. Per slug it returns fixed jobs or an error,
// or blocks until the context is cancelled. It also records how many
// Fetch calls ran at the same time. Safe for concurrent use.
type fakeSource struct {
	mu          sync.Mutex
	jobs        map[string][]source.Job
	errs        map[string]error
	block       map[string]bool
	delay       time.Duration
	calls       map[string]int
	inFlight    int
	maxInFlight int
}

func newFakeSource() *fakeSource {
	return &fakeSource{
		jobs:  map[string][]source.Job{},
		errs:  map[string]error{},
		block: map[string]bool{},
		calls: map[string]int{},
	}
}

func (f *fakeSource) Name() string { return "greenhouse" }

func (f *fakeSource) Fetch(ctx context.Context, slug string) ([]source.Job, error) {
	f.mu.Lock()
	f.calls[slug]++
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
	block, delay := f.block[slug], f.delay
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()

	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs[slug]; err != nil {
		return nil, err
	}
	return f.jobs[slug], nil
}

// set makes slug return these jobs (and clears any error).
func (f *fakeSource) set(slug string, jobs ...source.Job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs[slug] = jobs
	delete(f.errs, slug)
}

// fail makes slug return err.
func (f *fakeSource) fail(slug string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[slug] = err
}

func job(id, title string) source.Job {
	return source.Job{
		SourceJobID: id,
		Title:       title,
		Location:    "Berlin",
		URL:         "https://example.com/jobs/" + id,
		Description: "Build GPU clusters.",
	}
}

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

func addCompany(t *testing.T, db *sql.DB, slug, ats string, active bool) int64 {
	t.Helper()
	a := 0
	if active {
		a = 1
	}
	res, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug, active) VALUES (?, ?, ?, ?)`, slug, ats, slug, a)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// run does one poll run at the given time and fails the test if Run errors.
func run(t *testing.T, db *sql.DB, src source.Source, now time.Time) {
	t.Helper()
	if err := runCfg(db, src, Config{WorkersPerATS: 4, FetchTimeout: time.Second, Now: func() time.Time { return now }}); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func runCfg(db *sql.DB, src source.Source, cfg Config) error {
	p := New(db, map[string]source.Source{"greenhouse": src}, cfg)
	return p.Run(context.Background())
}

type jobRow struct {
	Title, ContentHash, FirstSeenAt, LastSeenAt string
	DelistedAt                                  sql.NullString
}

func getJob(t *testing.T, db *sql.DB, companyID int64, sourceJobID string) jobRow {
	t.Helper()
	var r jobRow
	err := db.QueryRow(`SELECT title, content_hash, first_seen_at, last_seen_at, delisted_at
		FROM jobs WHERE company_id = ? AND source_job_id = ?`, companyID, sourceJobID).
		Scan(&r.Title, &r.ContentHash, &r.FirstSeenAt, &r.LastSeenAt, &r.DelistedAt)
	if err != nil {
		t.Fatalf("job %d/%s: %v", companyID, sourceJobID, err)
	}
	return r
}

func countJobs(t *testing.T, db *sql.DB, companyID int64) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE company_id = ?`, companyID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type companyRow struct {
	LastPolledAt, LastSuccessAt sql.NullString
	ConsecutiveFailures         int
}

func getCompany(t *testing.T, db *sql.DB, id int64) companyRow {
	t.Helper()
	var r companyRow
	err := db.QueryRow(`SELECT last_polled_at, last_success_at, consecutive_failures FROM companies WHERE id = ?`, id).
		Scan(&r.LastPolledAt, &r.LastSuccessAt, &r.ConsecutiveFailures)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// ---------------------------------------------------------------------------
// 1. Upsert + dedup
// ---------------------------------------------------------------------------

func TestRun_InsertsNewJobs(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "GPU Engineer"), job("2", "HPC Engineer"))

	run(t, db, src, t1)

	if n := countJobs(t, db, acme); n != 2 {
		t.Fatalf("got %d jobs, want 2", n)
	}
	j := getJob(t, db, acme, "1")
	if j.Title != "GPU Engineer" {
		t.Errorf("title = %q", j.Title)
	}
	if j.FirstSeenAt != ts(t1) || j.LastSeenAt != ts(t1) {
		t.Errorf("first/last seen = %s / %s, want both %s", j.FirstSeenAt, j.LastSeenAt, ts(t1))
	}
	if j.DelistedAt.Valid {
		t.Errorf("new job has delisted_at = %s, want NULL", j.DelistedAt.String)
	}
	if j.ContentHash == "" {
		t.Error("content_hash is empty")
	}
}

// Seeing the same job again must update it, not insert a duplicate.
func TestRun_SecondRunUpdatesLastSeen(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "GPU Engineer"))

	run(t, db, src, t1)
	run(t, db, src, t2)

	if n := countJobs(t, db, acme); n != 1 {
		t.Fatalf("got %d jobs after two runs, want 1 (dedup)", n)
	}
	j := getJob(t, db, acme, "1")
	if j.FirstSeenAt != ts(t1) {
		t.Errorf("first_seen_at = %s, want unchanged %s", j.FirstSeenAt, ts(t1))
	}
	if j.LastSeenAt != ts(t2) {
		t.Errorf("last_seen_at = %s, want %s", j.LastSeenAt, ts(t2))
	}
}

// Two companies can use the same job ID; they are different jobs.
func TestRun_SameJobIDDifferentCompanies(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	beta := addCompany(t, db, "beta", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "Acme role"))
	src.set("beta", job("1", "Beta role"))

	run(t, db, src, t1)

	if got := getJob(t, db, acme, "1").Title; got != "Acme role" {
		t.Errorf("acme job title = %q", got)
	}
	if got := getJob(t, db, beta, "1").Title; got != "Beta role" {
		t.Errorf("beta job title = %q", got)
	}
}

// content_hash is a fingerprint of title + location + description:
// same content → same hash, edited content → new hash (and the row is updated).
func TestRun_ContentHashTracksChanges(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "GPU Engineer"))

	run(t, db, src, t1)
	h1 := getJob(t, db, acme, "1").ContentHash

	run(t, db, src, t2)
	h2 := getJob(t, db, acme, "1").ContentHash
	if h2 != h1 {
		t.Errorf("hash changed without a content change: %s → %s", h1, h2)
	}

	edited := job("1", "Senior GPU Engineer")
	edited.Description = "Build bigger GPU clusters."
	src.set("acme", edited)
	run(t, db, src, t3)

	j := getJob(t, db, acme, "1")
	if j.ContentHash == h1 {
		t.Error("hash unchanged after title + description changed")
	}
	if j.Title != "Senior GPU Engineer" {
		t.Errorf("title = %q, want the updated title", j.Title)
	}
}

// placesOf reads a job's location and offices (JSON list).
func placesOf(t *testing.T, db *sql.DB, companyID int64, sourceJobID string) (location, offices string) {
	t.Helper()
	err := db.QueryRow(`SELECT location, offices FROM jobs WHERE company_id = ? AND source_job_id = ?`,
		companyID, sourceJobID).Scan(&location, &offices)
	if err != nil {
		t.Fatalf("places of job %d/%s: %v", companyID, sourceJobID, err)
	}
	return location, offices
}

// Issue #22 part B: the detail stage replaces a Workday list's
// "2 Locations" with the real places. The same list again must not undo
// that; a changed list must win. All place names are made up.
func TestRun_DetailPlacesSurviveTheSameList(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	listed := job("1", "GPU Engineer")
	listed.Description = "" // a list without descriptions, as Workday's
	listed.Location = "2 Locations"
	listed.Offices = []string{"2 Locations"}
	src.set("acme", listed)
	run(t, db, src, t1)

	// The detail stage stores the real places (what saveDetail writes).
	if _, err := db.Exec(`UPDATE jobs SET location = ?, offices = ?, detail_fetched_at = ?
		WHERE company_id = ? AND source_job_id = '1'`,
		"Example City; Other City", `["Example City","Other City"]`, ts(t1), acme); err != nil {
		t.Fatal(err)
	}

	run(t, db, src, t2) // the same list again
	if location, offices := placesOf(t, db, acme, "1"); location != "Example City; Other City" ||
		offices != `["Example City","Other City"]` {
		t.Errorf("after the same list: places = %q, %s; want the detail's places kept", location, offices)
	}

	changed := listed
	changed.Location = "3 Locations" // the list changed: its content hash too
	changed.Offices = []string{"3 Locations"}
	src.set("acme", changed)
	run(t, db, src, t3)
	if location, offices := placesOf(t, db, acme, "1"); location != "3 Locations" || offices != `["3 Locations"]` {
		t.Errorf("after a changed list: places = %q, %s; want the list's new values", location, offices)
	}
}

// datesOf reads a job's posted_at and employment_type ("" for NULL).
func datesOf(t *testing.T, db *sql.DB, companyID int64, sourceJobID string) (postedAt, employmentType string) {
	t.Helper()
	err := db.QueryRow(`SELECT COALESCE(posted_at, ''), COALESCE(employment_type, '') FROM jobs
		WHERE company_id = ? AND source_job_id = ?`, companyID, sourceJobID).Scan(&postedAt, &employmentType)
	if err != nil {
		t.Fatalf("dates of job %d/%s: %v", companyID, sourceJobID, err)
	}
	return postedAt, employmentType
}

// Issue #22 part B: the detail stage stores the exact posted date and the
// employment type. The next poll's estimate ("Posted 3 Days Ago", one day
// off) and its missing type must not undo that, not even when the content
// changes: only a repost replaces the date (see the next test).
func TestRun_DetailDateAndTypeSurviveTheSameList(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	listed := job("1", "GPU Engineer")
	listed.Description = ""                  // a list without descriptions, as Workday's
	listed.PostedAt = "2026-11-19T00:00:00Z" // the list's estimate
	src.set("acme", listed)
	run(t, db, src, t1)

	// The detail stage stores the exact date and the type (what saveDetail writes).
	if _, err := db.Exec(`UPDATE jobs SET posted_at = ?, employment_type = ?, detail_fetched_at = ?
		WHERE company_id = ? AND source_job_id = '1'`,
		"2026-11-18T00:00:00Z", "Full time", ts(t1), acme); err != nil {
		t.Fatal(err)
	}

	run(t, db, src, t2) // the same list again: same estimate, no type
	if postedAt, employmentType := datesOf(t, db, acme, "1"); postedAt != "2026-11-18T00:00:00Z" || employmentType != "Full time" {
		t.Errorf("after the same list: posted_at = %q, employment_type = %q; want the detail's values kept",
			postedAt, employmentType)
	}

	changed := listed
	changed.Title = "Senior GPU Engineer" // the content hash changes
	src.set("acme", changed)
	run(t, db, src, t3)
	if postedAt, employmentType := datesOf(t, db, acme, "1"); postedAt != "2026-11-18T00:00:00Z" || employmentType != "Full time" {
		t.Errorf("after a changed list: posted_at = %q, employment_type = %q; want the detail's values kept",
			postedAt, employmentType)
	}
}

// A list date replaces a stored one only on a repost: the list's date is
// within 10 days of today and at least 2 days later. The same rule for
// every ATS, estimate or exact date. Poll 2 runs at t2 = 2026-11-22.
func TestRun_ListDateReplacesTheStoredDateOnlyOnARepost(t *testing.T) {
	tests := []struct {
		name     string
		stored   string // poll 1's date
		listDate string // poll 2's date
		want     string
	}{
		// --- the list date is used ---
		{"a first date fills an empty field", "", "2026-11-19T00:00:00Z", "2026-11-19T00:00:00Z"},
		{"a repost replaces an old date", "2026-11-01T00:00:00Z", "2026-11-22T00:00:00Z", "2026-11-22T00:00:00Z"},
		{"exactly 2 days later is a repost", "2026-11-18T00:00:00Z", "2026-11-20T00:00:00Z", "2026-11-20T00:00:00Z"},
		{"exactly 10 days before today is in the window", "2026-10-01T00:00:00Z", "2026-11-12T00:00:00Z", "2026-11-12T00:00:00Z"},
		{"offsets are compared as times", "2026-11-10T09:00:00-05:00", "2026-11-20T09:00:00-05:00", "2026-11-20T09:00:00-05:00"},

		// --- the stored date stays ---
		{"an empty list date keeps it", "2026-11-18T00:00:00Z", "", "2026-11-18T00:00:00Z"},
		{"1 day later (a time-zone error) keeps it", "2026-11-18T00:00:00Z", "2026-11-19T00:00:00Z", "2026-11-18T00:00:00Z"},
		{"an earlier date keeps it", "2026-11-18T00:00:00Z", "2026-11-17T00:00:00Z", "2026-11-18T00:00:00Z"},
		{"30+ days (31 days back) keeps it", "2026-11-18T00:00:00Z", "2026-10-22T00:00:00Z", "2026-11-18T00:00:00Z"},
		{"11 days before today is out of the window", "2026-10-01T00:00:00Z", "2026-11-11T00:00:00Z", "2026-10-01T00:00:00Z"},
		{"an unreadable list date keeps it", "2026-11-18T00:00:00Z", "next week", "2026-11-18T00:00:00Z"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := newTestDB(t)
			acme := addCompany(t, db, "acme", "greenhouse", true)
			src := newFakeSource()
			listed := job("1", "GPU Engineer")
			listed.PostedAt = test.stored
			src.set("acme", listed)
			run(t, db, src, t1)

			listed.PostedAt = test.listDate // same content, same hash
			src.set("acme", listed)
			run(t, db, src, t2)
			if postedAt, _ := datesOf(t, db, acme, "1"); postedAt != test.want {
				t.Errorf("stored %q, list says %q: posted_at = %q, want %q", test.stored, test.listDate, postedAt, test.want)
			}
		})
	}
}

// A row the detail stage never touched takes the list's values every time,
// even when only the offices change (Greenhouse sends location and offices
// as two separate fields, so the hash can stay the same).
func TestRun_ListOfficesUpdateWithoutDetail(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	listed := job("1", "GPU Engineer")
	listed.Offices = []string{"Example City"}
	src.set("acme", listed)
	run(t, db, src, t1)

	moved := listed
	moved.Offices = []string{"Example City", "Other City"} // same location, same hash
	src.set("acme", moved)
	run(t, db, src, t2)

	if _, offices := placesOf(t, db, acme, "1"); offices != `["Example City","Other City"]` {
		t.Errorf("offices = %s, want the list's new offices", offices)
	}
}

// ---------------------------------------------------------------------------
// 2. Delisting
// ---------------------------------------------------------------------------

// A job missing from a SUCCESSFUL fetch gets delisted_at.
func TestRun_DelistsMissingJobs(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "Stays"), job("2", "Goes away"))
	run(t, db, src, t1)

	src.set("acme", job("1", "Stays"))
	run(t, db, src, t2)

	if d := getJob(t, db, acme, "1").DelistedAt; d.Valid {
		t.Errorf("job 1 still listed but delisted_at = %s", d.String)
	}
	if d := getJob(t, db, acme, "2").DelistedAt; !d.Valid || d.String != ts(t2) {
		t.Errorf("job 2 delisted_at = %v, want %s", d, ts(t2))
	}
}

// An empty board is a successful fetch: every job of that company is delisted.
func TestRun_EmptyBoardDelistsAll(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "A"), job("2", "B"))
	run(t, db, src, t1)

	src.set("acme") // zero jobs, nil error
	run(t, db, src, t2)

	for _, id := range []string{"1", "2"} {
		if d := getJob(t, db, acme, id).DelistedAt; !d.Valid {
			t.Errorf("job %s not delisted after empty board", id)
		}
	}
}

// A FAILED fetch never delists anything and doesn't touch last_seen_at.
func TestRun_FailedFetchDelistsNothing(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "A"))
	run(t, db, src, t1)

	src.fail("acme", errors.New("network down"))
	run(t, db, src, t2)

	j := getJob(t, db, acme, "1")
	if j.DelistedAt.Valid {
		t.Errorf("failed fetch delisted job: delisted_at = %s", j.DelistedAt.String)
	}
	if j.LastSeenAt != ts(t1) {
		t.Errorf("last_seen_at = %s, want unchanged %s", j.LastSeenAt, ts(t1))
	}
}

// Delisting only touches the company that was fetched.
func TestRun_DelistingIsPerCompany(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	beta := addCompany(t, db, "beta", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "A"))
	src.set("beta", job("9", "B"))
	run(t, db, src, t1)

	src.set("acme") // acme's board is now empty; beta unchanged
	run(t, db, src, t2)

	if d := getJob(t, db, beta, "9").DelistedAt; d.Valid {
		t.Errorf("beta's job delisted because acme's board emptied")
	}
	if d := getJob(t, db, acme, "1").DelistedAt; !d.Valid {
		t.Errorf("acme's job not delisted")
	}
}

// If the clock steps back between runs (e.g. an NTP correction), a job
// missing from the later run is still delisted, even though its old
// last_seen_at is later than the new run's time.
func TestRun_DelistsWhenClockGoesBack(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "Stays"), job("2", "Goes away"))
	run(t, db, src, t2)

	src.set("acme", job("1", "Stays"))
	run(t, db, src, t1) // earlier than the first run

	if d := getJob(t, db, acme, "1").DelistedAt; d.Valid {
		t.Errorf("job 1 still listed but delisted_at = %s", d.String)
	}
	if d := getJob(t, db, acme, "2").DelistedAt; !d.Valid || d.String != ts(t1) {
		t.Errorf("job 2 delisted_at = %v, want %s", d, ts(t1))
	}
}

// A delisted job that shows up again is listed again.
func TestRun_RelistedJobClearsDelistedAt(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "A"))
	run(t, db, src, t1)
	src.set("acme")
	run(t, db, src, t2)

	src.set("acme", job("1", "A"))
	run(t, db, src, t3)

	j := getJob(t, db, acme, "1")
	if j.DelistedAt.Valid {
		t.Errorf("re-listed job still has delisted_at = %s", j.DelistedAt.String)
	}
	if j.LastSeenAt != ts(t3) {
		t.Errorf("last_seen_at = %s, want %s", j.LastSeenAt, ts(t3))
	}
}

// is_listed is saved on insert and follows the ATS on update. A hidden
// (unlisted) job is still open: it is never delisted for being hidden.
func TestRun_SavesIsListed(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()

	hidden := job("2", "B")
	hidden.Hidden = true
	src.set("acme", job("1", "A"), hidden)
	run(t, db, src, t1)

	isListed := func(id string) int {
		t.Helper()
		var v int
		if err := db.QueryRow(`SELECT is_listed FROM jobs WHERE company_id = ? AND source_job_id = ?`,
			acme, id).Scan(&v); err != nil {
			t.Fatalf("job %s: %v", id, err)
		}
		return v
	}
	if got := isListed("1"); got != 1 {
		t.Errorf("listed job: is_listed = %d, want 1", got)
	}
	if got := isListed("2"); got != 0 {
		t.Errorf("hidden job: is_listed = %d, want 0", got)
	}
	if j := getJob(t, db, acme, "2"); j.DelistedAt.Valid {
		t.Errorf("hidden job was delisted at %s; hidden is not gone", j.DelistedAt.String)
	}

	// The company flips both jobs; the next poll must save the new values.
	shown := job("2", "B")
	nowHidden := job("1", "A")
	nowHidden.Hidden = true
	src.set("acme", nowHidden, shown)
	run(t, db, src, t2)

	if got := isListed("1"); got != 0 {
		t.Errorf("after hiding: is_listed = %d, want 0", got)
	}
	if got := isListed("2"); got != 1 {
		t.Errorf("after showing: is_listed = %d, want 1", got)
	}
}

// ---------------------------------------------------------------------------
// 3. Company bookkeeping: last_polled_at, last_success_at, consecutive_failures
// ---------------------------------------------------------------------------

func TestRun_CompanyBookkeeping(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()

	// success
	src.set("acme", job("1", "A"))
	run(t, db, src, t1)
	c := getCompany(t, db, acme)
	if c.LastPolledAt.String != ts(t1) || c.LastSuccessAt.String != ts(t1) || c.ConsecutiveFailures != 0 {
		t.Fatalf("after success: %+v, want polled=success=%s, failures=0", c, ts(t1))
	}

	// two failures: counter goes up, last_success_at stays
	src.fail("acme", errors.New("boom"))
	run(t, db, src, t2)
	run(t, db, src, t3)
	c = getCompany(t, db, acme)
	if c.ConsecutiveFailures != 2 {
		t.Errorf("consecutive_failures = %d, want 2", c.ConsecutiveFailures)
	}
	if c.LastPolledAt.String != ts(t3) {
		t.Errorf("last_polled_at = %s, want %s (a failed poll is still a poll)", c.LastPolledAt.String, ts(t3))
	}
	if c.LastSuccessAt.String != ts(t1) {
		t.Errorf("last_success_at = %s, want unchanged %s", c.LastSuccessAt.String, ts(t1))
	}

	// success again: counter resets
	src.set("acme", job("1", "A"))
	t4 := t3.Add(30 * time.Minute)
	run(t, db, src, t4)
	if c = getCompany(t, db, acme); c.ConsecutiveFailures != 0 {
		t.Errorf("consecutive_failures = %d after success, want reset to 0", c.ConsecutiveFailures)
	}
}

// A 429 is not the company's fault: it is logged and counts as a poll, but
// consecutive_failures is left alone (not raised, not reset) and nothing is
// delisted. See docs/todo.md, "Rate limits (429)".
func TestRun_RateLimitedIsNotAFailure(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()

	src.set("acme", job("1", "A"))
	run(t, db, src, t1) // success
	src.fail("acme", errors.New("boom"))
	run(t, db, src, t2) // a real failure: consecutive_failures = 1

	// Wrapped like the Greenhouse client does it; checked with errors.Is.
	src.fail("acme", fmt.Errorf("greenhouse acme: status 429: %w", source.ErrRateLimited))
	run(t, db, src, t3) // Run must still return nil

	c := getCompany(t, db, acme)
	if c.ConsecutiveFailures != 1 {
		t.Errorf("consecutive_failures = %d after a 429, want unchanged 1", c.ConsecutiveFailures)
	}
	if c.LastPolledAt.String != ts(t3) {
		t.Errorf("last_polled_at = %s, want %s (a rate-limited poll is still a poll)", c.LastPolledAt.String, ts(t3))
	}
	if c.LastSuccessAt.String != ts(t1) {
		t.Errorf("last_success_at = %s, want unchanged %s", c.LastSuccessAt.String, ts(t1))
	}
	if j := getJob(t, db, acme, "1"); j.DelistedAt.Valid || j.LastSeenAt != ts(t1) {
		t.Errorf("job after a 429 = %+v, want listed, last_seen_at %s", j, ts(t1))
	}
}

// ---------------------------------------------------------------------------
// 4. Failure isolation: one bad company never stops the others
// ---------------------------------------------------------------------------

func TestRun_OneFailureDoesNotStopOthers(t *testing.T) {
	db := newTestDB(t)
	addCompany(t, db, "bad", "greenhouse", true)
	good := addCompany(t, db, "good", "greenhouse", true)
	src := newFakeSource()
	src.fail("bad", fmt.Errorf("greenhouse bad: status 404: %w", source.ErrNotFound))
	src.set("good", job("1", "A"))

	run(t, db, src, t1) // must not return an error

	if n := countJobs(t, db, good); n != 1 {
		t.Errorf("good company has %d jobs, want 1", n)
	}
}

// A company whose ATS has no Source (e.g. "lever" before the Lever client
// exists) counts as a failed fetch, not a panic or a Run error.
func TestRun_UnknownATSIsAFailure(t *testing.T) {
	db := newTestDB(t)
	lev := addCompany(t, db, "levco", "lever", true)
	good := addCompany(t, db, "good", "greenhouse", true)
	src := newFakeSource()
	src.set("good", job("1", "A"))

	run(t, db, src, t1)

	if c := getCompany(t, db, lev); c.ConsecutiveFailures != 1 {
		t.Errorf("lever company consecutive_failures = %d, want 1", c.ConsecutiveFailures)
	}
	if n := countJobs(t, db, good); n != 1 {
		t.Errorf("good company has %d jobs, want 1", n)
	}
}

func TestRun_SkipsInactiveCompanies(t *testing.T) {
	db := newTestDB(t)
	addCompany(t, db, "paused", "greenhouse", false)
	src := newFakeSource()
	src.set("paused", job("1", "A"))

	run(t, db, src, t1)

	if n := src.calls["paused"]; n != 0 {
		t.Errorf("inactive company fetched %d times, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// 5. Worker pool: bounded concurrency + per-company timeout
// ---------------------------------------------------------------------------

// With WorkersPerATS = 3 and 10 slow companies of one ATS, at most 3
// fetches run at once, and more than 1 (so it really is concurrent).
func TestRun_BoundedConcurrency(t *testing.T) {
	db := newTestDB(t)
	src := newFakeSource()
	src.delay = 30 * time.Millisecond
	for i := range 10 {
		slug := fmt.Sprintf("c%d", i)
		addCompany(t, db, slug, "greenhouse", true)
		src.set(slug, job("1", "A"))
	}

	cfg := Config{WorkersPerATS: 3, FetchTimeout: time.Second, Now: func() time.Time { return t1 }}
	if err := runCfg(db, src, cfg); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if src.maxInFlight > 3 {
		t.Errorf("max concurrent fetches = %d, want ≤ 3", src.maxInFlight)
	}
	if src.maxInFlight < 2 {
		t.Errorf("max concurrent fetches = %d, want ≥ 2 (fetches should run in parallel)", src.maxInFlight)
	}
	for i := range 10 {
		if n := src.calls[fmt.Sprintf("c%d", i)]; n != 1 {
			t.Errorf("c%d fetched %d times, want exactly 1", i, n)
		}
	}
}

// A company that hangs is cut off after FetchTimeout, counted as a
// failure, and doesn't hold up the run.
func TestRun_PerCompanyTimeout(t *testing.T) {
	db := newTestDB(t)
	slow := addCompany(t, db, "slow", "greenhouse", true)
	fast := addCompany(t, db, "fast", "greenhouse", true)
	src := newFakeSource()
	src.block["slow"] = true
	src.set("fast", job("1", "A"))

	cfg := Config{WorkersPerATS: 2, FetchTimeout: 50 * time.Millisecond, Now: func() time.Time { return t1 }}
	start := time.Now()
	if err := runCfg(db, src, cfg); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Run took %v; the slow company should be cut off after 50ms", d)
	}

	if c := getCompany(t, db, slow); c.ConsecutiveFailures != 1 {
		t.Errorf("slow company consecutive_failures = %d, want 1", c.ConsecutiveFailures)
	}
	if n := countJobs(t, db, fast); n != 1 {
		t.Errorf("fast company has %d jobs, want 1", n)
	}
}

// ---------------------------------------------------------------------------
// Per-source fetch deadline (source.SlowSource)
// ---------------------------------------------------------------------------

// probeSource is a plain source (no FetchTimeout method) that records the
// deadline its Fetch was given.
type probeSource struct {
	mu         sync.Mutex
	remaining  time.Duration // time left until the ctx deadline when Fetch began
	hasLimit   bool          // the ctx had a deadline at all
	work       time.Duration // how long Fetch needs; 0 = returns at once
	waitForCtx bool          // Fetch waits until ctx is done and returns its error
	ctxErr     error         // the ctx error Fetch saw, if any
}

func (p *probeSource) Name() string { return "probe" }

func (p *probeSource) Fetch(ctx context.Context, slug string) ([]source.Job, error) {
	deadline, hasLimit := ctx.Deadline()
	p.mu.Lock()
	p.hasLimit = hasLimit
	if hasLimit {
		p.remaining = time.Until(deadline)
	}
	work, waitForCtx := p.work, p.waitForCtx
	p.mu.Unlock()

	if waitForCtx {
		<-ctx.Done()
		p.mu.Lock()
		p.ctxErr = ctx.Err()
		p.mu.Unlock()
		return nil, ctx.Err()
	}
	if work > 0 {
		select {
		case <-time.After(work):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return []source.Job{}, nil
}

// slowProbeSource is a probeSource that names its own deadline.
type slowProbeSource struct {
	*probeSource
	timeout time.Duration
}

func (s slowProbeSource) FetchTimeout() time.Duration { return s.timeout }

// runTwoSources polls one company on a plain source and one on a slow source.
func runTwoSources(t *testing.T, db *sql.DB, plain, slow source.Source, cfg Config) (plainID, slowID int64) {
	t.Helper()
	plainID = addCompany(t, db, "plain-co", "greenhouse", true)
	slowID = addCompany(t, db, "slow-co", "workday", true)
	p := New(db, map[string]source.Source{"greenhouse": plain, "workday": slow}, cfg)
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return plainID, slowID
}

func TestRun_SlowSourceGetsItsOwnDeadline(t *testing.T) {
	db := newTestDB(t)
	plain := &probeSource{}
	slow := slowProbeSource{probeSource: &probeSource{}, timeout: 5 * time.Minute}
	cfg := Config{WorkersPerATS: 2, FetchTimeout: 8 * time.Second, Now: func() time.Time { return t1 }}
	runTwoSources(t, db, plain, slow, cfg)

	if !slow.hasLimit || slow.remaining < 4*time.Minute+50*time.Second || slow.remaining > 5*time.Minute {
		t.Errorf("slow source saw a deadline %v away (set: %v), want about 5 minutes", slow.remaining, slow.hasLimit)
	}
	if !plain.hasLimit || plain.remaining < 4*time.Second || plain.remaining > 8*time.Second {
		t.Errorf("plain source saw a deadline %v away (set: %v), want about Config.FetchTimeout (8s)", plain.remaining, plain.hasLimit)
	}
}

func TestRun_SlowSourceDeadlineHoldsWhenConfigTimeoutIsTiny(t *testing.T) {
	db := newTestDB(t)
	plain := &probeSource{}
	slow := slowProbeSource{probeSource: &probeSource{work: 100 * time.Millisecond}, timeout: 5 * time.Minute}
	cfg := Config{WorkersPerATS: 2, FetchTimeout: 20 * time.Millisecond, Now: func() time.Time { return t1 }}
	plain.waitForCtx = true
	plainID, slowID := runTwoSources(t, db, plain, slow, cfg)

	if c := getCompany(t, db, slowID); c.ConsecutiveFailures != 0 {
		t.Errorf("slow company consecutive_failures = %d, want 0: its own 5-minute deadline applies, not the 20ms one", c.ConsecutiveFailures)
	}
	if c := getCompany(t, db, plainID); c.ConsecutiveFailures != 1 {
		t.Errorf("plain company consecutive_failures = %d, want 1: it waited past the 20ms deadline", c.ConsecutiveFailures)
	}
	if !errors.Is(plain.ctxErr, context.DeadlineExceeded) {
		t.Errorf("plain source saw ctx error %v, want context.DeadlineExceeded", plain.ctxErr)
	}
}
