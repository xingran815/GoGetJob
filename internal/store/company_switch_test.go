package store

// Tests for switching a company off and on (issue #25). Rules:
//
//   - DeactivateCompany sets active to 0 and delists the company's listed
//     jobs (delisted_at = now), both or neither. A company that is off
//     already gets its listed jobs delisted too (switched off by hand).
//   - It deletes nothing and leaves everything else alone: a job delisted
//     earlier keeps its time; applications, scores and the jobs of other
//     companies do not change.
//   - ActivateCompany sets active to 1, consecutive_failures to 0 and
//     last_error to NULL. It changes no job.
//   - A company that is already in the wanted state: no error, HasChanged
//     is false. Nothing is written, except the delisting above.
//   - An unknown id is ErrUnknownCompany.
//
// All companies and jobs are made up.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// switchedOffAt is 12:00 UTC on a machine whose clock runs one hour ahead:
// delisted_at must be stored in UTC.
var switchedOffAt = time.Date(2026, 12, 5, 13, 0, 0, 0, time.FixedZone("UTC+1", 60*60))

// addCompaniesWithJobs stores two active companies:
//
//	company 1  jobs 11 and 12 listed, job 13 delisted on 2026-12-02
//	company 2  job 21 listed
//
// Company 1 has failed 221 times. Every job has an applications row and a
// scores row.
func addCompaniesWithJobs(t *testing.T, db *sql.DB) {
	t.Helper()
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug, consecutive_failures, last_error)
		VALUES (1, 'Acme Compute', 'personio', 'acme', 221, 'status 404: board not found'),
		       (2, 'Beta Cloud', 'greenhouse', 'beta', 0, NULL)`)
	mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at, delisted_at)
		VALUES (11, 1, 'a', 't', 'u', 'h', '2026-11-01T00:00:00Z', '2026-12-01T09:30:00Z', NULL),
		       (12, 1, 'b', 't', 'u', 'h', '2026-11-01T00:00:00Z', '2026-12-01T09:30:00Z', NULL),
		       (13, 1, 'c', 't', 'u', 'h', '2026-11-01T00:00:00Z', '2026-11-20T00:00:00Z', '2026-12-02T00:00:00Z'),
		       (21, 2, 'a', 't', 'u', 'h', '2026-11-01T00:00:00Z', '2026-12-05T11:30:00Z', NULL)`)
	mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at, attempts)
		SELECT id, 'scored', '2026-11-03T00:00:00Z', 1 FROM jobs`)
	mustExec(t, db, `INSERT INTO scores (job_id, overall, categories, reasoning, model, prompt_version, created_at)
		SELECT id, 7.8, '{}', 'made-up reason', 'made-up-model', 'score-test', '2026-11-03T00:00:00Z' FROM jobs`)
}

// dump returns the rows of query as text, one line per row, to compare a
// table before and after.
func dump(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&lines, values...)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return lines.String()
}

// dumpDatabase returns every row of the tables a switch could touch.
func dumpDatabase(t *testing.T, db *sql.DB) string {
	t.Helper()
	var tables strings.Builder
	for _, table := range []string{"companies", "jobs", "applications", "scores"} {
		tables.WriteString(dump(t, db, `SELECT * FROM `+table))
	}
	return tables.String()
}

func TestDeactivateCompany_DelistsItsListedJobsAndTouchesNothingElse(t *testing.T) {
	db := openTestDB(t)
	addCompaniesWithJobs(t, db)
	const applicationsAndScores = `SELECT * FROM applications JOIN scores USING (job_id)`
	before := dump(t, db, applicationsAndScores)

	result, err := DeactivateCompany(context.Background(), db, 1, switchedOffAt)
	if err != nil {
		t.Fatalf("DeactivateCompany: %v", err)
	}

	if !result.HasChanged || result.DelistedJobs != 2 {
		t.Errorf("HasChanged = %t, DelistedJobs = %d, want true and 2", result.HasChanged, result.DelistedJobs)
	}
	if result.Company.Name != "Acme Compute" || result.Company.Active {
		t.Errorf("Company = %+v, want Acme Compute, not active", result.Company)
	}
	wantJobs := "11 2026-12-05T12:00:00Z\n" +
		"12 2026-12-05T12:00:00Z\n" +
		"13 2026-12-02T00:00:00Z\n" + // delisted before: keeps its time
		"21 <nil>\n" // another company's job
	if jobs := dump(t, db, `SELECT id, delisted_at FROM jobs ORDER BY id`); jobs != wantJobs {
		t.Errorf("jobs and their delisted_at:\n%swant:\n%s", jobs, wantJobs)
	}
	if active := dump(t, db, `SELECT id, active FROM companies ORDER BY id`); active != "1 0\n2 1\n" {
		t.Errorf("companies and their active:\n%swant company 1 off, company 2 on", active)
	}
	if after := dump(t, db, applicationsAndScores); after != before {
		t.Errorf("applications and scores changed:\n before\n%s after\n%s", before, after)
	}
}

// Before `company deactivate` existed, a board was switched off by hand
// (UPDATE companies SET active = 0), and its jobs stayed listed. The
// command must still delist them, or they keep getting detail requests,
// scoring calls and alerts.
func TestDeactivateCompany_SwitchedOffByHandStillDelistsItsJobs(t *testing.T) {
	db := openTestDB(t)
	addCompaniesWithJobs(t, db)
	mustExec(t, db, `UPDATE companies SET active = 0 WHERE id = 1`) // by hand: jobs 11 and 12 stay listed

	result, err := DeactivateCompany(context.Background(), db, 1, switchedOffAt)
	if err != nil {
		t.Fatalf("DeactivateCompany: %v", err)
	}

	if result.HasChanged || result.DelistedJobs != 2 {
		t.Errorf("HasChanged = %t, DelistedJobs = %d, want false (it was off already) and 2", result.HasChanged, result.DelistedJobs)
	}
	wantJobs := "11 2026-12-05T12:00:00Z\n" +
		"12 2026-12-05T12:00:00Z\n" +
		"13 2026-12-02T00:00:00Z\n" + // delisted before: keeps its time
		"21 <nil>\n" // another company's job
	if jobs := dump(t, db, `SELECT id, delisted_at FROM jobs ORDER BY id`); jobs != wantJobs {
		t.Errorf("jobs and their delisted_at:\n%swant:\n%s", jobs, wantJobs)
	}
}

func TestDeactivateCompany_FailedDelistingLeavesTheCompanyActive(t *testing.T) {
	db := openTestDB(t)
	addCompaniesWithJobs(t, db)
	mustExec(t, db, `CREATE TRIGGER fail_delisting BEFORE UPDATE OF delisted_at ON jobs
		BEGIN SELECT RAISE(ABORT, 'test: delisting fails'); END`)
	before := dumpDatabase(t, db)

	if _, err := DeactivateCompany(context.Background(), db, 1, switchedOffAt); err == nil {
		t.Fatal("err = nil, want the error of the failed delisting")
	}

	if after := dumpDatabase(t, db); after != before {
		t.Errorf("a failed deactivate changed the database:\n before\n%s after\n%s", before, after)
	}
}

func TestActivateCompany_StartsFreshAndChangesNoJob(t *testing.T) {
	db := openTestDB(t)
	addCompaniesWithJobs(t, db)
	if _, err := DeactivateCompany(context.Background(), db, 1, switchedOffAt); err != nil {
		t.Fatalf("DeactivateCompany: %v", err)
	}
	const jobRows = `SELECT * FROM jobs`
	before := dump(t, db, jobRows)

	result, err := ActivateCompany(context.Background(), db, 1)
	if err != nil {
		t.Fatalf("ActivateCompany: %v", err)
	}

	if !result.HasChanged {
		t.Error("HasChanged = false, want true")
	}
	company := result.Company
	if !company.Active || company.ConsecutiveFailures != 0 || company.LastError.Valid {
		t.Errorf("company = %+v, want active, 0 failures, no last error", company)
	}
	if after := dump(t, db, jobRows); after != before {
		t.Errorf("activate changed jobs:\n before\n%s after\n%s", before, after)
	}
}

func TestSwitchCompany_AlreadyInTheWantedStateChangesNothing(t *testing.T) {
	activate := func(db *sql.DB, companyID int64) (CompanySwitch, error) {
		return ActivateCompany(context.Background(), db, companyID)
	}
	deactivate := func(db *sql.DB, companyID int64) (CompanySwitch, error) {
		return DeactivateCompany(context.Background(), db, companyID, switchedOffAt.Add(time.Hour))
	}

	t.Run("activate an active company: its failures stay", func(t *testing.T) {
		db := openTestDB(t)
		addCompaniesWithJobs(t, db)
		wantUnchanged(t, db, activate)
	})
	t.Run("deactivate a second time: the jobs keep their first time", func(t *testing.T) {
		db := openTestDB(t)
		addCompaniesWithJobs(t, db)
		if _, err := DeactivateCompany(context.Background(), db, 1, switchedOffAt); err != nil {
			t.Fatalf("first DeactivateCompany: %v", err)
		}
		wantUnchanged(t, db, deactivate)
	})
}

// wantUnchanged runs switchCompany on company 1 and fails the test unless
// it says HasChanged = false and leaves the database as it was.
func wantUnchanged(t *testing.T, db *sql.DB, switchCompany func(*sql.DB, int64) (CompanySwitch, error)) {
	t.Helper()
	before := dumpDatabase(t, db)

	result, err := switchCompany(db, 1)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}

	if result.HasChanged || result.DelistedJobs != 0 || result.Company.ID != 1 {
		t.Errorf("result = %+v, want company 1 with HasChanged false and 0 delisted jobs", result)
	}
	if after := dumpDatabase(t, db); after != before {
		t.Errorf("the database changed:\n before\n%s after\n%s", before, after)
	}
}

func TestSwitchCompany_UnknownIDIsAnError(t *testing.T) {
	db := openTestDB(t)
	addCompaniesWithJobs(t, db)

	if _, err := DeactivateCompany(context.Background(), db, 99, switchedOffAt); !errors.Is(err, ErrUnknownCompany) {
		t.Errorf("DeactivateCompany(99): err = %v, want ErrUnknownCompany", err)
	}
	if _, err := ActivateCompany(context.Background(), db, 99); !errors.Is(err, ErrUnknownCompany) {
		t.Errorf("ActivateCompany(99): err = %v, want ErrUnknownCompany", err)
	}
}

// The rule for "failing for a day" (FailingDays). The web page (#75) asks
// the same function.
func TestFailingDays(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	hoursAgo := func(hours int) string {
		return now.Add(-time.Duration(hours) * time.Hour).Format(time.RFC3339)
	}
	tests := []struct {
		name         string
		isOff        bool
		hoursSinceOK int // last_success_at; 0 = never read
		hoursInList  int // created_at
		want         int
	}{
		{name: "last good read 23 hours ago", hoursSinceOK: 23, hoursInList: 500, want: 0},
		{name: "last good read exactly 24 hours ago", hoursSinceOK: 24, hoursInList: 500, want: 0},
		{name: "last good read 25 hours ago", hoursSinceOK: 25, hoursInList: 500, want: 1},
		{name: "last good read 4 days and 3 hours ago", hoursSinceOK: 99, hoursInList: 500, want: 4},
		{name: "never read, added 23 hours ago", hoursInList: 23, want: 0},
		{name: "never read, added 25 hours ago", hoursInList: 25, want: 1},
		{name: "switched off", isOff: true, hoursSinceOK: 99, hoursInList: 500, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			company := Company{Active: !tt.isOff, CreatedAt: hoursAgo(tt.hoursInList)}
			if tt.hoursSinceOK > 0 {
				company.LastSuccessAt = sql.NullString{String: hoursAgo(tt.hoursSinceOK), Valid: true}
			}
			got, err := company.FailingDays(now)
			if err != nil {
				t.Fatalf("FailingDays: %v", err)
			}
			if got != tt.want {
				t.Errorf("FailingDays = %d, want %d", got, tt.want)
			}
		})
	}

	t.Run("a time that cannot be read is an error, not a healthy board", func(t *testing.T) {
		if _, err := (Company{ID: 7, Active: true, CreatedAt: "yesterday"}).FailingDays(now); err == nil {
			t.Error("err = nil, want an error")
		}
	})
}
