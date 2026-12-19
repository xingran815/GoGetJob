package match

// Tests for issue #41: the notify stage (temp DB, fake sender). They reach
// RunNotify through callNotifyStage in adapter_test.go. The fake sender is
// in notify_fake_test.go.
//
// The stage looks at every job in state 'scored' that is still listed
// (delisted_at IS NULL), whose newest scores row has overall at or above
// notify.min_overall, and whose attempts are below 3. It picks the highest
// overall first and sends them lowest first. Rules these tests check, from
// #41 and #71:
//
//   - At least once: the job is saved as 'notified' only after the send
//     worked: state 'notified', state_changed_at = now, attempts 0, in one
//     transaction. A second run sends nothing.
//   - overall below the threshold → no send, the row is unchanged. A lower
//     threshold in a later run sends it.
//   - Send error for this job → state stays 'scored', attempts + 1, error
//     saved; the run goes on; tried again next run. attempts >= 3 → no
//     send, counted as stuck.
//   - Systemic send error → no send after it; that job's row is unchanged.
//   - Unclear refusal (an unknown 400: the job's text or the chat) → the
//     job's fault when a send of the run reached the chat (worked, or
//     failed for its own reason), before it or right after it: attempts + 1,
//     the run goes on. Else (next refused too, systemic, cancelled, or no
//     next send) the chat is the likely reason: rows unchanged, alert_sends
//     is_systemic 1, the run stops.
//   - A cancelled run (not in #41's list) → no send after the cancel, no
//     job gets attempts + 1. The sender returns the cancel as an error for
//     its job (#43), so the stage must see that the run itself stopped. A
//     send that worked just before the cancel is still saved as 'notified'.
//   - "At or above" holds for an overall computeOverall rounds a hair low
//     (scores 4, 10, 8, 2 → 5.9999999999999991 at threshold 6).
//   - At most notify.max_per_run sends in one run, failed ones included:
//     the jobs with the highest overall. The best one is sent last, so it is
//     the last message in the chat, and the first to wait when a run stops.
//   - overall at or above notify.top_overall → a top fit.
//   - A delisted job, or a job in another state, is not sent. A hidden job
//     (is_listed = 0) is sent, with its hidden flag.
//   - The newest scores row decides; older rows are ignored.
//   - The alert carries job ID, company, title, location, employment type,
//     hidden flag, overall, the top fit flag, the four category scores,
//     fits and gap (empty for a score made before #71), summary, posting
//     URL and job page URL (notify.base_url + "/jobs/<id>").
//   - No transaction is open during a send.
//   - One summary line:
//     match: notify checked=N sent=N failed=N below=N waiting=N stuck=N joined=N
//   - No sender → one log line, nothing else, no error.
//
// What these tests do not pin, because #41 does not say (notify.go
// chooses: highest id, newest job first, yes, yes, no, every listed job):
//
//   - which column "newest scores row" means: created_at and id of a test
//     scores row grow together;
//   - the order of two jobs with the same overall;
//   - whether the stage returns an error after a systemic error or a
//     cancelled run;
//   - whether a send that works after failures clears applications.error
//     (attempts goes back to 0, that one is pinned);
//   - whether a failed send sets last_failed_at;
//   - what "checked" counts: the jobs loaded for a send, or every listed
//     'scored' job; both pass.
//
// Run them with: go test ./internal/match/ and go test -race ./internal/match/
// All data here is made up.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// testBaseURL is notify.base_url in the tests: a made-up web UI address.
const testBaseURL = "http://gogetjob.example.test:8080"

// testMinOverall is notify.min_overall in the tests.
const testMinOverall = 6.0

// testTopOverall is notify.top_overall in the tests.
const testTopOverall = 8.0

var (
	notifyNow       = time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	notifyLaterRun  = notifyNow.Add(30 * time.Minute) // the next poll
	notifyThirdRun  = notifyNow.Add(60 * time.Minute)
	notifyFourthRun = notifyNow.Add(90 * time.Minute)

	// testCategoryValues are the category scores of every test scores row
	// that sets no other. All four differ, so a mixed-up field shows.
	testCategoryValues = testCategoryScores{TechFit: 9, RoleFit: 8, SeniorityFit: 7, LocationFit: 6}
)

// defaultNotifyConfig is the config of #41 with the test threshold:
// threshold 6.0, cap 10, the test base URL; and a top fit from 8.0 (#71).
func defaultNotifyConfig() testNotifyConfig {
	return testNotifyConfig{MinOverall: testMinOverall, TopOverall: testTopOverall, MaxPerRun: 10, BaseURL: testBaseURL}
}

// notifyJob is one scored job to insert. Zero values: state 'scored',
// listed, shown on the public board, attempts 0, no error, one scores row
// with overall 0 (set overall), testCategoryValues and summaryOf(n).
type notifyJob struct {
	overall       float64 // scores.overall of its one scores row
	state         string  // applications.state; "" means 'scored'
	delisted      bool    // jobs.delisted_at is set
	hidden        bool    // jobs.is_listed = 0
	attempts      int     // applications.attempts
	missingFields bool    // jobs.location and jobs.employment_type are NULL
}

// summaryOf is the summary (scores.reasoning) of test job number n.
func summaryOf(n int) string { return fmt.Sprintf("Summary of GPU Engineer %d.", n) }

// addScoredJob inserts job number n, its applications row and one scores
// row made at the job's time (scoreJobTime(n)), and returns jobs.id,
// which is n. Its title is scoreTitleOf(n).
func addScoredJob(t *testing.T, db *sql.DB, companyID int64, n int, j notifyJob) int64 {
	t.Helper()
	state := j.state
	if state == "" {
		state = "scored"
	}
	id := addScoreJob(t, db, companyID, n, scoreJob{
		state: state, delisted: j.delisted, hidden: j.hidden, attempts: j.attempts, missingFields: j.missingFields})
	addScoresRow(t, db, id, j.overall, testCategoryValues, summaryOf(n), scoreJobTime(n))
	return id
}

// addScoresRow inserts one scores row for the job, as the scoring stage
// writes it: categories = the answer's "categories" object (score,
// evidence, reason per category), reasoning = the summary.
func addScoresRow(t *testing.T, db *sql.DB, jobID int64, overall float64, scores testCategoryScores, summary, createdAt string) {
	t.Helper()
	categories := scoreResultWithScores(scores.TechFit, scores.RoleFit, scores.SeniorityFit, scores.LocationFit).Categories
	categoriesJSON, err := json.Marshal(categories)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO scores (job_id, overall, categories, reasoning, model, prompt_version, created_at, result_json)
		VALUES (?, ?, ?, ?, 'fake-model', 'score-test-00000000', ?, '{}')`,
		jobID, overall, string(categoriesJSON), summary, createdAt); err != nil {
		t.Fatal(err)
	}
}

// getLastFailedAt reads applications.last_failed_at of one job.
func getLastFailedAt(t *testing.T, db *sql.DB, jobID int64) sql.NullString {
	t.Helper()
	var lastFailedAt sql.NullString
	if err := db.QueryRow(`SELECT last_failed_at FROM applications WHERE job_id = ?`, jobID).Scan(&lastFailedAt); err != nil {
		t.Fatal(err)
	}
	return lastFailedAt
}

// notifiedRow is the applications row of a job sent in the run at now.
func notifiedRow(now time.Time) scoreStateRow {
	return scoreStateRow{State: "notified", StateChangedAt: now.UTC().Format(time.RFC3339)}
}

// runNotifyStage runs the stage and fails the test if it returns an error.
func runNotifyStage(t *testing.T, db *sql.DB, sender *fakeSender, cfg testNotifyConfig, now time.Time) {
	t.Helper()
	if err := callNotifyStage(context.Background(), db, sender, cfg, now); err != nil {
		t.Fatalf("notify stage: %v", err)
	}
}

// runNotifyStageMayFail runs the stage in a test where #41 does not say
// whether the stage returns an error (after a systemic error, a cancelled
// run). The test goes on either way and checks the rows.
func runNotifyStageMayFail(t *testing.T, ctx context.Context, db *sql.DB, sender *fakeSender, cfg testNotifyConfig, now time.Time) {
	t.Helper()
	if err := callNotifyStage(ctx, db, sender, cfg, now); err != nil {
		t.Logf("notify stage returned: %v (allowed here)", err)
	}
}

// wantSendsInOrder checks which jobs the sender was called for, failed
// sends included, and in which order.
func wantSendsInOrder(t *testing.T, sender *fakeSender, wantIDs ...int64) {
	t.Helper()
	if got := sender.jobsCalled(); !slices.Equal(got, wantIDs) {
		t.Errorf("sends for jobs, in order:\n got  %v\n want %v", got, wantIDs)
	}
}

// notifySummary are the numbers of the stage's summary log line.
type notifySummary struct {
	checked, sent, failed, below, waiting, stuck, joined int
}

var notifySummaryPattern = regexp.MustCompile(
	`match: notify checked=(\d+) sent=(\d+) failed=(\d+) below=(\d+) waiting=(\d+) stuck=(\d+) joined=(\d+)`)

// readNotifySummary finds the summary line in the log. It stops the test
// when the log has no such line, or more than one.
func readNotifySummary(t *testing.T, logOutput fmt.Stringer) notifySummary {
	t.Helper()
	lines := notifySummaryPattern.FindAllStringSubmatch(logOutput.String(), -1)
	if len(lines) != 1 {
		t.Fatalf("%d summary lines in the log, want 1 like\n  match: notify checked=N sent=N failed=N below=N waiting=N stuck=N joined=N\nlog:\n%s",
			len(lines), logOutput)
	}
	var numbers [7]int
	for i := range numbers {
		numbers[i], _ = strconv.Atoi(lines[0][i+1]) // the pattern lets only digits through
	}
	return notifySummary{checked: numbers[0], sent: numbers[1], failed: numbers[2],
		below: numbers[3], waiting: numbers[4], stuck: numbers[5], joined: numbers[6]}
}

// wantNotifySummary checks the summary line. checked is not compared:
// #41 does not say what it counts.
func wantNotifySummary(t *testing.T, logOutput fmt.Stringer, want notifySummary) {
	t.Helper()
	got := readNotifySummary(t, logOutput)
	got.checked, want.checked = anyCount, anyCount
	if got != want {
		t.Errorf("summary line (checked not compared):\n got  %+v\n want %+v\nlog:\n%s", got, want, logOutput)
	}
}

// ---------------------------------------------------------------------------
// 1. overall at or above the threshold: sent once, state 'notified'
// ---------------------------------------------------------------------------

func TestNotify_GoodJobIsSentOnce(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	good := addScoredJob(t, db, company, 1, notifyJob{overall: 7.8})
	atThreshold := addScoredJob(t, db, company, 2, notifyJob{overall: testMinOverall}) // "at or above"
	sender := newFakeSender()
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	t.Run("both are sent and saved as notified", func(t *testing.T) {
		wantSendsInOrder(t, sender, atThreshold, good)
		wantScoreState(t, "job with overall 7.8", getScoreStateRow(t, db, good), notifiedRow(notifyNow))
		wantScoreState(t, "job with overall = threshold", getScoreStateRow(t, db, atThreshold), notifiedRow(notifyNow))
		wantNotifySummary(t, logOutput, notifySummary{sent: 2})
	})

	t.Run("a second run sends nothing and changes nothing", func(t *testing.T) {
		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)
		wantSendsInOrder(t, sender, atThreshold, good) // still the two of the first run
		wantScoreState(t, "job with overall 7.8", getScoreStateRow(t, db, good), notifiedRow(notifyNow))
		wantScoreState(t, "job with overall = threshold", getScoreStateRow(t, db, atThreshold), notifiedRow(notifyNow))
	})
}

// ---------------------------------------------------------------------------
// 2. Below the threshold: not sent, stays 'scored'
// ---------------------------------------------------------------------------

// overall comes from computeOverall, as the scoring stage saves it.
func TestNotify_RoundedOverallAtTheThresholdIsSent(t *testing.T) {
	scores := ScoreCategories{
		TechFit: CriterionScore{Score: 4}, RoleFit: CriterionScore{Score: 10},
		SeniorityFit: CriterionScore{Score: 8}, LocationFit: CriterionScore{Score: 2},
	}
	overall := computeOverall(JobScore{Categories: scores}, DefaultScoreWeights) // 6 on paper
	if overall >= testMinOverall {
		t.Skipf("overall = %.17g is not below %g: this float case no longer happens", overall, testMinOverall)
	}
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	id := addScoredJob(t, db, company, 1, notifyJob{overall: overall})
	addScoredJob(t, db, company, 2, notifyJob{overall: 5.99}) // clearly below: the tolerance must not reach it
	sender := newFakeSender()
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, id)
	wantScoreState(t, "job with overall 4, 10, 8, 2", getScoreStateRow(t, db, id), notifiedRow(notifyNow))
	wantNotifySummary(t, logOutput, notifySummary{sent: 1, below: 1})
}

func TestNotify_BelowThresholdIsNotSent(t *testing.T) {
	db := newTestDB(t)
	id := addScoredJob(t, db, addScoreCompany(t, db), 1, notifyJob{overall: 5.9})
	sender := newFakeSender()
	logOutput := captureLog(t)
	before := getScoreStateRow(t, db, id)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	t.Run("not sent, the row is unchanged", func(t *testing.T) {
		wantSendsInOrder(t, sender) // none
		wantScoreState(t, "job below the threshold", getScoreStateRow(t, db, id), before)
		wantNotifySummary(t, logOutput, notifySummary{below: 1})
	})

	t.Run("a lower threshold in a later run sends it", func(t *testing.T) {
		cfg := defaultNotifyConfig()
		cfg.MinOverall = 5.5
		runNotifyStage(t, db, sender, cfg, notifyLaterRun)
		wantSendsInOrder(t, sender, id)
		wantScoreState(t, "job after the threshold went down", getScoreStateRow(t, db, id), notifiedRow(notifyLaterRun))
	})
}

// ---------------------------------------------------------------------------
// 3. Send error for one job: attempts + 1, tried again, stuck after 3
// ---------------------------------------------------------------------------

// Lowest overall first, so every run sends in the order 1, 2, 3:
//
//	job 1  overall 7  every send fails      → attempts 1, 2, 3, then stuck
//	job 2  overall 8  fails in run 1 only   → attempts 1, then notified
//	job 3  overall 9  works                 → notified in run 1
func TestNotify_SendError(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	alwaysFails := addScoredJob(t, db, company, 1, notifyJob{overall: 7})
	failsOnce := addScoredJob(t, db, company, 2, notifyJob{overall: 8})
	works := addScoredJob(t, db, company, 3, notifyJob{overall: 9})
	const jobErrText = "message too long (made up)"
	sender := newFakeSender()
	sender.failWith(alwaysFails, errors.New(jobErrText))
	sender.failWith(failsOnce, errors.New(jobErrText))
	before := getScoreStateRows(t, db, []int64{alwaysFails, failsOnce})

	// wantFailedRow checks a job whose sends failed so far: still 'scored',
	// state_changed_at as before, attempts as given, the error saved.
	wantFailedRow := func(t *testing.T, what string, id int64, before scoreStateRow, attempts int) {
		t.Helper()
		got := getScoreStateRow(t, db, id)
		if !got.Error.Valid || !strings.Contains(got.Error.String, jobErrText) {
			t.Errorf("%s: error = %v, want text containing %q", what, got.Error, jobErrText)
		}
		got.Error = sql.NullString{} // checked above; compare the rest
		want := before
		want.Attempts = attempts
		wantScoreState(t, what, got, want)
	}

	t.Run("run 1: the failed jobs stay scored with attempts 1; the run goes on", func(t *testing.T) {
		captureLog(t)
		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)
		wantSendsInOrder(t, sender, alwaysFails, failsOnce, works)
		wantFailedRow(t, "job 1 after run 1", alwaysFails, before[0], 1)
		wantFailedRow(t, "job 2 after run 1", failsOnce, before[1], 1)
		wantScoreState(t, "job 3", getScoreStateRow(t, db, works), notifiedRow(notifyNow))
		if got := getLastFailedAt(t, db, failsOnce); got.String != notifyNow.Format(time.RFC3339) {
			t.Errorf("job 2: last_failed_at = %v, want %s (migration 007: set with attempts + 1)", got, notifyNow.Format(time.RFC3339))
		}
	})

	t.Run("run 2: both are tried again; a send that works resets attempts", func(t *testing.T) {
		sender.sendWorks(failsOnce)
		captureLog(t)
		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)
		wantSendsInOrder(t, sender, alwaysFails, failsOnce, works, alwaysFails, failsOnce)
		wantFailedRow(t, "job 1 after run 2", alwaysFails, before[0], 2)

		got := getScoreStateRow(t, db, failsOnce)
		got.Error = sql.NullString{} // #41 does not say whether a success clears it
		wantScoreState(t, "job 2 after run 2", got, notifiedRow(notifyLaterRun))
		if got := getLastFailedAt(t, db, failsOnce); got.Valid {
			t.Errorf("job 2: last_failed_at = %v, want NULL (migration 007: cleared after a success)", got)
		}
	})

	t.Run("run 3: attempt 3, and the log says so", func(t *testing.T) {
		logOutput := captureLog(t)
		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyThirdRun)
		wantSendsInOrder(t, sender, alwaysFails, failsOnce, works, alwaysFails, failsOnce, alwaysFails)
		wantFailedRow(t, "job 1 after run 3", alwaysFails, before[0], 3)
		if !strings.Contains(logOutput.String(), "attempt=3 of 3") {
			t.Errorf("log has no %q: the last try must not read like another try is coming\nlog:\n%s", "attempt=3 of 3", logOutput)
		}
	})

	t.Run("run 4: after 3 attempts no send; counted as stuck", func(t *testing.T) {
		logOutput := captureLog(t)
		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyFourthRun)
		if n := sender.callCount(); n != 6 {
			t.Errorf("%d sends in all, want 6: none in run 4 (calls: %v)", n, sender.jobsCalled())
		}
		wantFailedRow(t, "job 1 after run 4", alwaysFails, before[0], 3)
		wantNotifySummary(t, logOutput, notifySummary{stuck: 1})
	})
}

// ---------------------------------------------------------------------------
// 4. Systemic send error: no send after it, the row is unchanged
// ---------------------------------------------------------------------------

// Lowest overall first: job 3 is sent and works, job 2 hits the systemic
// error, job 1, the best one, must not be sent: it waits for the next run.
func TestNotify_SystemicErrorStopsTheRun(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	ids := []int64{
		addScoredJob(t, db, company, 1, notifyJob{overall: 9}),
		addScoredJob(t, db, company, 2, notifyJob{overall: 8}),
		addScoredJob(t, db, company, 3, notifyJob{overall: 7}),
	}
	sender := newFakeSender()
	sender.failSystemic(ids[1])
	captureLog(t)
	before := getScoreStateRows(t, db, ids)

	runNotifyStageMayFail(t, context.Background(), db, sender, defaultNotifyConfig(), notifyNow)

	t.Run("no send after it", func(t *testing.T) {
		wantSendsInOrder(t, sender, ids[2], ids[1])
		if n := sender.callsAfterSystemic(); n != 0 {
			t.Errorf("%d sends started after the systemic error, want 0", n)
		}
	})

	t.Run("the job that hit it is unchanged", func(t *testing.T) {
		wantScoreState(t, "job 2", getScoreStateRow(t, db, ids[1]), before[1])
	})

	t.Run("the job after it is unchanged", func(t *testing.T) {
		wantScoreState(t, "job 1", getScoreStateRow(t, db, ids[0]), before[0])
	})

	t.Run("the job sent before it stays notified", func(t *testing.T) {
		wantScoreState(t, "job 3", getScoreStateRow(t, db, ids[2]), notifiedRow(notifyNow))
	})

	t.Run("the next run, with the cause fixed, sends the two jobs", func(t *testing.T) {
		sender.sendWorks(ids[1])
		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)
		wantSendsInOrder(t, sender, ids[2], ids[1], ids[1], ids[0])
		for _, id := range ids[:2] {
			wantScoreState(t, fmt.Sprintf("job %d", id), getScoreStateRow(t, db, id), notifiedRow(notifyLaterRun))
		}
	})
}

// ---------------------------------------------------------------------------
// 4b. Unclear refusal: the next send decides who is at fault
// ---------------------------------------------------------------------------

// wantRefusedRow checks a job whose one send got the unclear refusal and
// was blamed: still 'scored', attempts 1, the refusal saved as its error.
func wantRefusedRow(t *testing.T, db *sql.DB, what string, id int64, before scoreStateRow) {
	t.Helper()
	got := getScoreStateRow(t, db, id)
	if !got.Error.Valid || !strings.Contains(got.Error.String, "some new reason") {
		t.Errorf("%s: error = %v, want the refusal's text", what, got.Error)
	}
	got.Error = sql.NullString{} // checked above; compare the rest
	want := before
	want.Attempts = 1
	wantScoreState(t, what, got, want)
}

// wantSendIsSystemic checks the is_systemic flag of a job's only alert_sends row.
func wantSendIsSystemic(t *testing.T, db *sql.DB, what string, id int64, wantSystemic bool) {
	t.Helper()
	sends := getAlertSends(t, db, id)
	if len(sends) != 1 || sends[0].IsSystemic != wantSystemic {
		t.Errorf("%s: alert_sends %+v, want one row with is_systemic %v", what, sends, wantSystemic)
	}
}

// Job 1 (7.0) is refused; job 2 (8.0) is sent after it and works. So the
// chat is fine and job 1's text is the likely reason: job 1 is blamed and
// the better jobs still go out.
func TestNotify_UnclearRefusalThenAWorkingSendBlamesTheRefusedJob(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	refused := addScoredJob(t, db, company, 1, notifyJob{overall: 7})
	better := addScoredJob(t, db, company, 2, notifyJob{overall: 8})
	best := addScoredJob(t, db, company, 3, notifyJob{overall: 9})
	sender := newFakeSender()
	sender.failUnclear(refused)
	before := getScoreStateRow(t, db, refused)
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, refused, better, best)
	wantRefusedRow(t, db, "job 1", refused, before)
	wantSendIsSystemic(t, db, "job 1", refused, false)
	wantNotifySummary(t, logOutput, notifySummary{sent: 2, failed: 1})
	for _, id := range []int64{better, best} {
		wantScoreState(t, fmt.Sprintf("job %d", id), getScoreStateRow(t, db, id), notifiedRow(notifyNow))
	}
}

// Job 2's own failure ("message too long") says the chat works too, so
// job 1 is blamed as well.
func TestNotify_UnclearRefusalThenAJobErrorBlamesBoth(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	refused := addScoredJob(t, db, company, 1, notifyJob{overall: 7})
	tooLong := addScoredJob(t, db, company, 2, notifyJob{overall: 8})
	best := addScoredJob(t, db, company, 3, notifyJob{overall: 9})
	sender := newFakeSender()
	sender.failUnclear(refused)
	sender.failWith(tooLong, errors.New("message too long (made up)"))
	before := getScoreStateRow(t, db, refused)
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, refused, tooLong, best)
	wantRefusedRow(t, db, "job 1", refused, before)
	if got := getScoreStateRow(t, db, tooLong); got.Attempts != 1 {
		t.Errorf("job 2: attempts = %d, want 1", got.Attempts)
	}
	wantSendIsSystemic(t, db, "job 2", tooLong, false)
	wantScoreState(t, "job 3", getScoreStateRow(t, db, best), notifiedRow(notifyNow))
}

// Job 1 is refused, then job 2 is refused too, or hits a systemic error:
// the chat is the likely reason. The run stops, no job is blamed, and the
// next run tries the same jobs again.
func TestNotify_UnclearRefusalThenAChatProblemStopsTheRunAndBlamesNoJob(t *testing.T) {
	tests := []struct {
		name      string
		breakJob2 func(sender *fakeSender, id int64)
	}{
		{"job 2 refused too", (*fakeSender).failUnclear},
		{"job 2 hits a systemic error", (*fakeSender).failSystemic},
		{"the run is cancelled during job 2's send", nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := newTestDB(t)
			company := addScoreCompany(t, db)
			ids := []int64{
				addScoredJob(t, db, company, 1, notifyJob{overall: 7}),
				addScoredJob(t, db, company, 2, notifyJob{overall: 8}),
				addScoredJob(t, db, company, 3, notifyJob{overall: 9}),
			}
			sender := newFakeSender()
			sender.failUnclear(ids[0])
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.breakJob2 != nil {
				test.breakJob2(sender, ids[1])
			} else {
				sender.duringSend = func(_ context.Context, alert testAlert) {
					if alert.JobID == ids[1] {
						cancel()
					}
				}
			}
			before := getScoreStateRows(t, db, ids)
			captureLog(t)

			err := callNotifyStage(ctx, db, sender, defaultNotifyConfig(), notifyNow)

			if err == nil {
				t.Error("notify stage returned nil, want an error: the poll must show that it stopped")
			}
			wantSendsInOrder(t, sender, ids[0], ids[1])
			for i, id := range ids {
				wantScoreState(t, fmt.Sprintf("job %d", id), getScoreStateRow(t, db, id), before[i])
			}
			wantSendIsSystemic(t, db, "job 1", ids[0], true)
			wantSendIsSystemic(t, db, "job 2", ids[1], true)
		})
	}
}

// The best job is sent last. Job 1 went out before it, so the chat works
// and job 2's text is the likely reason: it is blamed, the run ends
// without an error. (Else a refused best job would stop every run.)
func TestNotify_UnclearRefusalAfterAWorkingSendBlamesTheRefusedJob(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	works := addScoredJob(t, db, company, 1, notifyJob{overall: 7})
	refused := addScoredJob(t, db, company, 2, notifyJob{overall: 9})
	sender := newFakeSender()
	sender.failUnclear(refused)
	before := getScoreStateRow(t, db, refused)
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, works, refused)
	wantScoreState(t, "job 1", getScoreStateRow(t, db, works), notifiedRow(notifyNow))
	wantRefusedRow(t, db, "job 2", refused, before)
	wantSendIsSystemic(t, db, "job 2", refused, false)
}

// Two refused jobs next to each other, after a send that worked: both are
// blamed, and the better job after them still goes out.
func TestNotify_TwoUnclearRefusalsAfterAWorkingSendBlameBoth(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	works := addScoredJob(t, db, company, 1, notifyJob{overall: 7})
	refusedA := addScoredJob(t, db, company, 2, notifyJob{overall: 8})
	refusedB := addScoredJob(t, db, company, 3, notifyJob{overall: 8.5})
	best := addScoredJob(t, db, company, 4, notifyJob{overall: 9})
	sender := newFakeSender()
	sender.failUnclear(refusedA)
	sender.failUnclear(refusedB)
	before := getScoreStateRows(t, db, []int64{refusedA, refusedB})
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, works, refusedA, refusedB, best)
	wantRefusedRow(t, db, "job 2", refusedA, before[0])
	wantRefusedRow(t, db, "job 3", refusedB, before[1])
	wantScoreState(t, "job 4", getScoreStateRow(t, db, best), notifiedRow(notifyNow))
}

// The only job of the run is refused: no send shows whether the chat
// works. The run stops as for a systemic error; the row is unchanged.
func TestNotify_UnclearRefusalOfTheOnlyJobStopsTheRun(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	refused := addScoredJob(t, db, company, 1, notifyJob{overall: 9})
	sender := newFakeSender()
	sender.failUnclear(refused)
	before := getScoreStateRow(t, db, refused)
	captureLog(t)

	err := callNotifyStage(context.Background(), db, sender, defaultNotifyConfig(), notifyNow)

	if err == nil {
		t.Error("notify stage returned nil, want an error that names the job")
	}
	wantScoreState(t, "job 1", getScoreStateRow(t, db, refused), before)
	wantSendIsSystemic(t, db, "job 1", refused, true)
}

// A cancelled run (cron kill, Ctrl-C) says nothing about the jobs. The
// cancel comes while the send of job 2 (the lower overall) is out; that
// send then fails with "context canceled", an error for job 2 (#43). Job 2
// must not get attempts + 1, and job 1 must not be sent. Not in #41's
// list: it is the rule of the score stage (TestScore_CancelledRunBlamesNoJob).
func TestNotify_CancelledRunBlamesNoJob(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	ids := []int64{
		addScoredJob(t, db, company, 1, notifyJob{overall: 8}),
		addScoredJob(t, db, company, 2, notifyJob{overall: 7}), // sent first
	}
	sender := newFakeSender()
	ctx, cancel := context.WithCancel(context.Background())
	sender.duringSend = func(context.Context, testAlert) { cancel() } // cancelled while the first send is out
	captureLog(t)
	before := getScoreStateRows(t, db, ids)

	runNotifyStageMayFail(t, ctx, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, ids[1]) // no send after the cancel
	for i, id := range ids {
		wantScoreState(t, fmt.Sprintf("job %d", id), getScoreStateRow(t, db, id), before[i])
	}
}

// The cancel comes during the send of job 2, but Telegram's answer came
// back first: the alert is out. Job 2 must be saved as 'notified' (or the
// next run sends it again), and job 1 must not be sent.
func TestNotify_SendThatWorkedBeforeACancelIsSaved(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	ids := []int64{
		addScoredJob(t, db, company, 1, notifyJob{overall: 8}),
		addScoredJob(t, db, company, 2, notifyJob{overall: 7}), // sent first
	}
	sender := newFakeSender()
	sender.answersBeforeCancel = true
	ctx, cancel := context.WithCancel(context.Background())
	sender.duringSend = func(context.Context, testAlert) { cancel() }
	captureLog(t)
	before := getScoreStateRow(t, db, ids[0])

	runNotifyStageMayFail(t, ctx, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, ids[1]) // no send after the cancel
	wantScoreState(t, "job 2, sent before the cancel", getScoreStateRow(t, db, ids[1]), notifiedRow(notifyNow))
	wantScoreState(t, "job 1, never sent", getScoreStateRow(t, db, ids[0]), before)
}

// The job leaves 'scored' while its alert is out (its content changed and
// the poller sent it back to 'new'). The stage must not overwrite that
// state, and says so in the log.
func TestNotify_StateChangedDuringTheSendIsNotOverwritten(t *testing.T) {
	db := newTestDB(t)
	id := addScoredJob(t, db, addScoreCompany(t, db), 1, notifyJob{overall: 8})
	sender := newFakeSender()
	sender.duringSend = func(context.Context, testAlert) {
		if _, err := db.Exec(`UPDATE applications SET state = 'new' WHERE job_id = ?`, id); err != nil {
			t.Error(err)
		}
	}
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	if got := getScoreStateRow(t, db, id); got.State != "new" {
		t.Errorf("state = %q, want %q: the state set during the send stays", got.State, "new")
	}
	if !strings.Contains(logOutput.String(), "state changed") {
		t.Errorf("log does not say that the state changed during the send\nlog:\n%s", logOutput)
	}
}

// ---------------------------------------------------------------------------
// 5. The cap per run takes the highest overall; they go out lowest first
// ---------------------------------------------------------------------------

// The job numbers (and every time column) do not follow overall, so the
// order shows that the stage sorts by overall, not by age or ID.
func TestNotify_LowestOverallFirst(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoredJob(t, db, company, 1, notifyJob{overall: 7.5})
	addScoredJob(t, db, company, 2, notifyJob{overall: 9.0})
	addScoredJob(t, db, company, 3, notifyJob{overall: 6.5})
	addScoredJob(t, db, company, 4, notifyJob{overall: 8.0})
	sender := newFakeSender()
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, 3, 1, 4, 2)
}

func TestNotify_CapPerRun(t *testing.T) {
	t.Run("12 ready jobs, max_per_run 10: the best 10, the best one last; the next run sends the other two", func(t *testing.T) {
		db := newTestDB(t)
		company := addScoreCompany(t, db)
		// Jobs 1 to 12; the two lowest are jobs 3 and 8, the best is job 5.
		for n, overall := range []float64{7.0, 8.5, 6.1, 7.4, 9.5, 6.8, 9.0, 6.0, 7.9, 8.0, 6.5, 7.2} {
			addScoredJob(t, db, company, n+1, notifyJob{overall: overall})
		}
		sender := newFakeSender()
		logOutput := captureLog(t)

		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

		firstRun := []int64{11, 6, 1, 12, 4, 9, 10, 2, 7, 5}
		wantSendsInOrder(t, sender, firstRun...)
		wantNotifySummary(t, logOutput, notifySummary{sent: 10, waiting: 2})
		for _, id := range []int64{3, 8} {
			if got := getScoreStateRow(t, db, id); got.State != "scored" {
				t.Errorf("job %d: state %q, want it to wait in 'scored'", id, got.State)
			}
		}

		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)
		wantSendsInOrder(t, sender, append(firstRun, 8, 3)...)
	})

	t.Run("failed sends use the cap too", func(t *testing.T) {
		db := newTestDB(t)
		company := addScoreCompany(t, db)
		for n, overall := range []float64{7.0, 8.0, 9.0} { // jobs 1 to 3
			addScoredJob(t, db, company, n+1, notifyJob{overall: overall})
		}
		sender := newFakeSender()
		sender.failWith(3, errors.New("message too long (made up)"))
		cfg := defaultNotifyConfig()
		cfg.MaxPerRun = 2
		captureLog(t)

		runNotifyStage(t, db, sender, cfg, notifyNow)

		wantSendsInOrder(t, sender, 2, 3) // job 1 waits: two sends were made
	})
}

// overall 8.0 is a top fit, 7.9 is not; the limit comes from the config.
// The last case is 8 on paper: 0.40×5 + 0.25×10 + 0.20×10 + 0.15×10.
func TestNotify_TopFitFromTopOverall(t *testing.T) {
	scores := ScoreCategories{
		TechFit: CriterionScore{Score: 5}, RoleFit: CriterionScore{Score: 10},
		SeniorityFit: CriterionScore{Score: 10}, LocationFit: CriterionScore{Score: 10},
	}
	tests := []struct {
		name       string
		topOverall float64
		overall    float64
		want       bool
	}{
		{"8.0 at the default limit", DefaultNotifyTopOverall, 8.0, true},
		{"7.9 at the default limit", DefaultNotifyTopOverall, 7.9, false},
		{"7.95, shown as 8.0, is below the limit", DefaultNotifyTopOverall, 7.95, false},
		{"7.5 at a limit of 7.5", 7.5, 7.5, true},
		{"9.4 at a limit of 9.5", 9.5, 9.4, false},
		{"a hair below the limit from rounding", 8.0, math.Nextafter(8, 0), true},
		{"8 from the weights", 8.0, computeOverall(JobScore{Categories: scores}, DefaultScoreWeights), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoredJob(t, db, addScoreCompany(t, db), 1, notifyJob{overall: tt.overall})
			sender := newFakeSender()
			cfg := defaultNotifyConfig()
			cfg.TopOverall = tt.topOverall
			captureLog(t)

			runNotifyStage(t, db, sender, cfg, notifyNow)

			if alert, ok := sender.alertFor(id); !ok || alert.IsTopFit != tt.want {
				t.Errorf("sent %v, IsTopFit %v; want sent, IsTopFit %v", ok, alert.IsTopFit, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 6. A delisted job is not sent; a hidden job is sent with its hidden flag
// ---------------------------------------------------------------------------

func TestNotify_DelistedJobIsNotSent(t *testing.T) {
	db := newTestDB(t)
	id := addScoredJob(t, db, addScoreCompany(t, db), 1, notifyJob{overall: 9, delisted: true})
	sender := newFakeSender()
	captureLog(t)
	before := getScoreStateRow(t, db, id)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender) // none: nobody can apply to it
	wantScoreState(t, "delisted job", getScoreStateRow(t, db, id), before)
}

func TestNotify_HiddenJobIsSentWithItsFlag(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	hidden := addScoredJob(t, db, company, 1, notifyJob{overall: 8, hidden: true})
	shown := addScoredJob(t, db, company, 2, notifyJob{overall: 7})
	sender := newFakeSender()
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, shown, hidden)
	wantScoreState(t, "hidden job", getScoreStateRow(t, db, hidden), notifiedRow(notifyNow))
	if alert, _ := sender.alertFor(hidden); !alert.Hidden {
		t.Error("hidden job: alert.Hidden = false, want true")
	}
	if alert, _ := sender.alertFor(shown); alert.Hidden {
		t.Error("job on the public board: alert.Hidden = true, want false")
	}
}

// A job in another state is not sent, even with a scores row above the
// threshold: 'detailed' with an old scores row (its content changed and
// it waits to be scored again), and 'notified' (sent before).
func TestNotify_SkipsOtherStates(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	ids := map[string]int64{
		"detailed": addScoredJob(t, db, company, 1, notifyJob{overall: 9, state: "detailed"}),
		"notified": addScoredJob(t, db, company, 2, notifyJob{overall: 9, state: "notified"}),
	}
	before := map[string]scoreStateRow{}
	for name, id := range ids {
		before[name] = getScoreStateRow(t, db, id)
	}
	sender := newFakeSender()
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender) // none
	for name, id := range ids {
		wantScoreState(t, name, getScoreStateRow(t, db, id), before[name])
	}
}

// ---------------------------------------------------------------------------
// 7. The newest scores row decides
// ---------------------------------------------------------------------------

// Each job has two scores rows: the older one made at the job's time, the
// newer one an hour later (and with a higher id).
//
//	job 1  older overall 9, newest overall 4  → below: not sent
//	job 2  older overall 3, newest overall 8  → sent, with the newest row's values
func TestNotify_NewestScoresRowDecides(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	newestTime := func(n int) string {
		return time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC).Add(time.Duration(n)*time.Hour + time.Hour).Format(time.RFC3339)
	}
	newestScores := testCategoryScores{TechFit: 10, RoleFit: 9, SeniorityFit: 5, LocationFit: 3}

	wentDown := addScoredJob(t, db, company, 1, notifyJob{overall: 9})
	addScoresRow(t, db, wentDown, 4, newestScores, "newest summary of job 1", newestTime(1))
	wentUp := addScoredJob(t, db, company, 2, notifyJob{overall: 3})
	addScoresRow(t, db, wentUp, 8, newestScores, "newest summary of job 2", newestTime(2))
	sender := newFakeSender()
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, wentUp)
	wantNotifySummary(t, logOutput, notifySummary{sent: 1, below: 1})
	alert, _ := sender.alertFor(wentUp)
	if alert.Overall != 8 || alert.Summary != "newest summary of job 2" || alert.Scores != newestScores {
		t.Errorf("alert of job 2 = overall %g, summary %q, scores %+v\nwant the newest row's: overall 8, summary %q, scores %+v",
			alert.Overall, alert.Summary, alert.Scores, "newest summary of job 2", newestScores)
	}
}

// ---------------------------------------------------------------------------
// 8. The alert carries what the sender needs
// ---------------------------------------------------------------------------

func TestNotify_AlertCarriesWhatTheSenderNeeds(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	full := addScoredJob(t, db, company, 7, notifyJob{overall: 8.8})
	if _, err := db.Exec(`UPDATE scores SET fits = 'made-up fits', gap = 'made-up gap' WHERE job_id = ?`, full); err != nil {
		t.Fatal(err)
	}
	missing := addScoredJob(t, db, company, 8, notifyJob{overall: 6.5, missingFields: true})
	sender := newFakeSender()
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	t.Run("every field", func(t *testing.T) {
		got, ok := sender.alertFor(full)
		if !ok {
			t.Fatalf("job 7 was not sent; sends: %v", sender.jobsCalled())
		}
		want := testAlert{
			JobID:          7,
			Company:        scoreCompanyName,
			Title:          scoreTitleOf(7),
			Location:       scoreJobLocation,
			EmploymentType: scoreJobEmploymentType,
			Hidden:         false,
			Overall:        8.8,
			IsTopFit:       true,
			Scores:         testCategoryValues,
			Fits:           "made-up fits",
			Gap:            "made-up gap",
			Summary:        summaryOf(7),
			PostingURL:     urlOf(7),
			JobPageURL:     testBaseURL + "/jobs/7",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("alert:\n got  %+v\n want %+v", got, want)
		}
	})

	// addScoresRow sets neither fits nor gap, like a score made before #71.
	t.Run("a NULL location, employment type, fits or gap is empty", func(t *testing.T) {
		got, ok := sender.alertFor(missing)
		if !ok {
			t.Fatalf("job 8 was not sent; sends: %v", sender.jobsCalled())
		}
		if got.Location != "" || got.EmploymentType != "" || got.Fits != "" || got.Gap != "" {
			t.Errorf("location %q, employment type %q, fits %q, gap %q, want all empty", got.Location, got.EmploymentType, got.Fits, got.Gap)
		}
		if got.Summary != summaryOf(8) {
			t.Errorf("summary = %q, want %q: the alert of an old score shows it", got.Summary, summaryOf(8))
		}
	})
}

// ---------------------------------------------------------------------------
// 9. No transaction is open during a send
// ---------------------------------------------------------------------------

func TestNotify_NoOpenTransactionDuringSend(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoredJob(t, db, company, 1, notifyJob{overall: 8})
	sender := newFakeSender()
	var writeErr error
	sender.duringSend = func(context.Context, testAlert) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, writeErr = db.ExecContext(ctx, `UPDATE companies SET name = name WHERE id = ?`, company)
	}
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	if n := sender.callCount(); n != 1 {
		t.Fatalf("%d sends, want 1 (the check needs a send to run in)", n)
	}
	if writeErr != nil {
		t.Errorf("a write during the send failed: %v\nwant it to succeed: the stage must not hold a write transaction across a send", writeErr)
	}
}

// ---------------------------------------------------------------------------
// 10. The summary log line
// ---------------------------------------------------------------------------

// Threshold 6, cap 2:
//
//	job 6  overall 7    → the send fails: failed (send 1)
//	job 7  overall 9    → sent (send 2)
//	job 5  overall 6.5  → the cap is used up: waiting
//	job 4  overall 8, attempts = 3 → stuck, no send, uses no cap
//	job 3  overall 5    → below
//	job 2  overall 9, delisted     → not counted
//	job 1  overall 9, 'detailed'   → not counted
//
// "checked" is 2 if it counts the jobs loaded for a send, 5 if it counts
// every listed 'scored' job: #41 does not say, so both pass.
func TestNotify_SummaryLogLine(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoredJob(t, db, company, 1, notifyJob{overall: 9, state: "detailed"})
	addScoredJob(t, db, company, 2, notifyJob{overall: 9, delisted: true})
	addScoredJob(t, db, company, 3, notifyJob{overall: 5})
	addScoredJob(t, db, company, 4, notifyJob{overall: 8, attempts: 3})
	addScoredJob(t, db, company, 5, notifyJob{overall: 6.5})
	addScoredJob(t, db, company, 6, notifyJob{overall: 7})
	addScoredJob(t, db, company, 7, notifyJob{overall: 9})
	sender := newFakeSender()
	sender.failWith(6, errors.New("message too long (made up)"))
	cfg := defaultNotifyConfig()
	cfg.MaxPerRun = 2
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, cfg, notifyNow)

	wantSendsInOrder(t, sender, 6, 7)
	wantNotifySummary(t, logOutput, notifySummary{sent: 1, failed: 1, below: 1, waiting: 1, stuck: 1})
	if checked := readNotifySummary(t, logOutput).checked; checked != 2 && checked != 5 {
		t.Errorf("checked = %d, want 2 (the jobs loaded for a send) or 5 (every listed 'scored' job)", checked)
	}
}

// ---------------------------------------------------------------------------
// 11. No sender: one log line, nothing else
// ---------------------------------------------------------------------------

func TestNotify_NoSenderLogsOneLineAndDoesNothing(t *testing.T) {
	db := newTestDB(t)
	id := addScoredJob(t, db, addScoreCompany(t, db), 1, notifyJob{overall: 9})
	logOutput := captureLog(t)
	before := getScoreStateRow(t, db, id)

	err := callNotifyStage(context.Background(), db, nil, defaultNotifyConfig(), notifyNow)

	if err != nil {
		t.Fatalf("notify stage without a sender: err = %v, want nil", err)
	}
	wantScoreState(t, "waiting job", getScoreStateRow(t, db, id), before)
	lines := strings.Split(strings.TrimSpace(logOutput.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "match: notify") {
		t.Errorf("log = %q, want one line that starts with \"match: notify\" and says there is no sender", lines)
	}
}
