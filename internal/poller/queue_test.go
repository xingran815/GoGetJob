package poller

// Failing tests for issue #1: the applications table as the work queue.
// You change upsert (and what calls it) until they pass.
//
// Rules these tests check:
//   - A first-seen job gets an applications row: state 'new'.
//   - jobs.content_changed_at = now on insert, and on update only when the
//     content_hash changed; otherwise it keeps its old value.
//   - Changed content while new, kept, detailed, filtered_out or scored → back to
//     'new': state_changed_at = now, attempts = 0, error and reason NULL.
//     The relevance check runs again: relevance_verdict and
//     relevance_score NULL, relevance_attempts 0 (#69).
//   - Changed content while notified or later → applications row untouched.
//   - Unchanged content → applications row untouched.
//   - A seen job with no applications row gets one (state new).
//   - An empty description from the source (a list-only source) never
//     overwrites a stored one: the description stays, the job does not count
//     as changed, content_changed_at and the applications row stay.
//   - A non-empty description still overwrites the stored one, and the job
//     counts as changed.
//   - All of it in the company's transaction: a failed save leaves no rows.
//   - departments, offices (JSON arrays) and posted_at are stored.
//   - An empty posted_at from the source never overwrites a stored date; a
//     repost date does (see upsert); a job first seen without a date is
//     stored without one.

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"gogetjob/internal/source"
)

type appRow struct {
	State, StateChangedAt string
	Error, Reason         sql.NullString
	Attempts              int
	RelevanceVerdict      sql.NullString
	RelevanceScore        sql.NullFloat64
	RelevanceAttempts     int
}

// getApp returns the applications row of a job; ok is false when there is none.
func getApp(t *testing.T, db *sql.DB, companyID int64, sourceJobID string) (r appRow, ok bool) {
	t.Helper()
	err := db.QueryRow(`
		SELECT a.state, a.state_changed_at, a.error, a.reason, a.attempts, a.relevance_verdict, a.relevance_score, a.relevance_attempts
		FROM applications a JOIN jobs j ON j.id = a.job_id
		WHERE j.company_id = ? AND j.source_job_id = ?`, companyID, sourceJobID).
		Scan(&r.State, &r.StateChangedAt, &r.Error, &r.Reason, &r.Attempts, &r.RelevanceVerdict, &r.RelevanceScore, &r.RelevanceAttempts)
	if err == sql.ErrNoRows {
		return r, false
	}
	if err != nil {
		t.Fatalf("applications row of %d/%s: %v", companyID, sourceJobID, err)
	}
	return r, true
}

// setApp puts a job's applications row into a given state, as a later
// stage (filter, scorer, Phase 3...) would, with an old error and reason.
func setApp(t *testing.T, db *sql.DB, companyID int64, sourceJobID, state string) {
	t.Helper()
	res, err := db.Exec(`
		UPDATE applications SET state = ?, attempts = 2, error = 'old error', reason = 'old reason',
		                        relevance_verdict = 'dropped', relevance_score = 2, relevance_attempts = 1
		WHERE job_id = (SELECT id FROM jobs WHERE company_id = ? AND source_job_id = ?)`,
		state, companyID, sourceJobID)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("setApp %s: %d rows changed, want 1 (is there an applications row?)", sourceJobID, n)
	}
}

func contentChangedAt(t *testing.T, db *sql.DB, companyID int64, sourceJobID string) string {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRow(`SELECT content_changed_at FROM jobs WHERE company_id = ? AND source_job_id = ?`,
		companyID, sourceJobID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s.String
}

func TestQueue_FirstSeenJobIsNew(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "GPU Engineer"), job("2", "HPC Engineer"))

	run(t, db, src, t1)

	for _, id := range []string{"1", "2"} {
		a, ok := getApp(t, db, acme, id)
		if !ok {
			t.Fatalf("job %s: no applications row, want state new", id)
		}
		if a.State != "new" || a.StateChangedAt != ts(t1) || a.Attempts != 0 || a.Error.Valid || a.Reason.Valid {
			t.Errorf("job %s: %+v, want state new at %s, attempts 0, no error, no reason", id, a, ts(t1))
		}
	}
	if got := contentChangedAt(t, db, acme, "1"); got != ts(t1) {
		t.Errorf("content_changed_at = %q, want %s (a new job counts as changed)", got, ts(t1))
	}
}

// Running again with the same content changes nothing in the queue:
// running twice gives the same result (idempotent).
func TestQueue_UnchangedJobIsUntouched(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "GPU Engineer"), job("2", "HPC Engineer"))
	run(t, db, src, t1)
	setApp(t, db, acme, "2", "scored")
	before1, _ := getApp(t, db, acme, "1")
	before2, _ := getApp(t, db, acme, "2")

	run(t, db, src, t2)

	if after, _ := getApp(t, db, acme, "1"); after != before1 {
		t.Errorf("job 1 (new): row changed without a content change:\n before %+v\n after  %+v", before1, after)
	}
	if after, _ := getApp(t, db, acme, "2"); after != before2 {
		t.Errorf("job 2 (scored): row changed without a content change:\n before %+v\n after  %+v", before2, after)
	}
	if got := contentChangedAt(t, db, acme, "1"); got != ts(t1) {
		t.Errorf("content_changed_at = %q, want unchanged %s", got, ts(t1))
	}
}

// Changed content resets Phase 2 states to 'new'; states from 'notified'
// on belong to later phases and are left alone.
func TestQueue_ChangedContent(t *testing.T) {
	tests := []struct {
		state string
		reset bool
	}{
		{"new", true},
		{"kept", true},
		{"detailed", true},
		{"filtered_out", true},
		{"scored", true},
		{"notified", false},
		{"approved", false},
		{"applying", false},
		{"submitted", false},
		{"failed", false},
		{"skipped", false},
	}
	for _, tt := range tests {
		t.Run(tt.state, func(t *testing.T) {
			db := newTestDB(t)
			acme := addCompany(t, db, "acme", "greenhouse", true)
			src := newFakeSource()
			src.set("acme", job("1", "GPU Engineer"))
			run(t, db, src, t1)
			setApp(t, db, acme, "1", tt.state)
			before, _ := getApp(t, db, acme, "1")

			edited := job("1", "GPU Engineer")
			edited.Description = "Build bigger GPU clusters."
			src.set("acme", edited)
			run(t, db, src, t2)

			if got := contentChangedAt(t, db, acme, "1"); got != ts(t2) {
				t.Errorf("content_changed_at = %q, want %s", got, ts(t2))
			}
			after, _ := getApp(t, db, acme, "1")
			if !tt.reset {
				if after != before {
					t.Errorf("%s must not be touched:\n before %+v\n after  %+v", tt.state, before, after)
				}
				return
			}
			want := appRow{State: "new", StateChangedAt: ts(t2)}
			if after != want {
				t.Errorf("after change from %s: %+v, want %+v (attempts 0, error and reason NULL, not checked)", tt.state, after, want)
			}
		})
	}
}

// A job that is delisted and comes back with the same content is the same
// job: not new, same first_seen_at, queue row untouched.
func TestQueue_RelistedJobIsNotNew(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "GPU Engineer"))
	run(t, db, src, t1)
	setApp(t, db, acme, "1", "scored")

	src.set("acme") // gone
	run(t, db, src, t2)
	before, _ := getApp(t, db, acme, "1")

	src.set("acme", job("1", "GPU Engineer")) // back, same content
	run(t, db, src, t3)

	if j := getJob(t, db, acme, "1"); j.FirstSeenAt != ts(t1) {
		t.Errorf("first_seen_at = %s, want unchanged %s", j.FirstSeenAt, ts(t1))
	}
	if after, _ := getApp(t, db, acme, "1"); after != before {
		t.Errorf("re-listed job's row changed:\n before %+v\n after  %+v", before, after)
	}
}

// The applications row is written in the company's transaction: if a later
// step of saveFetch fails, neither jobs nor applications rows are left.
func TestQueue_FailedSaveLeavesNoRows(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "GPU Engineer"))

	// Make markSuccess (the last step before Commit) fail.
	if _, err := db.Exec(`
		CREATE TRIGGER fail_mark_success BEFORE UPDATE OF last_success_at ON companies
		BEGIN SELECT RAISE(ABORT, 'test: mark success fails'); END`); err != nil {
		t.Fatal(err)
	}

	err := runCfg(db, src, Config{WorkersPerATS: 1, FetchTimeout: time.Second, Now: func() time.Time { return t1 }})
	if err == nil {
		t.Fatal("Run returned nil, want the save error")
	}
	if n := countJobs(t, db, acme); n != 0 {
		t.Errorf("%d jobs left after a failed save, want 0 (rollback)", n)
	}
	var apps int
	if err := db.QueryRow(`SELECT COUNT(*) FROM applications`).Scan(&apps); err != nil {
		t.Fatal(err)
	}
	if apps != 0 {
		t.Errorf("%d applications rows left after a failed save, want 0 (rollback)", apps)
	}
}

// Fields the fetchers already return are stored: departments and offices
// as JSON arrays, posted_at and employment_type as the ATS sends them.
// No departments → '[]'; no employment type → NULL (unknown).
func TestQueue_StoresJobFields(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	j := job("1", "GPU Engineer")
	j.Departments = []string{"Engineering", "Infra"}
	j.Offices = []string{"Munich, Germany"}
	j.PostedAt = "2026-11-01T09:00:00Z"
	j.EmploymentType = "Contract"
	src.set("acme", j, job("2", "No departments"))

	run(t, db, src, t1)

	get := func(id string) (depts, offices, posted, empType sql.NullString) {
		t.Helper()
		if err := db.QueryRow(`SELECT departments, offices, posted_at, employment_type FROM jobs
			WHERE company_id = ? AND source_job_id = ?`, acme, id).Scan(&depts, &offices, &posted, &empType); err != nil {
			t.Fatal(err)
		}
		return
	}
	d, o, p, e := get("1")
	if d.String != `["Engineering","Infra"]` || o.String != `["Munich, Germany"]` || p.String != "2026-11-01T09:00:00Z" ||
		e.String != "Contract" {
		t.Errorf("job 1: departments=%q offices=%q posted_at=%q employment_type=%q", d.String, o.String, p.String, e.String)
	}
	d, o, _, e = get("2")
	if d.String != "[]" || o.String != "[]" {
		t.Errorf("job 2: departments=%q offices=%q, want [] and [] (not null)", d.String, o.String)
	}
	if e.Valid {
		t.Errorf("job 2: employment_type = %q, want NULL (unknown)", e.String)
	}
}

// A source that stops telling the date (Workday: "Posted 30+ Days Ago")
// sends an empty posted_at. The stored date stays; a repost date replaces
// it; a job first seen without a date has none.
func TestQueue_EmptyPostedAtKeepsTheStoredDate(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()

	postedAt := func(id string) string {
		t.Helper()
		var posted sql.NullString
		if err := db.QueryRow(`SELECT posted_at FROM jobs
			WHERE company_id = ? AND source_job_id = ?`, acme, id).Scan(&posted); err != nil {
			t.Fatal(err)
		}
		return posted.String
	}
	withDate := func(id, date string) source.Job {
		j := job(id, "Job "+id)
		j.PostedAt = date
		return j
	}

	// Poll 1: job 1 and 3 have a date, job 2 has none.
	src.set("acme", withDate("1", "2026-11-01T00:00:00Z"), withDate("2", ""), withDate("3", "2026-11-01T00:00:00Z"))
	run(t, db, src, t1)
	if got := postedAt("2"); got != "" {
		t.Errorf("job 2, first seen without a date: posted_at = %q, want empty", got)
	}

	// Poll 2: job 1 lost its date, job 3 was reposted.
	src.set("acme", withDate("1", ""), withDate("2", ""), withDate("3", "2026-11-20T00:00:00Z"))
	run(t, db, src, t2)
	if got := postedAt("1"); got != "2026-11-01T00:00:00Z" {
		t.Errorf("job 1, date now empty at the source: posted_at = %q, want the stored 2026-11-01T00:00:00Z", got)
	}
	if got := postedAt("2"); got != "" {
		t.Errorf("job 2, never had a date: posted_at = %q, want empty", got)
	}
	if got := postedAt("3"); got != "2026-11-20T00:00:00Z" {
		t.Errorf("job 3, reposted: posted_at = %q, want 2026-11-20T00:00:00Z", got)
	}
}

// A listed job with no applications row (it was delisted when migration
// 003 queued the existing jobs) gets one as soon as it is seen again,
// changed or not: otherwise it would never be matched.
func TestQueue_JobWithoutQueueRowIsQueued(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%v", changed), func(t *testing.T) {
			db := newTestDB(t)
			acme := addCompany(t, db, "acme", "greenhouse", true)
			src := newFakeSource()
			src.set("acme", job("1", "GPU Engineer"))
			run(t, db, src, t1)
			if _, err := db.Exec(`DELETE FROM applications`); err != nil { // as if it predates 003
				t.Fatal(err)
			}

			back := job("1", "GPU Engineer")
			if changed {
				back.Description = "Build bigger GPU clusters."
			}
			src.set("acme", back)
			run(t, db, src, t2)

			a, ok := getApp(t, db, acme, "1")
			if !ok {
				t.Fatal("no applications row after the job was seen again, want state new")
			}
			if want := (appRow{State: "new", StateChangedAt: ts(t2)}); a != want {
				t.Errorf("got %+v, want %+v", a, want)
			}
		})
	}
}

// saveFetch reports how many jobs were new and how many changed, for the
// run summary. A first-seen job counts as new, not as changed.
func TestSaveFetch_CountsNewAndChanged(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	ctx := context.Background()

	got, err := saveFetch(ctx, db, acme, []source.Job{job("1", "A"), job("2", "B")}, ts(t1))
	if err != nil {
		t.Fatal(err)
	}
	if want := (upsertCounts{new: 2}); got != want {
		t.Errorf("first save: %+v, want %+v", got, want)
	}

	edited := job("2", "B")
	edited.Description = "Build bigger GPU clusters."
	got, err = saveFetch(ctx, db, acme, []source.Job{job("1", "A"), edited, job("3", "C")}, ts(t2))
	if err != nil {
		t.Fatal(err)
	}
	if want := (upsertCounts{new: 1, changed: 1}); got != want {
		t.Errorf("second save: %+v, want %+v (1 unchanged, 1 edited, 1 new)", got, want)
	}
}

// storedDescription returns jobs.description and jobs.detail_fetched_at of a job.
func storedDescription(t *testing.T, db *sql.DB, companyID int64, sourceJobID string) (description, detailFetchedAt sql.NullString) {
	t.Helper()
	if err := db.QueryRow(`SELECT description, detail_fetched_at FROM jobs
		WHERE company_id = ? AND source_job_id = ?`, companyID, sourceJobID).
		Scan(&description, &detailFetchedAt); err != nil {
		t.Fatal(err)
	}
	return description, detailFetchedAt
}

// A list-only source sends no description. The description the detail stage
// saved must survive the next poll, and the job must not count as changed
// (otherwise it would go back to 'new' and be fetched again every poll).
func TestQueue_EmptyDescriptionKeepsStoredOne(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	ctx := context.Background()
	listOnly := job("1", "GPU Engineer")
	listOnly.Description = "" // a list-only source
	if _, err := saveFetch(ctx, db, acme, []source.Job{listOnly}, ts(t1)); err != nil {
		t.Fatal(err)
	}

	// What the detail stage would have done.
	const stored = "We run GPU clusters."
	if _, err := db.Exec(`UPDATE jobs SET description = ?, detail_fetched_at = ?
		WHERE company_id = ? AND source_job_id = '1'`, stored, ts(t1), acme); err != nil {
		t.Fatal(err)
	}
	setApp(t, db, acme, "1", "detailed")
	before, _ := getApp(t, db, acme, "1")

	got, err := saveFetch(ctx, db, acme, []source.Job{listOnly}, ts(t2))
	if err != nil {
		t.Fatal(err)
	}

	if description, _ := storedDescription(t, db, acme, "1"); description.String != stored {
		t.Errorf("description = %q after a poll with an empty one, want the stored %q", description.String, stored)
	}
	if want := (upsertCounts{}); got != want {
		t.Errorf("counts = %+v, want %+v (nothing changed)", got, want)
	}
	if changedAt := contentChangedAt(t, db, acme, "1"); changedAt != ts(t1) {
		t.Errorf("content_changed_at = %q, want unchanged %s", changedAt, ts(t1))
	}
	if after, _ := getApp(t, db, acme, "1"); after != before {
		t.Errorf("applications row changed:\n before %+v\n after  %+v", before, after)
	}
}

// A source that sends descriptions (like Greenhouse) stays the truth: a new
// text replaces the stored one. Guards against over-fixing the empty case.
func TestQueue_NonEmptyDescriptionStillOverwrites(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	ctx := context.Background()
	first := job("1", "GPU Engineer")
	first.Description = "Old text."
	if _, err := saveFetch(ctx, db, acme, []source.Job{first}, ts(t1)); err != nil {
		t.Fatal(err)
	}

	edited := job("1", "GPU Engineer")
	edited.Description = "New text."
	got, err := saveFetch(ctx, db, acme, []source.Job{edited}, ts(t2))
	if err != nil {
		t.Fatal(err)
	}

	if description, _ := storedDescription(t, db, acme, "1"); description.String != "New text." {
		t.Errorf("description = %q, want %q", description.String, "New text.")
	}
	if want := (upsertCounts{changed: 1}); got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}
