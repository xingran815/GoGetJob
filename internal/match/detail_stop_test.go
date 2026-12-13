package match

// Tests for issue #32: what ends detail requests early in one run.
//
//   A. A host is stopped after cfg.HostFailuresInARow (default 5) failed
//      requests in a row: no more requests to it in this run. An answer
//      sets its count back to 0. A 429 is in no count: it stops the host
//      at once (issue #30). The job of the last failure is 'failed'
//      (attempts + 1); the host's other jobs are 'waiting' and keep their
//      attempts. Hosts as requestHost names them: one per Workday tenant,
//      one for all of SmartRecruiters. Nothing is saved: the next run asks
//      the host again.
//   B. A time budget (cfg.TimeBudget, default 10 min) starts with the
//      run's first request. Once it is used up, no new request starts and
//      the jobs left are 'waiting'; a request already sent may finish. The
//      test uses a fake clock: no real minutes.
//
// The tests leave cfg.HostFailuresInARow and cfg.TimeBudget at 0, so they
// also check that 0 means the default.
// All data here is made up.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/source"
)

// hostStoppedLine is how every "host stopped" log line starts.
const hostStoppedLine = "match: detail host stopped"

// addFailingJobs adds the jobs numbered first to last to the company and
// makes every request for them fail with "job N: connection reset by test".
// It returns their jobs.id, in order.
func addFailingJobs(t *testing.T, db *sql.DB, fake *fakeDetailSource, companyID int64, first, last int) []int64 {
	t.Helper()
	var ids []int64
	for n := first; n <= last; n++ {
		ids = append(ids, addDetailJob(t, db, companyID, n, detailJob{}))
		fake.failWith(sourceJobIDOf(n), fmt.Errorf("job %d: connection reset by test", n))
	}
	return ids
}

// ---------------------------------------------------------------------------
// A. A host is stopped after 5 failures in a row
// ---------------------------------------------------------------------------

// Jobs 1 to 5 fail: the 5th failure stops the host, so jobs 6 and 7 get
// no request and keep their rows as they are. One log line says so: which
// ATS, host and job, how many failures, and the last error.
func TestDetail_FiveFailuresInARowStopTheHost(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	fake := newFakeDetailSource(t, "ashby")
	ids := addFailingJobs(t, db, fake, company, 1, 7)
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 100, detailNow)

	if n := fake.requestCount(); n != 5 {
		t.Errorf("%d requests, want 5 (none after the 5th failure in a row)", n)
	}
	if got := getDetailRow(t, db, ids[4]); got.Attempts != 1 {
		t.Errorf("job of the 5th failure: attempts %d, want 1 (failed, like any failure)", got.Attempts)
	}
	for _, id := range ids[5:] {
		wantRow(t, fmt.Sprintf("job %d after the stop", id), getDetailRow(t, db, id),
			detailRow{State: "kept", StateChangedAt: oldTime})
	}
	wantSummary(t, logOutput, "match: detail checked=7 fetched=0 dropped=0 failed=5 waiting=2 stuck=0")

	out := logOutput.String()
	if n := strings.Count(out, hostStoppedLine); n != 1 {
		t.Errorf("%d lines with %q, want 1\nlog:\n%s", n, hostStoppedLine, out)
	}
	want := fmt.Sprintf("match: detail host stopped ats=ashby host=ashby job=%d failures=5: "+
		"no more requests to this host in this run; last error: job 5: connection reset by test", ids[4])
	if !strings.Contains(out, want) {
		t.Errorf("log is missing %q\nlog:\n%s", want, out)
	}
}

// 4 failures, 1 answer, 4 failures, 1 answer: the answer sets the count
// back to 0, so the host never reaches 5 and every job is asked.
func TestDetail_AnswerSetsTheFailureCountBackToZero(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	fake := newFakeDetailSource(t, "ashby")
	addFailingJobs(t, db, fake, company, 1, 4)
	addDetailJob(t, db, company, 5, detailJob{}) // answers
	addFailingJobs(t, db, fake, company, 6, 9)
	addDetailJob(t, db, company, 10, detailJob{}) // answers
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 100, detailNow)

	if n := fake.requestCount(); n != 10 {
		t.Errorf("%d requests, want 10 (the host is never stopped)", n)
	}
	if strings.Contains(logOutput.String(), hostStoppedLine) {
		t.Errorf("log has %q, want none\nlog:\n%s", hostStoppedLine, logOutput)
	}
	wantSummary(t, logOutput, "match: detail checked=10 fetched=2 dropped=0 failed=8 waiting=0 stuck=0")
}

// Two Workday tenants are two hosts. The turns go acme 1, example 1,
// acme 2, ...: example's answers between acme's failures do not reset
// acme's count, and acme's stop does not stop example.
func TestDetail_FailuresStopOneWorkdayHost(t *testing.T) {
	db := newTestDB(t)
	acme := addDetailCompany(t, db, "workday", "acme/wd1/AcmeCareers")
	example := addDetailCompany(t, db, "workday", "example/wd5/ExampleJobs")
	fake := newFakeDetailSource(t, "workday")
	addFailingJobs(t, db, fake, acme, 1, 6)
	for n := 7; n <= 13; n++ {
		addDetailJob(t, db, example, n, detailJob{}) // answers
	}
	logOutput := captureLog(t)

	runDetailWith(t, context.Background(), db, DetailConfig{
		Sources:   map[string]source.Source{"workday": workdayHostsFake{fakeWithDetail{fake}}},
		MaxPerRun: 100, RequestTimeout: testDetailTimeout})

	got := map[string]int{} // requests per board
	for _, call := range fake.requests() {
		got[call.slug]++
	}
	if got["acme/wd1/AcmeCareers"] != 5 || got["example/wd5/ExampleJobs"] != 7 {
		t.Errorf("requests per board %v, want acme 5 (stopped after 5 failures), example 7 (all)", got)
	}
	wantSummary(t, logOutput, "match: detail checked=13 fetched=7 dropped=0 failed=5 waiting=1 stuck=0")
}

// SmartRecruiters is one host for all its companies: the failures of two
// companies count together. The turns go X1 Y1 X2 Y2 X3 (5th failure),
// so Y3 waits.
func TestDetail_FailuresOfTwoSmartRecruitersCompaniesCountTogether(t *testing.T) {
	db := newTestDB(t)
	companyX := addDetailCompany(t, db, "smartrecruiters", "example")
	companyY := addDetailCompany(t, db, "smartrecruiters", "acme")
	fake := newFakeDetailSource(t, "smartrecruiters")
	addFailingJobs(t, db, fake, companyX, 1, 3)
	addFailingJobs(t, db, fake, companyY, 4, 6)
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"smartrecruiters": {fake, true}}, 100, detailNow)

	if n := fake.requestCount(); n != 5 {
		t.Errorf("%d requests, want 5 (both companies share one host)", n)
	}
	wantSummary(t, logOutput, "match: detail checked=6 fetched=0 dropped=0 failed=5 waiting=1 stuck=0")
}

// The stop lasts for one run only: the next run asks the host again.
func TestDetail_StoppedHostIsAskedInTheNextRun(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	fake := newFakeDetailSource(t, "ashby")
	addFailingJobs(t, db, fake, company, 1, 6)
	sources := map[string]testDetailSource{"ashby": {fake, true}}
	captureLog(t)
	runDetailStage(t, db, sources, 100, detailNow)
	if n := fake.requestCount(); n != 5 {
		t.Fatalf("setup: %d requests in the first run, want 5", n)
	}

	for n := 1; n <= 6; n++ {
		fake.answerWith(sourceJobIDOf(n), "We run GPU clusters.") // the host is back
	}
	runDetailStage(t, db, sources, 100, detailLaterRun)

	if n := fake.requestCount() - 5; n != 6 {
		t.Errorf("%d requests in the second run, want 6 (every job, the host is asked again)", n)
	}
}

// 4 failures, then a 429: the 429 stops the host at once, as in #30, but
// it is not the 5th failure: no "host stopped" line, and failed=4.
func TestDetail_RateLimitIsNotAFailureInARow(t *testing.T) {
	db := newTestDB(t)
	company := addDetailCompany(t, db, "ashby", "acme")
	fake := newFakeDetailSource(t, "ashby")
	addFailingJobs(t, db, fake, company, 1, 4)
	addDetailJob(t, db, company, 5, detailJob{})
	fake.failWith(sourceJobIDOf(5), fmt.Errorf("detail of job 5: %w", source.ErrRateLimited))
	addDetailJob(t, db, company, 6, detailJob{})
	logOutput := captureLog(t)

	runDetailStage(t, db, map[string]testDetailSource{"ashby": {fake, true}}, 100, detailNow)

	if n := fake.requestCount(); n != 5 {
		t.Errorf("%d requests, want 5 (none after the 429)", n)
	}
	out := logOutput.String()
	if !strings.Contains(out, "match: detail rate limited ats=ashby host=ashby") {
		t.Errorf("log is missing the rate limit line\nlog:\n%s", out)
	}
	if strings.Contains(out, hostStoppedLine) {
		t.Errorf("log has %q, want none: a 429 is not a failure in a row\nlog:\n%s", hostStoppedLine, out)
	}
	wantSummary(t, logOutput, "match: detail checked=6 fetched=0 dropped=0 failed=4 waiting=1 stuck=0")
}

// ---------------------------------------------------------------------------
// B. A time budget of 10 minutes
// ---------------------------------------------------------------------------

// fakeClock moves only when the test moves it. Requests go out one at a
// time, on the stage's goroutine: no lock.
type fakeClock struct {
	now time.Time
}

func (c *fakeClock) read() time.Time { return c.now }

func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }

// Ashby has jobs 1 to 3, lever jobs 4 and 5; every request takes 4 minutes
// on the fake clock. The turns go 1, 4, 2, 5, 3, so requests start at 0, 4
// and 8 min. The one from 8 to 12 min may finish, and its answer is saved.
// At 12 min no request starts, on any host: jobs 5 and 3 keep their rows.
// One log line says so: the budget and the requests sent.
func TestDetail_TimeBudgetStopsNewRequests(t *testing.T) {
	db := newTestDB(t)
	acme := addDetailCompany(t, db, "ashby", "acme")
	example := addDetailCompany(t, db, "lever", "example")
	addDetailJob(t, db, acme, 1, detailJob{})
	job2 := addDetailJob(t, db, acme, 2, detailJob{})
	job3 := addDetailJob(t, db, acme, 3, detailJob{})
	addDetailJob(t, db, example, 4, detailJob{})
	job5 := addDetailJob(t, db, example, 5, detailJob{})
	clock := &fakeClock{now: detailNow}
	ashby, lever := newFakeDetailSource(t, "ashby"), newFakeDetailSource(t, "lever")
	ashby.duringCall = func() { clock.advance(4 * time.Minute) }
	lever.duringCall = ashby.duringCall
	logOutput := captureLog(t)

	runDetailWith(t, context.Background(), db, DetailConfig{
		Sources:   map[string]source.Source{"ashby": fakeWithDetail{ashby}, "lever": fakeWithDetail{lever}},
		MaxPerRun: 100, RequestTimeout: testDetailTimeout, clock: clock.read})

	if a, l := ashby.requestCount(), lever.requestCount(); a != 2 || l != 1 {
		t.Errorf("requests: ashby %d, lever %d; want 2 and 1 (none after 10 min)", a, l)
	}
	if got := getDetailRow(t, db, job2); got.State != "detailed" {
		t.Errorf("job 2 (request from 8 to 12 min): state %q, want detailed", got.State)
	}
	for _, id := range []int64{job3, job5} {
		wantRow(t, fmt.Sprintf("job %d after the budget", id), getDetailRow(t, db, id),
			detailRow{State: "kept", StateChangedAt: oldTime})
	}
	wantSummary(t, logOutput, "match: detail checked=5 fetched=3 dropped=0 failed=0 waiting=2 stuck=0")

	out := logOutput.String()
	if n := strings.Count(out, "match: detail time budget"); n != 1 {
		t.Errorf("%d time budget lines, want 1\nlog:\n%s", n, out)
	}
	want := "match: detail time budget 10m0s used up after 3 requests: no more requests in this run"
	if !strings.Contains(out, want) {
		t.Errorf("log is missing %q\nlog:\n%s", want, out)
	}
}
