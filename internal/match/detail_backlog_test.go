package match

// Tests for issue #30: how the detail stage works off a backlog.
//
//   A. Order: inside each ATS its companies take turns, then the ATSs take
//      turns; inside one company the lowest job id goes first. ATSs go by
//      name, companies by id. The cap is used in this order.
//   B. A pause of cfg.RequestDelay between the answer of one request and
//      the next request. None before the first request, none for a job
//      that gets no request. A cancelled run ends a pause at once.
//      Issue #35: cfg.SameCompanyDelay instead, when the request before
//      went to the same company.
//   D. A 429 stops the host of that request for the rest of the run: one
//      Workday company (each tenant has its own host), or every
//      SmartRecruiters company (one host). The 429 job's row stays as it
//      is, and it is in no counter. (Issue #32 also stops a host after 5
//      failures in a row: detail_stop_test.go.)
//   E. A stuck job (3 failed attempts) waits 24 hours after its last
//      failure (applications.last_failed_at), then gets 3 new tries. A job
//      stuck before migration 007 (no last_failed_at) is tried at once.
//
// Part C (the default cap of 500) is tested in cmd/gogetjob/config_test.go.
// All data here is made up.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/source"
)

// runDetailWith runs the stage with cfg and fails the test on an error.
func runDetailWith(t *testing.T, ctx context.Context, db *sql.DB, cfg DetailConfig) {
	t.Helper()
	if err := RunDetail(ctx, db, cfg, detailNow); err != nil {
		t.Fatalf("detail stage: %v", err)
	}
}

// wantSummary checks the stage's summary log line.
func wantSummary(t *testing.T, logOutput fmt.Stringer, want string) {
	t.Helper()
	if out := logOutput.String(); !strings.Contains(out, want) {
		t.Errorf("log is missing %q\nlog:\n%s", want, out)
	}
}

// ---------------------------------------------------------------------------
// A. Order: companies and ATSs take turns
// ---------------------------------------------------------------------------

// runBacklog runs the stage with cap maxRequests on the waiting jobs of the
// issue: ATS 1 has company A with 4 jobs and B with 2; ATS 2 has X with 3 and
// Y with 1. The job ids follow the old order A1 A2 A3 A4 B1 B2 X1 X2 X3 Y1.
// ATSs go by name, so ATS 1 is "smartrecruiters" and ATS 2 is "workday" (the
// issue's picture names them the other way round; only the name order
// counts). It returns the labels of the requests, in the order they went out.
func runBacklog(t *testing.T, maxRequests int) (askedInOrder string, logOutput fmt.Stringer) {
	t.Helper()
	db := newTestDB(t)
	logOutput = captureLog(t)
	labelOfJob := map[string]string{} // source_job_id → "A1", "X3", ...
	var asked []string
	sources := map[string]testDetailSource{}
	for _, ats := range []string{"smartrecruiters", "workday"} {
		fake := newFakeDetailSource(t, ats)
		// Requests go out one at a time, so the hooks never run together.
		fake.duringCall = func() {
			calls := fake.requests()
			asked = append(asked, labelOfJob[calls[len(calls)-1].sourceJobID])
		}
		sources[ats] = testDetailSource{fake, true}
	}

	n := 0
	for _, company := range []struct {
		ats, label string
		jobs       int
	}{
		{"smartrecruiters", "A", 4}, {"smartrecruiters", "B", 2},
		{"workday", "X", 3}, {"workday", "Y", 1},
	} {
		companyID := addDetailCompany(t, db, company.ats, strings.ToLower(company.label))
		for i := 1; i <= company.jobs; i++ {
			n++
			addDetailJob(t, db, companyID, n, detailJob{})
			labelOfJob[sourceJobIDOf(n)] = fmt.Sprintf("%s%d", company.label, i)
		}
	}

	runDetailStage(t, db, sources, maxRequests, detailNow)
	return strings.Join(asked, " "), logOutput
}

func TestDetail_CompaniesAndATSsTakeTurns(t *testing.T) {
	asked, _ := runBacklog(t, 10)

	if want := "A1 X1 B1 Y1 A2 X2 B2 X3 A3 A4"; asked != want {
		t.Errorf("requests went out as\n %s\nwant\n %s", asked, want)
	}
}

func TestDetail_CapSmallerThanBacklogIsShared(t *testing.T) {
	asked, logOutput := runBacklog(t, 2)

	if want := "A1 X1"; asked != want {
		t.Errorf("requests went out as %q, want %q (each ATS with waiting jobs gets one)", asked, want)
	}
	wantSummary(t, logOutput, "match: detail checked=10 fetched=2 dropped=0 failed=0 waiting=8 stuck=0")
}

// Companies go by companies.id, not by their lowest job id.
func TestDetail_CompaniesGoInCompanyIDOrder(t *testing.T) {
	db := newTestDB(t)
	older := addDetailCompany(t, db, "ashby", "acme")
	newer := addDetailCompany(t, db, "ashby", "example")
	addDetailJob(t, db, newer, 1, detailJob{}) // the lowest job id, of the newer company
	addDetailJob(t, db, older, 2, detailJob{})
	fake := newFakeDetailSource(t, "ashby")
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

	calls := fake.requests()
	if len(calls) != 2 || calls[0].slug != "acme" || calls[1].slug != "example" {
		t.Errorf("requests = %+v, want acme (company id %d) first, then example (id %d)", calls, older, newer)
	}
}

// A stuck job gets no request, so it takes no turn. Else the first ATS's
// two stuck jobs would take its first two turns, and cap 2 would go to the
// second ATS only.
func TestDetail_StuckJobsTakeNoTurn(t *testing.T) {
	db := newTestDB(t)
	first := addDetailCompany(t, db, "smartrecruiters", "acme")
	second := addDetailCompany(t, db, "workday", "example")
	addDetailJob(t, db, first, 1, detailJob{attempts: 3, lastFailedAt: str(recentFailure)}) // stuck
	addDetailJob(t, db, first, 2, detailJob{attempts: 3, lastFailedAt: str(recentFailure)}) // stuck
	addDetailJob(t, db, first, 3, detailJob{})
	for n := 4; n <= 6; n++ {
		addDetailJob(t, db, second, n, detailJob{})
	}
	fakeFirst := newFakeDetailSource(t, "smartrecruiters")
	fakeSecond := newFakeDetailSource(t, "workday")
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{
		"smartrecruiters": {fakeFirst, true}, "workday": {fakeSecond, true}}, 2, detailNow)

	if first, second := fakeFirst.requestCount(), fakeSecond.requestCount(); first != 1 || second != 1 {
		t.Errorf("requests: %d to smartrecruiters, %d to workday; want 1 and 1 (each ATS with waiting jobs gets one)", first, second)
	}
	wantSummary(t, logOutput, "match: detail checked=6 fetched=2 dropped=0 failed=0 waiting=2 stuck=2")
}

// ---------------------------------------------------------------------------
// B. The pause between two requests
// ---------------------------------------------------------------------------

// timedSource is an ATS with detail support that notes when each request
// started and when it answered. Requests go out one at a time: no lock.
type timedSource struct {
	fakeWithDetail
	startedAt, answeredAt []time.Time
}

func (s *timedSource) FetchDetail(ctx context.Context, slug string, ref source.JobRef) (source.Detail, error) {
	s.startedAt = append(s.startedAt, time.Now())
	detail, err := s.fakeWithDetail.FetchDetail(ctx, slug, ref)
	s.answeredAt = append(s.answeredAt, time.Now())
	return detail, err
}

func TestDetail_PauseAfterEachAnswer(t *testing.T) {
	const delay = 30 * time.Millisecond
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	for n := 1; n <= 3; n++ {
		addDetailJob(t, db, company, n, detailJob{})
	}
	timed := &timedSource{fakeWithDetail: fakeWithDetail{newFakeDetailSource(t, "ashby")}}
	captureLog(t)

	runDetailWith(t, context.Background(), db, DetailConfig{Sources: map[string]source.Source{"ashby": timed},
		MaxPerRun: 10, RequestTimeout: testDetailTimeout, RequestDelay: delay})

	if len(timed.startedAt) != 3 {
		t.Fatalf("%d requests, want 3", len(timed.startedAt))
	}
	for i := 1; i < 3; i++ {
		if gap := timed.startedAt[i].Sub(timed.answeredAt[i-1]); gap < delay {
			t.Errorf("request %d started %v after the answer before it, want at least %v", i+1, gap, delay)
		}
	}
}

// The turns give acme 1, globex 2, acme 3, acme 4: only acme 3 → acme 4
// is the same company twice in a row, so only that gap is the long one.
func TestDetail_SameCompanyPausesLonger(t *testing.T) {
	const sameCompanyDelay = 100 * time.Millisecond
	db := newTestDB(t)
	acme := addDetailCompany(t, db, "ashby", "acme")
	globex := addDetailCompany(t, db, "ashby", "globex")
	addDetailJob(t, db, acme, 1, detailJob{})
	addDetailJob(t, db, globex, 2, detailJob{})
	addDetailJob(t, db, acme, 3, detailJob{})
	addDetailJob(t, db, acme, 4, detailJob{})
	timed := &timedSource{fakeWithDetail: fakeWithDetail{newFakeDetailSource(t, "ashby")}}
	captureLog(t)

	runDetailWith(t, context.Background(), db, DetailConfig{Sources: map[string]source.Source{"ashby": timed},
		MaxPerRun: 10, RequestTimeout: testDetailTimeout, RequestDelay: 0, SameCompanyDelay: sameCompanyDelay})

	if len(timed.startedAt) != 4 {
		t.Fatalf("%d requests, want 4", len(timed.startedAt))
	}
	if gap := timed.startedAt[3].Sub(timed.answeredAt[2]); gap < sameCompanyDelay {
		t.Errorf("acme 3 → acme 4: next request %v after the answer, want at least %v", gap, sameCompanyDelay)
	}
}

// Only a request sent counts as "the request before". The turns give
// acme 1, globex 2 (429), acme 3, globex 4 (no request: its host is
// stopped), acme 5. The last request before acme 5 went to acme, so that
// gap is the long one, though the job just before it in the list is
// globex's.
func TestDetail_SameCompanyPauseCountsOnlyRequestsSent(t *testing.T) {
	const sameCompanyDelay = 100 * time.Millisecond
	db := newTestDB(t)
	acme := addDetailCompany(t, db, "ashby", "acme")
	globex := addDetailCompany(t, db, "lever", "globex") // another ATS: another host
	addDetailJob(t, db, acme, 1, detailJob{})
	addDetailJob(t, db, globex, 2, detailJob{})
	addDetailJob(t, db, acme, 3, detailJob{})
	addDetailJob(t, db, globex, 4, detailJob{})
	addDetailJob(t, db, acme, 5, detailJob{})
	acmeTimed := &timedSource{fakeWithDetail: fakeWithDetail{newFakeDetailSource(t, "ashby")}}
	globexFake := newFakeDetailSource(t, "lever")
	globexFake.failWith(sourceJobIDOf(2), fmt.Errorf("detail of job 2: %w", source.ErrRateLimited))
	captureLog(t)

	runDetailWith(t, context.Background(), db, DetailConfig{
		Sources:   map[string]source.Source{"ashby": acmeTimed, "lever": fakeWithDetail{globexFake}},
		MaxPerRun: 10, RequestTimeout: testDetailTimeout, RequestDelay: 0, SameCompanyDelay: sameCompanyDelay})

	if n := globexFake.requestCount(); n != 1 {
		t.Fatalf("globex: %d requests, want 1 (job 4 waits: its host said slow down)", n)
	}
	if len(acmeTimed.startedAt) != 3 {
		t.Fatalf("acme: %d requests, want 3", len(acmeTimed.startedAt))
	}
	if gap := acmeTimed.startedAt[2].Sub(acmeTimed.answeredAt[1]); gap < sameCompanyDelay {
		t.Errorf("acme 3 → acme 5: next request %v after the answer, want at least %v", gap, sameCompanyDelay)
	}
}

// Companies that take turns never wait SameCompanyDelay: with one hour,
// any such pause would stop the run at the test's deadline.
func TestDetail_NoSameCompanyPauseBetweenCompanies(t *testing.T) {
	db := newTestDB(t)
	acme := addDetailCompany(t, db, "ashby", "acme")
	globex := addDetailCompany(t, db, "ashby", "globex")
	addDetailJob(t, db, acme, 1, detailJob{})
	addDetailJob(t, db, globex, 2, detailJob{})
	addDetailJob(t, db, acme, 3, detailJob{})
	addDetailJob(t, db, globex, 4, detailJob{})
	fake := newFakeDetailSource(t, "ashby")
	captureLog(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := RunDetail(ctx, db, DetailConfig{Sources: map[string]source.Source{"ashby": fakeWithDetail{fake}},
		MaxPerRun: 10, RequestTimeout: testDetailTimeout, RequestDelay: 0, SameCompanyDelay: time.Hour}, detailNow)

	if err != nil {
		t.Fatalf("detail stage: %v\nwant a clean run: acme and globex alternate", err)
	}
	if n := fake.requestCount(); n != 4 {
		t.Errorf("%d requests, want 4", n)
	}
}

// With a pause of one hour, any pause at all would stop the run at the
// test's deadline. So a run that ends cleanly had no pause: not before the
// first request, and not for a job that got no request.
func TestDetail_NoPauseWithoutASecondRequest(t *testing.T) {
	runWithHourDelay := func(t *testing.T, db *sql.DB, fake *fakeDetailSource, maxRequests int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := RunDetail(ctx, db, DetailConfig{Sources: map[string]source.Source{"ashby": fakeWithDetail{fake}},
			MaxPerRun: maxRequests, RequestTimeout: testDetailTimeout, RequestDelay: time.Hour}, detailNow)
		if err != nil {
			t.Fatalf("detail stage: %v\nwant a clean run: no job here may cause a pause", err)
		}
	}

	t.Run("stuck jobs and jobs of a stopped host cause no pause", func(t *testing.T) {
		db := newTestDB(t)
		company := addDetailCompany(t, db, "ashby", "acme")
		addDetailJob(t, db, company, 1, detailJob{attempts: 3, lastFailedAt: str(recentFailure)}) // stuck
		addDetailJob(t, db, company, 2, detailJob{})                                              // 429: the one request
		addDetailJob(t, db, company, 3, detailJob{})                                              // its host is stopped
		addDetailJob(t, db, company, 4, detailJob{attempts: 3, lastFailedAt: str(recentFailure)}) // stuck
		fake := newFakeDetailSource(t, "ashby")
		fake.failWith(sourceJobIDOf(2), fmt.Errorf("detail of job 2: %w", source.ErrRateLimited))
		captureLog(t)

		runWithHourDelay(t, db, fake, 10)

		if n := fake.requestCount(); n != 1 {
			t.Errorf("%d requests, want 1", n)
		}
	})

	t.Run("jobs over the cap cause no pause", func(t *testing.T) {
		db := newTestDB(t)
		company := addDetailCompany(t, db, "ashby", "acme")
		for n := 1; n <= 3; n++ {
			addDetailJob(t, db, company, n, detailJob{})
		}
		fake := newFakeDetailSource(t, "ashby")
		captureLog(t)

		runWithHourDelay(t, db, fake, 1)

		if n := fake.requestCount(); n != 1 {
			t.Errorf("%d requests, want 1 (cap 1)", n)
		}
	})
}

func TestDetail_CancelEndsThePause(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	first := addDetailJob(t, db, company, 1, detailJob{})
	addDetailJob(t, db, company, 2, detailJob{})
	fake := newFakeDetailSource(t, "ashby")
	// The deadline only ends a broken run; a working one ends at the cancel.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Cancel a moment after the first request: by then its answer is saved
	// and the stage waits in the one-hour pause.
	fake.duringCall = func() { time.AfterFunc(500*time.Millisecond, cancel) }
	captureLog(t)

	start := time.Now()
	err := RunDetail(ctx, db, DetailConfig{Sources: map[string]source.Source{"ashby": fakeWithDetail{fake}},
		MaxPerRun: 10, RequestTimeout: testDetailTimeout, RequestDelay: time.Hour}, detailNow)
	took := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want it to wrap context.Canceled", err)
	}
	if took > 5*time.Second {
		t.Errorf("the run took %v after the cancel, want it to end the pause at once", took)
	}
	if n := fake.requestCount(); n != 1 {
		t.Errorf("%d requests, want 1 (none after the cancel)", n)
	}
	if got := getDetailRow(t, db, first); got.State != "detailed" {
		t.Errorf("first job: state %q, want detailed (saved before the pause)", got.State)
	}
}

// ---------------------------------------------------------------------------
// D. A 429 stops one host
// ---------------------------------------------------------------------------

// workdayHostsFake is a fake ATS with detail support whose hosts are named
// by the real Workday client: one host per tenant and data center.
type workdayHostsFake struct {
	fakeWithDetail
}

func (f workdayHostsFake) BoardHost(slug string) string {
	return source.NewWorkday(nil, 0, nil).BoardHost(slug)
}

// timedWorkdayHosts is timedSource with the hosts of the real Workday
// client, for the pause tests.
type timedWorkdayHosts struct {
	*timedSource
}

func (s timedWorkdayHosts) BoardHost(slug string) string {
	return source.NewWorkday(nil, 0, nil).BoardHost(slug)
}

// Two Workday sites of one tenant are two companies on one host: the
// turns alternate them, yet every request goes to acme.wd1, so each one
// waits SameCompanyDelay.
func TestDetail_SameWorkdayHostPausesLonger(t *testing.T) {
	const sameCompanyDelay = 100 * time.Millisecond
	db := newTestDB(t)
	careers := addDetailCompany(t, db, "workday", "acme/wd1/AcmeCareers")
	internal := addDetailCompany(t, db, "workday", "acme/wd1/AcmeInternal")
	addDetailJob(t, db, careers, 1, detailJob{})
	addDetailJob(t, db, internal, 2, detailJob{})
	timed := timedWorkdayHosts{&timedSource{fakeWithDetail: fakeWithDetail{newFakeDetailSource(t, "workday")}}}
	captureLog(t)

	runDetailWith(t, context.Background(), db, DetailConfig{Sources: map[string]source.Source{"workday": timed},
		MaxPerRun: 10, RequestTimeout: testDetailTimeout, RequestDelay: 0, SameCompanyDelay: sameCompanyDelay})

	if len(timed.startedAt) != 2 {
		t.Fatalf("%d requests, want 2", len(timed.startedAt))
	}
	if gap := timed.startedAt[1].Sub(timed.answeredAt[0]); gap < sameCompanyDelay {
		t.Errorf("AcmeCareers → AcmeInternal (same host): next request %v after the answer, want at least %v", gap, sameCompanyDelay)
	}
}

// Workday sites of two tenants are two hosts: taking turns, they never
// wait SameCompanyDelay (one hour would stop the run at the deadline).
func TestDetail_NoSameCompanyPauseBetweenWorkdayHosts(t *testing.T) {
	db := newTestDB(t)
	acme := addDetailCompany(t, db, "workday", "acme/wd1/AcmeCareers")
	example := addDetailCompany(t, db, "workday", "example/wd5/ExampleJobs")
	addDetailJob(t, db, acme, 1, detailJob{})
	addDetailJob(t, db, example, 2, detailJob{})
	addDetailJob(t, db, acme, 3, detailJob{})
	fake := newFakeDetailSource(t, "workday")
	captureLog(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := RunDetail(ctx, db, DetailConfig{Sources: map[string]source.Source{"workday": workdayHostsFake{fakeWithDetail{fake}}},
		MaxPerRun: 10, RequestTimeout: testDetailTimeout, RequestDelay: 0, SameCompanyDelay: time.Hour}, detailNow)

	if err != nil {
		t.Fatalf("detail stage: %v\nwant a clean run: acme.wd1 and example.wd5 alternate", err)
	}
	if n := fake.requestCount(); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
}

// Companies take turns, so the requests go: acme 1 (429), example 3,
// acme 2 (waits), example 4.
func TestDetail_RateLimitStopsOneWorkdayHost(t *testing.T) {
	db := newTestDB(t)
	acme := addDetailCompany(t, db, "workday", "acme/wd1/AcmeCareers")
	example := addDetailCompany(t, db, "workday", "example/wd5/ExampleJobs")
	addDetailJob(t, db, acme, 1, detailJob{})
	addDetailJob(t, db, acme, 2, detailJob{})
	addDetailJob(t, db, example, 3, detailJob{})
	addDetailJob(t, db, example, 4, detailJob{})
	fake := newFakeDetailSource(t, "workday")
	fake.failWith(sourceJobIDOf(1), fmt.Errorf("detail of job 1: %w", source.ErrRateLimited))
	logOutput := captureLog(t)

	runDetailWith(t, context.Background(), db, DetailConfig{
		Sources:   map[string]source.Source{"workday": workdayHostsFake{fakeWithDetail{fake}}},
		MaxPerRun: 10, RequestTimeout: testDetailTimeout})

	var asked []string
	for _, call := range fake.requests() {
		asked = append(asked, call.sourceJobID)
	}
	if got, want := strings.Join(asked, " "), "job-1 job-3 job-4"; got != want {
		t.Errorf("requests for %q, want %q (no more to acme.wd1 after its 429)", got, want)
	}
	// The 429 job is in no counter: checked 4 = fetched 2 + waiting 1 + it.
	wantSummary(t, logOutput, "match: detail checked=4 fetched=2 dropped=0 failed=0 waiting=1 stuck=0")
}

// SmartRecruiters has no host per board: one 429 stops all its companies.
func TestDetail_RateLimitStopsAllOfSmartRecruiters(t *testing.T) {
	db := newTestDB(t)
	companyX := addDetailCompany(t, db, "smartrecruiters", "example")
	companyY := addDetailCompany(t, db, "smartrecruiters", "acme")
	addDetailJob(t, db, companyX, 1, detailJob{}) // 429
	addDetailJob(t, db, companyX, 2, detailJob{})
	addDetailJob(t, db, companyY, 3, detailJob{})
	fake := newFakeDetailSource(t, "smartrecruiters")
	fake.failWith(sourceJobIDOf(1), fmt.Errorf("detail of job 1: %w", source.ErrRateLimited))
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"smartrecruiters": {fake, true}}, 10, detailNow)

	if n := fake.requestCount(); n != 1 {
		t.Errorf("%d requests, want 1 (the 429 stops the other company too)", n)
	}
	wantSummary(t, logOutput, "match: detail checked=3 fetched=0 dropped=0 failed=0 waiting=2 stuck=0")
}

// ---------------------------------------------------------------------------
// E. Stuck jobs get new tries after 24 hours
// ---------------------------------------------------------------------------

// retryRow is the part of applications that counts failures.
type retryRow struct {
	State        string
	Attempts     int
	Error        sql.NullString
	LastFailedAt sql.NullString
}

func getRetryRow(t *testing.T, db *sql.DB, jobID int64) retryRow {
	t.Helper()
	var r retryRow
	err := db.QueryRow(`
		SELECT state, attempts, error, last_failed_at
		FROM applications
		WHERE job_id = ?`, jobID).
		Scan(&r.State, &r.Attempts, &r.Error, &r.LastFailedAt)
	if err != nil {
		t.Fatalf("applications row of job %d: %v", jobID, err)
	}
	return r
}

// A job stuck before migration 007 has no last_failed_at: no wait, it is
// asked in the first run. (The 24 hours of a job that has a last failure are
// tested below.)
func TestDetail_JobStuckBeforeMigration007IsAskedAtOnce(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	id := addDetailJob(t, db, company, 1, detailJob{attempts: 3})
	fake := newFakeDetailSource(t, "ashby")
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

	if n := fake.requestCount(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
	if got, want := getRetryRow(t, db, id), (retryRow{State: "detailed"}); got != want {
		t.Errorf("row = %+v, want %+v (a success clears attempts, error and last_failed_at)", got, want)
	}
}

// One job through a whole cycle: stuck for 25 hours so it is reset, 3 failed
// tries, a wait that is not over at 23 h 59 min, a reset again at exactly
// 24 h, and a success that clears everything.
func TestDetail_ResetGivesThreeNewTries(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	id := addDetailJob(t, db, company, 1, detailJob{attempts: 3,
		lastFailedAt: str(detailNow.Add(-25 * time.Hour).Format(time.RFC3339))})
	fake := newFakeDetailSource(t, "ashby")
	fake.failWith(sourceJobIDOf(1), errors.New("connection reset by test"))
	sources := map[string]testDetailSource{"ashby": {fake, true}}
	captureLog(t)
	lastTry := detailNow.Add(time.Hour)

	for _, run := range []struct {
		at           time.Time
		wantAttempts int
		wantFailedAt time.Time
	}{
		{detailNow, 1, detailNow}, // reset to 0, then failure 1
		{detailNow.Add(30 * time.Minute), 2, detailNow.Add(30 * time.Minute)},
		{lastTry, 3, lastTry}, // stuck from here
		{lastTry.Add(30 * time.Minute), 3, lastTry},
		{lastTry.Add(24*time.Hour - time.Minute), 3, lastTry},
	} {
		runDetailStage(t, db, sources, 10, run.at)
		got := getRetryRow(t, db, id)
		if got.State != "kept" || got.Attempts != run.wantAttempts || got.LastFailedAt.String != run.wantFailedAt.Format(time.RFC3339) ||
			!strings.Contains(got.Error.String, "connection reset by test") {
			t.Fatalf("after the run at %s: row = %+v, want kept, attempts %d, last_failed_at %s and the error",
				run.at.Format(time.RFC3339), got, run.wantAttempts, run.wantFailedAt.Format(time.RFC3339))
		}
	}
	if n := fake.requestCount(); n != 3 {
		t.Errorf("%d requests before the second wait was over, want 3", n)
	}

	fake.answerWith(sourceJobIDOf(1), "We run GPU clusters.")
	runDetailStage(t, db, sources, 10, lastTry.Add(24*time.Hour))

	if got, want := getRetryRow(t, db, id), (retryRow{State: "detailed"}); got != want {
		t.Errorf("after the success: row = %+v, want %+v (attempts, error and last_failed_at cleared)", got, want)
	}
}

// The reset is only for listed jobs that wait for a request: a row with 3
// attempts in another state, or a delisted one, keeps its attempts.
func TestDetail_ResetLeavesOtherJobsAlone(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	ids := map[string]int64{
		"detailed":          addDetailJob(t, db, company, 1, detailJob{state: "detailed", attempts: 3}),
		"scored":            addDetailJob(t, db, company, 2, detailJob{state: "scored", attempts: 3}),
		"kept but delisted": addDetailJob(t, db, company, 3, detailJob{delisted: true, attempts: 3}),
	}
	fake := newFakeDetailSource(t, "ashby")
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 10, detailNow)

	for name, id := range ids {
		if got := getRetryRow(t, db, id); got.Attempts != 3 {
			t.Errorf("%s job: attempts = %d, want 3 (not reset)", name, got.Attempts)
		}
	}
	if out := logOutput.String(); strings.Contains(out, "reset=") {
		t.Errorf("log reports a reset, want none:\n%s", out)
	}
}

// A job that needs no request becomes 'detailed' like after a success: its
// old failure does not travel on.
func TestDetail_ReadyJobDropsItsLastFailure(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "custom", "acme")
	id := addDetailJob(t, db, company, 1, detailJob{description: str("Stored text."), attempts: 2,
		lastFailedAt: str(recentFailure)})
	fake := newFakeDetailSource(t, "custom")
	captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"custom": {fake, false}}, 10, detailNow)

	if got, want := getRetryRow(t, db, id), (retryRow{State: "detailed"}); got != want {
		t.Errorf("row = %+v, want %+v", got, want)
	}
}
