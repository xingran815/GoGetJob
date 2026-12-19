package poller

// Tests for the last error of a board and the log lines about failing
// boards (issue #25). Rules:
//
//   - A failed fetch stores its error text in companies.last_error, at most
//     500 characters, without the board's name in front. A rate-limited
//     fetch (429) stores it too. A good fetch clears it, also when the save
//     after it fails.
//   - After the summary line, Run logs one line per active board of this run
//     whose last good read is more than 24 hours ago
//     (store.Company.FailingDays).
//
// All companies are made up.

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/source"
)

// getLastError reads companies.last_error of one company.
func getLastError(t *testing.T, db *sql.DB, companyID int64) sql.NullString {
	t.Helper()
	var lastError sql.NullString
	if err := db.QueryRow(`SELECT last_error FROM companies WHERE id = ?`, companyID).Scan(&lastError); err != nil {
		t.Fatal(err)
	}
	return lastError
}

func TestRun_LastErrorIsStoredAndClearedByAGoodFetch(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	noClient := addCompany(t, db, "beta", "lever", true) // no source for lever in these tests
	src := newFakeSource()
	wantLastError := func(companyID int64, want string) {
		t.Helper()
		if got := getLastError(t, db, companyID); got.String != want || got.Valid != (want != "") {
			t.Errorf("last_error of company %d = %+v, want %q", companyID, got, want)
		}
	}

	src.fail("acme", fmt.Errorf("greenhouse acme: status 404: %w", source.ErrNotFound))
	run(t, db, src, t1)
	wantLastError(acme, "status 404: board not found")
	wantLastError(noClient, `no source for ats "lever"`)

	src.fail("acme", fmt.Errorf("greenhouse acme: status 429 (no Retry-After): %w", source.ErrRateLimited))
	run(t, db, src, t2)
	wantLastError(acme, "status 429 (no Retry-After): rate limited")
	if c := getCompany(t, db, acme); c.ConsecutiveFailures != 1 {
		t.Errorf("consecutive_failures = %d after a 404 and a 429, want 1", c.ConsecutiveFailures)
	}

	src.set("acme", job("1", "GPU Engineer"))
	run(t, db, src, t3)
	wantLastError(acme, "")
}

func TestRun_LastErrorIsCutTo500Characters(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.fail("acme", errors.New("greenhouse acme: "+strings.Repeat("ü", 600)))

	run(t, db, src, t1)

	if got, want := getLastError(t, db, acme).String, strings.Repeat("ü", 500); got != want {
		t.Errorf("last_error has %d characters, want the first 500 of the error", len([]rune(got)))
	}
}

// A site can put any character into an error. A line break or an escape code
// would break the table of `company list` and the log.
func TestRun_LastErrorIsOneLineWithoutControlCharacters(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.fail("acme", errors.New("greenhouse acme: site query [a\nb\tc\x1b[2J\u202e]: status 400"))

	run(t, db, src, t1)

	if got, want := getLastError(t, db, acme).String, "site query [a b c [2J ]: status 400"; got != want {
		t.Errorf("last_error = %q, want %q", got, want)
	}
}

// setTimes sets when a company was added and last read. A lastSuccessAt of
// "" means never read.
func setTimes(t *testing.T, db *sql.DB, companyID int64, createdAt, lastSuccessAt string) {
	t.Helper()
	if _, err := db.Exec(`UPDATE companies SET created_at = ?, last_success_at = NULLIF(?, '') WHERE id = ?`,
		createdAt, lastSuccessAt, companyID); err != nil {
		t.Fatal(err)
	}
}

func TestRun_LogsOneLinePerBoardThatFailsForADay(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	hoursAgo := func(hours int) string { return ts(now.Add(-time.Duration(hours) * time.Hour)) }
	notFound := fmt.Errorf("greenhouse acme: status 404: %w", source.ErrNotFound)
	tests := []struct {
		name          string
		isOff         bool
		lastSuccessAt string // "" = never read
		createdAt     string
		fetchErr      error // nil = the board answers
		want          string
	}{
		{name: "last good read 25 hours ago", lastSuccessAt: hoursAgo(25), createdAt: hoursAgo(500), fetchErr: notFound,
			want: "poll: board failing for 1 day: company 1 greenhouse/acme: last good read 2026-12-04T11:00:00Z: status 404: board not found"},
		{name: "last good read 4 days ago", lastSuccessAt: hoursAgo(99), createdAt: hoursAgo(500), fetchErr: notFound,
			want: "poll: board failing for 4 days: company 1 greenhouse/acme: last good read 2026-12-01T09:00:00Z: status 404: board not found"},
		{name: "never read, added 25 hours ago", createdAt: hoursAgo(25), fetchErr: notFound,
			want: "poll: board failing for 1 day: company 1 greenhouse/acme: never read, added 2026-12-04T11:00:00Z: status 404: board not found"},
		{name: "a board that only answers 429", lastSuccessAt: hoursAgo(25), createdAt: hoursAgo(500),
			fetchErr: fmt.Errorf("greenhouse acme: status 429: %w", source.ErrRateLimited),
			want:     "poll: board failing for 1 day: company 1 greenhouse/acme: last good read 2026-12-04T11:00:00Z: status 429: rate limited"},
		// --- no line ---
		{name: "last good read 23 hours ago", lastSuccessAt: hoursAgo(23), createdAt: hoursAgo(500), fetchErr: notFound},
		{name: "a company that is off", isOff: true, lastSuccessAt: hoursAgo(99), createdAt: hoursAgo(500), fetchErr: notFound},
		{name: "a board that answers again in this run", lastSuccessAt: hoursAgo(99), createdAt: hoursAgo(500)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			acme := addCompany(t, db, "acme", "greenhouse", !tt.isOff)
			setTimes(t, db, acme, tt.createdAt, tt.lastSuccessAt)
			src := newFakeSource()
			src.fail("acme", tt.fetchErr)
			logged := captureLog(t)

			run(t, db, src, now)

			_, afterSummary, found := strings.Cut(logged.String(), " changed\n") // the end of the summary line
			if !found {
				t.Fatalf("no summary line in the log:\n%s", logged)
			}
			if tt.want == "" {
				if afterSummary != "" {
					t.Errorf("after the summary line: %q, want nothing", afterSummary)
				}
				return
			}
			if strings.Count(afterSummary, "\n") != 1 || !strings.HasSuffix(afterSummary, " "+tt.want+"\n") {
				t.Errorf("after the summary line:\n got  %q\n want one line %q", afterSummary, tt.want)
			}
		})
	}
}

// The board failed once, then answers again, but the save fails: the line
// still comes, and does not blame the old fetch error.
func TestRun_FailingLineForABoardThatCannotBeSaved(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	setTimes(t, db, acme, ts(t1), "")
	src := newFakeSource()
	src.fail("acme", fmt.Errorf("greenhouse acme: status 404: %w", source.ErrNotFound))
	run(t, db, src, t1)
	src.set("acme")
	if _, err := db.Exec(`
		CREATE TRIGGER fail_mark_success BEFORE UPDATE OF last_success_at ON companies
		BEGIN SELECT RAISE(ABORT, 'test: mark success fails'); END`); err != nil {
		t.Fatal(err)
	}
	logged := captureLog(t)

	err := runCfg(db, src, Config{Now: func() time.Time { return t1.Add(48 * time.Hour) }})

	if err == nil {
		t.Fatal("Run returned nil, want the save error")
	}
	want := "poll: board failing for 2 days: company 1 greenhouse/acme: never read, added " + ts(t1) + ": no fetch error stored"
	if !strings.Contains(logged.String(), want) {
		t.Errorf("log:\n%swant the line %q", logged, want)
	}
}
