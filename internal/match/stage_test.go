package match

// Failing tests for issue #5: the pre-filter stage (temp DB).
// You write the stage, then connect it in adapter_test.go.
//
// Rules these tests check:
//   - Only jobs whose applications row is in state 'new' are read.
//   - Drop → state 'filtered_out', reason saved, state_changed_at = now.
//   - Keep → state 'kept' (the detail stage makes it 'detailed' later), reason NULL,
//     state_changed_at = now.
//   - NULL location, departments or employment_type is missing data: never an
//     error, never a reason to drop.
//   - A hidden job (is_listed = 0) is treated like any other.
//   - Other states (e.g. 'scored') are not touched.
//   - One log line per drop: match: prefilter drop job=<id> title="<title>" reason=<reason>
//   - One summary line: match: prefilter checked=N dropped=N kept=N
//   - A second run finds nothing in state 'new' and changes nothing.
//   - A run that fails half-way changes nothing and logs no drop.
//   - Unreadable departments are missing data: the job is still judged.

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/store"
)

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

// testJob is one row for the jobs table. A nil pointer is stored as NULL.
type testJob struct {
	title          string
	location       *string
	offices        *string // JSON array
	departments    *string // JSON array
	employmentType *string
	hidden         bool
	state          string // applications.state
}

func str(s string) *string { return &s }

// addJob inserts a job and its applications row, and returns jobs.id.
func addJob(t *testing.T, db *sql.DB, companyID int64, n int, j testJob) int64 {
	t.Helper()
	const seen = "2026-11-01T00:00:00Z"
	res, err := db.Exec(`
		INSERT INTO jobs (company_id, source_job_id, title, location, url, content_hash,
		                  first_seen_at, last_seen_at, content_changed_at,
		                  offices, departments, employment_type, is_listed)
		VALUES (?, ?, ?, ?, ?, 'hash', ?, ?, ?, ?, ?, ?, ?)`,
		companyID, fmt.Sprint(n), j.title, j.location, fmt.Sprintf("https://example.com/jobs/%d", n),
		seen, seen, seen, j.offices, j.departments, j.employmentType, !j.hidden)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := db.Exec(`INSERT INTO applications (job_id, state, state_changed_at) VALUES (?, ?, ?)`,
		id, j.state, seen); err != nil {
		t.Fatal(err)
	}
	return id
}

type stageRow struct {
	State, StateChangedAt string
	Reason                sql.NullString
}

func getStage(t *testing.T, db *sql.DB, jobID int64) stageRow {
	t.Helper()
	var r stageRow
	if err := db.QueryRow(`SELECT state, state_changed_at, reason FROM applications WHERE job_id = ?`, jobID).
		Scan(&r.State, &r.StateChangedAt, &r.Reason); err != nil {
		t.Fatalf("applications row of job %d: %v", jobID, err)
	}
	return r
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

func TestStage(t *testing.T) {
	db := newTestDB(t)
	res, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES ('Example', 'ashby', 'example')`)
	if err != nil {
		t.Fatal(err)
	}
	companyID, _ := res.LastInsertId()

	usRemote := addJob(t, db, companyID, 1, testJob{
		title: "GPU Cluster Architect", location: str("Remote - United States"), state: "new"})
	amsterdam := addJob(t, db, companyID, 2, testJob{
		title: "Senior Infrastructure Engineer, GPU Clusters", location: str("Amsterdam, Netherlands; Remote - Europe"),
		offices: str(`["Amsterdam, Netherlands"]`), departments: str(`["Infrastructure","SRE"]`),
		employmentType: str("FullTime"), state: "new"})
	recruiter := addJob(t, db, companyID, 3, testJob{
		title: "Recruiter, Data Center Operations", state: "new"}) // NULL location
	hidden := addJob(t, db, companyID, 4, testJob{
		title: "HPC Engineer", location: str("Remote - Europe"), employmentType: str("Contract"),
		hidden: true, state: "new"})
	allNull := addJob(t, db, companyID, 5, testJob{
		title: "Infrastructure Software Engineer", state: "new"}) // NULL location, offices, departments, type
	finance := addJob(t, db, companyID, 7, testJob{
		title: "Fixed Assets Lead", location: str("Amsterdam, Netherlands"),
		departments: str(`["G&A","Finance"]`), state: "new"})
	scored := addJob(t, db, companyID, 6, testJob{
		title: "Account Executive", location: str("San Francisco, CA"), state: "scored"})

	buf := captureLog(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	if err := callStage(ctx, db, words, now); err != nil {
		t.Fatalf("stage: %v", err)
	}

	t.Run("dropped jobs", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			id     int64
			prefix string
		}{
			{"us remote", usRemote, byLocation},
			{"recruiter with NULL location", recruiter, byTitle},
			{"finance department", finance, byDept},
		} {
			r := getStage(t, db, c.id)
			if r.State != "filtered_out" || r.StateChangedAt != nowStr {
				t.Errorf("%s: state %q at %q, want filtered_out at %q", c.name, r.State, r.StateChangedAt, nowStr)
			}
			if !r.Reason.Valid || !strings.HasPrefix(r.Reason.String, c.prefix) {
				t.Errorf("%s: reason %v, want it to start with %q", c.name, r.Reason, c.prefix)
			}
		}
	})

	t.Run("kept jobs", func(t *testing.T) {
		for _, c := range []struct {
			name string
			id   int64
		}{
			{"amsterdam", amsterdam},
			{"hidden contract", hidden},
			{"all fields NULL", allNull},
		} {
			r := getStage(t, db, c.id)
			if r.State != "kept" || r.StateChangedAt != nowStr {
				t.Errorf("%s: state %q at %q, want kept at %q", c.name, r.State, r.StateChangedAt, nowStr)
			}
			if r.Reason.Valid {
				t.Errorf("%s: reason %q, want NULL", c.name, r.Reason.String)
			}
		}
	})

	t.Run("other states untouched", func(t *testing.T) {
		r := getStage(t, db, scored)
		if r.State != "scored" || r.StateChangedAt == nowStr {
			t.Errorf("scored job: state %q at %q, want scored, unchanged", r.State, r.StateChangedAt)
		}
	})

	t.Run("log", func(t *testing.T) {
		out := buf.String()
		for _, want := range []string{
			fmt.Sprintf(`match: prefilter drop job=%d title="GPU Cluster Architect" reason=location: `, usRemote),
			fmt.Sprintf(`match: prefilter drop job=%d title="Recruiter, Data Center Operations" reason=title: `, recruiter),
			fmt.Sprintf(`match: prefilter drop job=%d title="Fixed Assets Lead" reason=department: `, finance),
			"match: prefilter checked=6 dropped=3 kept=3",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("log is missing %q\nlog:\n%s", want, out)
			}
		}
		if n := strings.Count(out, "match: prefilter drop "); n != 3 {
			t.Errorf("%d drop lines, want 3\nlog:\n%s", n, out)
		}
	})

	t.Run("second run does nothing", func(t *testing.T) {
		buf.Reset()
		later := now.Add(30 * time.Minute)
		if err := callStage(ctx, db, words, later); err != nil {
			t.Fatalf("second stage run: %v", err)
		}
		for _, id := range []int64{usRemote, amsterdam, recruiter, hidden, allNull, finance} {
			if r := getStage(t, db, id); r.StateChangedAt != nowStr {
				t.Errorf("job %d: state_changed_at %q, want %q (unchanged)", id, r.StateChangedAt, nowStr)
			}
		}
		if out := buf.String(); !strings.Contains(out, "match: prefilter checked=0 dropped=0 kept=0") {
			t.Errorf("second run log should say checked=0 dropped=0 kept=0\nlog:\n%s", out)
		}
	})
}

// addCompany inserts one company and returns companies.id.
func addCompany(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	res, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES ('Example', 'ashby', 'example')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// A run that fails on its second update must undo the first one, and
// must not log a drop that was never saved.
func TestStage_FailedRunChangesNothing(t *testing.T) {
	db := newTestDB(t)
	companyID := addCompany(t, db)
	first := addJob(t, db, companyID, 1, testJob{
		title: "GPU Cluster Architect", location: str("Remote - United States"), state: "new"})
	second := addJob(t, db, companyID, 2, testJob{
		title: "HPC Engineer", location: str("Remote - Europe"), state: "new"})

	// Make the update of the second job fail inside the transaction.
	if _, err := db.Exec(fmt.Sprintf(`
		CREATE TRIGGER fail_second BEFORE UPDATE ON applications
		WHEN NEW.job_id = %d
		BEGIN SELECT RAISE(ABORT, 'test: update refused'); END`, second)); err != nil {
		t.Fatal(err)
	}

	buf := captureLog(t)
	now := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	if err := callStage(context.Background(), db, words, now); err == nil {
		t.Fatal("stage: err = nil, want the update error")
	}

	for _, id := range []int64{first, second} {
		if r := getStage(t, db, id); r.State != "new" || r.Reason.Valid {
			t.Errorf("job %d: state %q, reason %v, want new and NULL (rolled back)", id, r.State, r.Reason)
		}
	}
	if out := buf.String(); strings.Contains(out, "match: prefilter drop ") {
		t.Errorf("log shows a drop that was rolled back:\n%s", out)
	}
}

// Broken JSON in jobs.departments is missing data: the job is judged by
// its other fields, and the run does not fail.
func TestStage_UnreadableDepartments(t *testing.T) {
	db := newTestDB(t)
	companyID := addCompany(t, db)
	kept := addJob(t, db, companyID, 1, testJob{
		title: "HPC Engineer", location: str("Remote - Europe"),
		departments: str(`not json`), state: "new"})
	droppedByTitle := addJob(t, db, companyID, 2, testJob{
		title: "Recruiter, Data Center Operations", location: str("Remote - Europe"),
		departments: str(`{"name": "Finance"}`), state: "new"}) // JSON, but not an array

	captureLog(t)
	now := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	if err := callStage(context.Background(), db, words, now); err != nil {
		t.Fatalf("stage: %v", err)
	}

	if r := getStage(t, db, kept); r.State != "kept" {
		t.Errorf("job with broken departments: state %q, want kept", r.State)
	}
	r := getStage(t, db, droppedByTitle)
	if r.State != "filtered_out" || !strings.HasPrefix(r.Reason.String, byTitle) {
		t.Errorf("recruiter with broken departments: state %q, reason %q, want filtered_out by title",
			r.State, r.Reason.String)
	}
}
