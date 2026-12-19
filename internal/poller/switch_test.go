package poller

// Tests for companies that are switched off and on (issue #25). Rules:
//
//   - After activate, a good fetch lists the jobs it finds again; a job
//     that is gone from the board stays delisted.
//   - A company that is switched off while a poll fetches its board stays
//     as deactivate left it: the poll saves nothing for it. Else its jobs
//     would be listed again, and no later poll reads the board.
//   - A company that is switched on during a poll is not called failing by
//     that poll, which did not read its board.
//
// The switch itself is tested in internal/store/company_switch_test.go.
// All companies are made up.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

func TestRun_AfterActivateAGoodFetchListsTheJobsAgain(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "GPU Engineer"), job("2", "HPC Engineer"))
	run(t, db, src, t1)

	if _, err := store.DeactivateCompany(ctx, db, acme, t2); err != nil {
		t.Fatal(err)
	}
	run(t, db, src, t2) // reads no board: the company is off
	if j := getJob(t, db, acme, "1"); j.DelistedAt.String != ts(t2) {
		t.Fatalf("job 1 while the company is off: delisted_at = %v, want %s", j.DelistedAt, ts(t2))
	}

	if _, err := store.ActivateCompany(ctx, db, acme); err != nil {
		t.Fatal(err)
	}
	src.set("acme", job("1", "GPU Engineer")) // job 2 is gone
	run(t, db, src, t3)

	if j := getJob(t, db, acme, "1"); j.DelistedAt.Valid {
		t.Errorf("job 1 is on the board: delisted_at = %s, want NULL", j.DelistedAt.String)
	}
	if j := getJob(t, db, acme, "2"); j.DelistedAt.String != ts(t2) {
		t.Errorf("job 2 is gone: delisted_at = %v, want unchanged %s", j.DelistedAt, ts(t2))
	}
}

// deactivatingSource switches a company off while its board is fetched,
// like an owner who runs `company deactivate` during a poll.
type deactivatingSource struct {
	*fakeSource
	db        *sql.DB
	companyID int64
}

func (s *deactivatingSource) Fetch(ctx context.Context, slug string) ([]source.Job, error) {
	if _, err := store.DeactivateCompany(ctx, s.db, s.companyID, t2); err != nil {
		return nil, fmt.Errorf("test: %w", err)
	}
	return s.fakeSource.Fetch(ctx, slug)
}

func TestRun_CompanySwitchedOffDuringItsFetchIsLeftAlone(t *testing.T) {
	tests := []struct {
		name     string
		fetchErr error
	}{
		{"good fetch", nil},
		{"failed fetch", errors.New("greenhouse acme: status 500")},
		{"rate-limited fetch", fmt.Errorf("greenhouse acme: status 429: %w", source.ErrRateLimited)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			acme := addCompany(t, db, "acme", "greenhouse", true)
			src := newFakeSource()
			src.set("acme", job("1", "GPU Engineer"))
			run(t, db, src, t1)
			companyBefore := getCompany(t, db, acme)

			src.set("acme", job("1", "GPU Engineer"), job("2", "HPC Engineer"))
			src.fail("acme", tt.fetchErr)
			logged := captureLog(t)
			run(t, db, &deactivatingSource{fakeSource: src, db: db, companyID: acme}, t3)

			if j := getJob(t, db, acme, "1"); j.DelistedAt.String != ts(t2) || j.LastSeenAt != ts(t1) {
				t.Errorf("job 1 = %+v, want it as deactivate left it: delisted at %s", j, ts(t2))
			}
			if n := countJobs(t, db, acme); n != 1 {
				t.Errorf("%d jobs stored, want 1: the new job must not be saved", n)
			}
			if company := getCompany(t, db, acme); company != companyBefore {
				t.Errorf("company = %+v, want unchanged %+v", company, companyBefore)
			}
			if lastError := getLastError(t, db, acme); lastError.Valid {
				t.Errorf("last_error = %q, want NULL", lastError.String)
			}
			if want := "company 1 greenhouse/acme was switched off during its fetch"; tt.fetchErr == nil && !strings.Contains(logged.String(), want) {
				t.Errorf("log:\n%swant a line with %q", logged, want)
			}
		})
	}
}

// activatingSource switches a company on while another board is fetched.
type activatingSource struct {
	*fakeSource
	db        *sql.DB
	companyID int64
}

func (s *activatingSource) Fetch(ctx context.Context, slug string) ([]source.Job, error) {
	if _, err := store.ActivateCompany(ctx, s.db, s.companyID); err != nil {
		return nil, fmt.Errorf("test: %w", err)
	}
	return s.fakeSource.Fetch(ctx, slug)
}

func TestRun_CompanySwitchedOnDuringTheRunIsNotCalledFailing(t *testing.T) {
	db := newTestDB(t)
	addCompany(t, db, "acme", "greenhouse", true)
	beta := addCompany(t, db, "beta", "greenhouse", false)
	setTimes(t, db, beta, ts(t1.Add(-500*time.Hour)), ts(t1.Add(-99*time.Hour)))
	logged := captureLog(t)

	run(t, db, &activatingSource{fakeSource: newFakeSource(), db: db, companyID: beta}, t1)

	if strings.Contains(logged.String(), "board failing") {
		t.Errorf("log:\n%swant no failing board: this run did not read beta", logged)
	}
}
