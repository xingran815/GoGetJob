package match

// Failing tests for issue #28, part A: the scoring stage (temp DB, fake
// scorer). You write the stage, then connect it in adapter_test.go
// (callScoreStage). The fake scorer is in score_fake_test.go.
//
// The stage looks at every job in state 'detailed' that is still listed
// (delisted_at IS NULL) and has attempts < 3, best rank first, then newest
// first (#40, rank_test.go). Rules these tests check, from #28 unless a line
// names another source:
//
//   - allowed calls = the smaller of the cap per run and (the cap per day −
//     the calls made today), never below 0. Every call that reached the
//     scorer counts in both, whatever happens to its job afterwards; a
//     systemic error or a call cut off by the stop does not. Stuck and
//     delisted jobs use neither.
//   - Answer passes the checks → one new scores row, and state 'scored',
//     attempts 0, error NULL, state_changed_at = now. Both in one
//     transaction. Old scores rows of the job stay.
//     Plan, section 8: categories = the answer's "categories" object,
//     reasoning = summary, salary_estimate = salary.text, result_json =
//     the answer. Lesson deck: created_at = now.
//   - A score outside 0 to 10, or an answer that does not parse → an error
//     for this job. Lesson deck: a missing score is an error too, not a 0.
//   - Error for this job (also a call that ran into its own deadline) →
//     state stays 'detailed', attempts + 1, error saved, no scores row.
//     The run goes on.
//   - attempts >= 3 → no call, row unchanged, counted as stuck.
//   - A quote that is not in the job text is removed from what is stored
//     and counted; the job is still scored. Lesson deck: a quote that
//     differs from the text only in white space is kept.
//   - overall = the sum of weight × score, computed in Go. The location
//     verdict "not_eligible" caps it at 3.
//   - Systemic error → that job's row is unchanged and no call starts
//     after it. A call that was running at that moment costs its job no
//     attempt. A failed database write stops the run the same way.
//   - A delisted job, or a job in another state, gets no call. A hidden
//     job (is_listed = 0) is scored like any other.
//   - Every call has its own deadline. At most cfg.Workers calls run at the
//     same time. No write transaction is open during a call.
//   - One summary line:
//     match: score checked=N scored=N failed=N waiting=N stuck=N quotes_removed=N tokens in=N cached=N out=N
//   - No scorer → one log line, nothing else, no error.
//
// What these tests leave to you, because #28 does not say:
//
//   - which column "newest" means: every time column and the id of a test
//     job grow together;
//   - what "today" is (UTC day, local day, the last 24 hours): scores are
//     made 5 minutes or 2 days before now;
//   - whether the stage returns an error after a systemic error, a
//     cancelled run or a failed write;
//   - whether a call that is running when a systemic error comes back is
//     cut off or may finish;
//   - what "checked" counts when jobs wait or are stuck; whether result_json
//     keeps a removed quote; what an empty quote is; whether overall is
//     rounded; weights that do not add up to 1.
//
// Run them with: go test ./internal/match/ and go test -race ./internal/match/
// All data here is made up.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// scoreCompanyName is the name of the one company the test jobs belong to.
const scoreCompanyName = "Acme Compute"

// Location and employment type of a test job that sets no other.
const (
	scoreJobLocation       = "Example City"
	scoreJobEmploymentType = "Full-time"
)

// anyCount in a scoreSummary means: this test does not pin that number.
const anyCount = -1

var (
	scoreNow      = time.Date(2026, 11, 29, 12, 30, 0, 0, time.UTC)
	scoreNowText  = scoreNow.Format(time.RFC3339)
	scoreLaterRun = scoreNow.Add(10 * time.Minute) // the same day, however "today" is read
	scoreThirdRun = scoreNow.Add(20 * time.Minute)
	earlierToday  = scoreNow.Add(-5 * time.Minute) // "today", however it is read
	twoDaysAgo    = scoreNow.Add(-48 * time.Hour)  // not "today", however it is read

	defaultScoreWeights = testScoreWeights{TechFit: 0.40, RoleFit: 0.25, SeniorityFit: 0.20, LocationFit: 0.15}
)

// defaultScoreConfig is the config of #28 with a short deadline: caps 25
// and 150, 2 workers, the default weights.
func defaultScoreConfig() testScoreConfig {
	return testScoreConfig{
		MaxPerRun:      25,
		MaxPerDay:      150,
		RequestTimeout: 2 * time.Second,
		Workers:        2,
		Weights:        defaultScoreWeights,
	}
}

// oneWorkerConfig is defaultScoreConfig with one worker, for tests that
// check the order of the calls.
func oneWorkerConfig() testScoreConfig {
	cfg := defaultScoreConfig()
	cfg.Workers = 1
	return cfg
}

// scoreJob is one job to insert. Zero values: state 'detailed', listed,
// shown on the public board, description scoreJobText, attempts 0, no error.
type scoreJob struct {
	state         string  // applications.state; "" means 'detailed'
	text          *string // jobs.description; nil means scoreJobText
	delisted      bool    // jobs.delisted_at is set
	hidden        bool    // jobs.is_listed = 0
	attempts      int     // applications.attempts
	lastError     *string // applications.error; nil = NULL
	missingFields bool    // jobs.location and jobs.employment_type are NULL
}

// scoreJobTime is every time column of test job number n: a higher number
// is a newer job, whichever column "newest" reads.
func scoreJobTime(n int) string {
	return time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Hour).Format(time.RFC3339)
}

// addScoreCompany inserts the test company and returns companies.id.
func addScoreCompany(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	res, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES (?, 'ashby', 'acme')`, scoreCompanyName)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// addScoreJob inserts job number n and its applications row, and returns
// jobs.id, which is n. Its title is scoreTitleOf(n).
func addScoreJob(t *testing.T, db *sql.DB, companyID int64, n int, j scoreJob) int64 {
	t.Helper()
	if j.state == "" {
		j.state = "detailed"
	}
	text := scoreJobText
	if j.text != nil {
		text = *j.text
	}
	location, employmentType := str(scoreJobLocation), str(scoreJobEmploymentType)
	if j.missingFields {
		location, employmentType = nil, nil
	}
	changedAt := scoreJobTime(n)
	var delistedAt *string
	if j.delisted {
		delistedAt = str(changedAt)
	}
	if _, err := db.Exec(`
		INSERT INTO jobs (id, company_id, source_job_id, title, location, url, description, content_hash,
		                  first_seen_at, last_seen_at, content_changed_at, posted_at,
		                  employment_type, is_listed, delisted_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'hash', ?, ?, ?, ?, ?, ?, ?)`,
		n, companyID, sourceJobIDOf(n), scoreTitleOf(n), location, urlOf(n), text,
		changedAt, changedAt, changedAt, changedAt,
		employmentType, !j.hidden, delistedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO applications (job_id, state, state_changed_at, attempts, error) VALUES (?, ?, ?, ?, ?)`,
		n, j.state, changedAt, j.attempts, j.lastError); err != nil {
		t.Fatal(err)
	}
	return int64(n)
}

// addScoreJobs inserts the jobs number first to last, all with the same
// values, and returns their ids in that order.
func addScoreJobs(t *testing.T, db *sql.DB, companyID int64, first, last int, j scoreJob) []int64 {
	t.Helper()
	var ids []int64
	for n := first; n <= last; n++ {
		ids = append(ids, addScoreJob(t, db, companyID, n, j))
	}
	return ids
}

// addScoresMadeAt inserts count jobs that are already 'scored' (numbers
// from firstN on), each with one scores row made at madeAt.
func addScoresMadeAt(t *testing.T, db *sql.DB, companyID int64, firstN, count int, madeAt time.Time) {
	t.Helper()
	for n := firstN; n < firstN+count; n++ {
		jobID := addScoreJob(t, db, companyID, n, scoreJob{state: "scored"})
		addOldScore(t, db, jobID, madeAt)
	}
}

// addOldScore inserts one scores row for the job, made at madeAt, with
// overall 2 and reasoning "old".
func addOldScore(t *testing.T, db *sql.DB, jobID int64, madeAt time.Time) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO scores (job_id, overall, categories, reasoning, model, prompt_version, created_at)
		VALUES (?, 2, '{}', 'old', 'old-model', 'old-version', ?)`,
		jobID, madeAt.UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
}

// scoreStateRow is the part of an applications row the scoring stage may change.
type scoreStateRow struct {
	State, StateChangedAt string
	Attempts              int
	Error                 sql.NullString
}

func getScoreStateRow(t *testing.T, db *sql.DB, jobID int64) scoreStateRow {
	t.Helper()
	var r scoreStateRow
	err := db.QueryRow(`SELECT state, state_changed_at, attempts, error FROM applications WHERE job_id = ?`, jobID).
		Scan(&r.State, &r.StateChangedAt, &r.Attempts, &r.Error)
	if err != nil {
		t.Fatalf("applications row of job %d: %v", jobID, err)
	}
	return r
}

// getScoreStateRows reads the rows of several jobs, in the order of ids.
func getScoreStateRows(t *testing.T, db *sql.DB, ids []int64) []scoreStateRow {
	t.Helper()
	var rows []scoreStateRow
	for _, id := range ids {
		rows = append(rows, getScoreStateRow(t, db, id))
	}
	return rows
}

// wantScoreState checks one job's applications row.
func wantScoreState(t *testing.T, what string, got, want scoreStateRow) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got  %+v\n want %+v", what, got, want)
	}
}

// scoredRow is the applications row of a job scored in the run at now.
func scoredRow(now time.Time) scoreStateRow {
	return scoreStateRow{State: "scored", StateChangedAt: now.UTC().Format(time.RFC3339)}
}

// storedScore is one scores row.
type storedScore struct {
	Overall                                 float64
	Categories, Reasoning                   string
	SalaryEstimate                          sql.NullString
	Model, PromptVersion, CreatedAt         string
	ResultJSON                              sql.NullString
	InputTokens, CachedTokens, OutputTokens int
}

// getStoredScores returns the scores rows of one job, oldest first.
func getStoredScores(t *testing.T, db *sql.DB, jobID int64) []storedScore {
	t.Helper()
	rows, err := db.Query(`
		SELECT overall, categories, reasoning, salary_estimate, model, prompt_version, created_at,
		       result_json, input_tokens, cached_tokens, output_tokens
		FROM scores
		WHERE job_id = ?
		ORDER BY id`, jobID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var scores []storedScore
	for rows.Next() {
		var s storedScore
		if err := rows.Scan(&s.Overall, &s.Categories, &s.Reasoning, &s.SalaryEstimate, &s.Model, &s.PromptVersion, &s.CreatedAt,
			&s.ResultJSON, &s.InputTokens, &s.CachedTokens, &s.OutputTokens); err != nil {
			t.Fatal(err)
		}
		scores = append(scores, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return scores
}

// getOnlyScore returns the one scores row of a job, and stops the test
// when the job has none or more than one.
func getOnlyScore(t *testing.T, db *sql.DB, jobID int64) storedScore {
	t.Helper()
	scores := getStoredScores(t, db, jobID)
	if len(scores) != 1 {
		t.Fatalf("job %d has %d scores rows, want 1", jobID, len(scores))
	}
	return scores[0]
}

// countScores returns the number of rows in the scores table.
func countScores(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM scores`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// storedCategories decodes scores.categories: the answer's "categories"
// object, as the plan (section 8) stores it.
func storedCategories(t *testing.T, score storedScore) testCategories {
	t.Helper()
	var categories testCategories
	if err := json.Unmarshal([]byte(score.Categories), &categories); err != nil {
		t.Fatalf("scores.categories is not the answer's categories object: %v\n%s", err, score.Categories)
	}
	return categories
}

// wantEvidence checks the quotes stored for one category.
func wantEvidence(t *testing.T, category string, got testCategory, want ...string) {
	t.Helper()
	if !slices.Equal(got.Evidence, want) { // a nil and an empty list are equal here
		t.Errorf("%s: stored evidence = %q, want %q", category, got.Evidence, want)
	}
}

// runScoreStage runs the stage and fails the test if it returns an error.
func runScoreStage(t *testing.T, db *sql.DB, scorer *fakeScorer, cfg testScoreConfig, now time.Time) {
	t.Helper()
	if err := callScoreStage(context.Background(), db, scorer, cfg, now); err != nil {
		t.Fatalf("scoring stage: %v", err)
	}
}

// runScoreStageMayFail runs the stage in a test where #28 does not say
// whether the stage returns an error (after a systemic error, a cancelled
// run, a failed write). The test goes on either way and checks the rows.
func runScoreStageMayFail(t *testing.T, ctx context.Context, db *sql.DB, scorer *fakeScorer, cfg testScoreConfig, now time.Time) {
	t.Helper()
	err := callScoreStage(ctx, db, scorer, cfg, now)
	if errors.Is(err, errScoreStageNotConnected) {
		t.Fatalf("scoring stage: %v", err)
	}
	if err != nil {
		t.Logf("scoring stage returned: %v (allowed here)", err)
	}
}

// scoreSummary are the numbers of the stage's summary log line.
type scoreSummary struct {
	checked, scored, failed, waiting, stuck, quotesRemoved int
	tokensIn, tokensCached, tokensOut                      int
}

var scoreSummaryPattern = regexp.MustCompile(
	`match: score checked=(\d+) scored=(\d+) failed=(\d+) waiting=(\d+) stuck=(\d+) quotes_removed=(\d+) tokens in=(\d+) cached=(\d+) out=(\d+)`)

// readScoreSummary finds the summary line in the log. It stops the test
// when the log has no such line, or more than one.
func readScoreSummary(t *testing.T, logOutput fmt.Stringer) scoreSummary {
	t.Helper()
	lines := scoreSummaryPattern.FindAllStringSubmatch(logOutput.String(), -1)
	if len(lines) != 1 {
		t.Fatalf("%d summary lines in the log, want 1 like\n  match: score checked=N scored=N failed=N waiting=N stuck=N quotes_removed=N tokens in=N cached=N out=N\nlog:\n%s",
			len(lines), logOutput)
	}
	var numbers [9]int
	for i := range numbers {
		numbers[i], _ = strconv.Atoi(lines[0][i+1]) // the pattern lets only digits through
	}
	return scoreSummary{
		checked: numbers[0], scored: numbers[1], failed: numbers[2], waiting: numbers[3], stuck: numbers[4],
		quotesRemoved: numbers[5], tokensIn: numbers[6], tokensCached: numbers[7], tokensOut: numbers[8],
	}
}

// wantScoreSummary checks the summary line. A field set to anyCount is
// not compared.
func wantScoreSummary(t *testing.T, logOutput fmt.Stringer, want scoreSummary) {
	t.Helper()
	got := readScoreSummary(t, logOutput)
	if want.checked == anyCount {
		got.checked = anyCount
	}
	if got != want {
		t.Errorf("summary line:\n got  %+v\n want %+v (%d = not compared)\nlog:\n%s", got, want, anyCount, logOutput)
	}
}

// titlesOf returns the titles of these job numbers, in the order given.
func titlesOf(numbers ...int) []string {
	var titles []string
	for _, n := range numbers {
		titles = append(titles, scoreTitleOf(n))
	}
	return titles
}

// wantCallsInOrder checks which jobs the scorer was called for, and in
// which order. Use it only with one worker.
func wantCallsInOrder(t *testing.T, scorer *fakeScorer, wantNumbers ...int) {
	t.Helper()
	if got, want := scorer.titlesCalled(), titlesOf(wantNumbers...); !slices.Equal(got, want) {
		t.Errorf("calls, in order:\n got  %q\n want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// 1. The answer passes the checks: one scores row, state 'scored'
// ---------------------------------------------------------------------------

func TestScore_Success(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	// The row of the lesson deck: one failed attempt before.
	id := addScoreJob(t, db, company, 1, scoreJob{attempts: 1, lastError: str("timeout")})
	result := goodScoreResult() // scores 10, 8, 6, 4 → overall 7.8
	result.Salary = testSalary{Text: str("100k to 120k"), Source: "job_text"}
	scorer := newFakeScorer()
	scorer.answerWithTokens(1, result, 5412, 2488, 1301)
	logOutput := captureLog(t)

	runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)

	t.Run("one call", func(t *testing.T) {
		wantCallsInOrder(t, scorer, 1)
	})

	t.Run("the job is scored, attempts 0, error NULL", func(t *testing.T) {
		wantScoreState(t, "after a good answer", getScoreStateRow(t, db, id), scoredRow(scoreNow))
	})

	t.Run("one scores row with the answer", func(t *testing.T) {
		score := getOnlyScore(t, db, id)
		if math.Abs(score.Overall-7.8) > 0.001 {
			t.Errorf("overall = %v, want 7.8 (0.40×10 + 0.25×8 + 0.20×6 + 0.15×4)", score.Overall)
		}
		categories := storedCategories(t, score)
		storedScores := []int{categories.TechFit.Score, categories.RoleFit.Score, categories.SeniorityFit.Score, categories.LocationFit.Score}
		if !slices.Equal(storedScores, []int{10, 8, 6, 4}) {
			t.Errorf("stored scores (tech, role, seniority, location) = %v, want [10 8 6 4]", storedScores)
		}
		wantEvidence(t, "tech_fit", categories.TechFit, quoteTech)
		wantEvidence(t, "role_fit", categories.RoleFit, quoteRole)
		wantEvidence(t, "seniority_fit", categories.SeniorityFit, quoteSeniority)
		wantEvidence(t, "location_fit", categories.LocationFit, quoteLocation)
		if categories.TechFit.Reason != result.Categories.TechFit.Reason {
			t.Errorf("stored reason of tech_fit = %q, want %q", categories.TechFit.Reason, result.Categories.TechFit.Reason)
		}
		if score.Reasoning != result.Summary {
			t.Errorf("reasoning = %q, want the answer's summary %q", score.Reasoning, result.Summary)
		}
		if score.SalaryEstimate.String != "100k to 120k" {
			t.Errorf("salary_estimate = %v, want the answer's salary text %q", score.SalaryEstimate, "100k to 120k")
		}
		if !score.ResultJSON.Valid || !json.Valid([]byte(score.ResultJSON.String)) || !strings.Contains(score.ResultJSON.String, result.Summary) {
			t.Errorf("result_json = %v, want the answer as JSON text", score.ResultJSON)
		}
	})

	t.Run("the scores row has the token counts", func(t *testing.T) {
		score := getOnlyScore(t, db, id)
		if score.InputTokens != 5412 || score.CachedTokens != 2488 || score.OutputTokens != 1301 {
			t.Errorf("tokens in, cached, out = %d, %d, %d, want 5412, 2488, 1301",
				score.InputTokens, score.CachedTokens, score.OutputTokens)
		}
	})

	t.Run("the scores row has model, prompt version and the run's clock", func(t *testing.T) {
		score := getOnlyScore(t, db, id)
		if score.Model != testScoreModel || score.PromptVersion != testScorePromptVersion {
			t.Errorf("model, prompt_version = %q, %q, want %q, %q", score.Model, score.PromptVersion, testScoreModel, testScorePromptVersion)
		}
		if score.CreatedAt != scoreNowText {
			t.Errorf("created_at = %q, want the run's clock %q", score.CreatedAt, scoreNowText)
		}
	})

	t.Run("the summary line", func(t *testing.T) {
		wantScoreSummary(t, logOutput, scoreSummary{checked: 1, scored: 1, tokensIn: 5412, tokensCached: 2488, tokensOut: 1301})
	})

	t.Run("a second run makes no call", func(t *testing.T) {
		runScoreStage(t, db, scorer, defaultScoreConfig(), scoreLaterRun)
		if n := scorer.callCount(); n != 1 {
			t.Errorf("%d calls after two runs, want 1", n)
		}
		if n := countScores(t, db); n != 1 {
			t.Errorf("%d scores rows after two runs, want 1", n)
		}
	})
}

// The scores row and the state change are one transaction: when one of the
// two writes fails, the other must not stay.
func TestScore_SuccessIsOneTransaction(t *testing.T) {
	tests := []struct {
		name    string
		trigger string // makes one of the two writes fail
	}{
		{"the state change fails: no scores row stays", `
			CREATE TRIGGER refuse_scored BEFORE UPDATE ON applications
			WHEN NEW.state = 'scored'
			BEGIN SELECT RAISE(ABORT, 'test: update refused'); END`},
		{"the scores row fails: the job is not scored", `
			CREATE TRIGGER refuse_score BEFORE INSERT ON scores
			BEGIN SELECT RAISE(ABORT, 'test: insert refused'); END`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			if _, err := db.Exec(tt.trigger); err != nil {
				t.Fatal(err)
			}
			scorer := newFakeScorer()
			captureLog(t)

			runScoreStageMayFail(t, context.Background(), db, scorer, defaultScoreConfig(), scoreNow)

			if n := scorer.callCount(); n != 1 {
				t.Fatalf("%d calls, want 1 (the check needs an answer to save)", n)
			}
			if n := countScores(t, db); n != 0 {
				t.Errorf("%d scores rows, want 0: the two writes must be one transaction", n)
			}
			if got := getScoreStateRow(t, db, id); got.State != "detailed" {
				t.Errorf("state = %q, want detailed: the two writes must be one transaction", got.State)
			}
		})
	}
}

// A job whose content changed is scored again later (#1 sends it back to
// 'new'). The old scores row stays as history; the new one is added.
func TestScore_OldScoresRowsStay(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	addOldScore(t, db, id, twoDaysAgo)
	scorer := newFakeScorer()
	captureLog(t)

	runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)

	scores := getStoredScores(t, db, id)
	if len(scores) != 2 {
		t.Fatalf("%d scores rows, want 2: the old one and the new one", len(scores))
	}
	if old := scores[0]; old.Overall != 2 || old.Reasoning != "old" || old.CreatedAt != twoDaysAgo.Format(time.RFC3339) {
		t.Errorf("the old scores row changed: %+v", old)
	}
	if latest := scores[1]; latest.CreatedAt != scoreNowText || latest.Reasoning != goodScoreResult().Summary {
		t.Errorf("the new scores row = %+v, want created_at %q and the new summary", latest, scoreNowText)
	}
}

// ---------------------------------------------------------------------------
// 2. An error for one job: it stays 'detailed', attempts + 1
// ---------------------------------------------------------------------------

func TestScore_JobError(t *testing.T) {
	t.Run("the job stays detailed, attempts + 1, error saved; the run goes on", func(t *testing.T) {
		db := newTestDB(t)
		company := addScoreCompany(t, db)
		other := addScoreJob(t, db, company, 1, scoreJob{})
		failing := addScoreJob(t, db, company, 2, scoreJob{}) // the newer one: called first
		scorer := newFakeScorer()
		scorer.failWith(2, errors.New("connection reset by test"))
		captureLog(t)
		before := getScoreStateRow(t, db, failing)

		runScoreStage(t, db, scorer, oneWorkerConfig(), scoreNow)

		got := getScoreStateRow(t, db, failing)
		if !got.Error.Valid || !strings.Contains(got.Error.String, "connection reset by test") {
			t.Errorf("error = %v, want text containing %q", got.Error, "connection reset by test")
		}
		got.Error = sql.NullString{} // checked above; compare the rest
		want := before               // state and state_changed_at stay
		want.Attempts = 1
		wantScoreState(t, "after a failed call", got, want)
		if n := len(getStoredScores(t, db, failing)); n != 0 {
			t.Errorf("%d scores rows for the failed job, want 0", n)
		}
		wantScoreState(t, "the other job", getScoreStateRow(t, db, other), scoredRow(scoreNow))
	})

	t.Run("a later success resets attempts and error", func(t *testing.T) {
		db := newTestDB(t)
		id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
		scorer := newFakeScorer()
		scorer.failWith(1, errors.New("connection reset by test"))
		captureLog(t)
		runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)
		if got := getScoreStateRow(t, db, id); got.Attempts != 1 {
			t.Fatalf("setup: attempts = %d after the failed run, want 1", got.Attempts)
		}

		scorer.answerWith(1, goodScoreResult())
		runScoreStage(t, db, scorer, defaultScoreConfig(), scoreLaterRun)

		wantScoreState(t, "after the later success", getScoreStateRow(t, db, id), scoredRow(scoreLaterRun))
	})

	t.Run("after the third failure the job is stuck: no more calls", func(t *testing.T) {
		db := newTestDB(t)
		id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{attempts: 2, lastError: str("timeout")})
		scorer := newFakeScorer()
		scorer.failWith(1, errors.New("connection reset by test"))
		logOutput := captureLog(t)
		runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)
		afterThirdFailure := getScoreStateRow(t, db, id)
		if afterThirdFailure.Attempts != 3 {
			t.Fatalf("attempts = %d after the third failure, want 3", afterThirdFailure.Attempts)
		}

		logOutput.Reset()
		scorer.answerWith(1, goodScoreResult()) // would work now, but must not be asked
		runScoreStage(t, db, scorer, defaultScoreConfig(), scoreLaterRun)

		if n := scorer.callCount(); n != 1 {
			t.Errorf("%d calls after two runs, want 1: a job with attempts 3 gets no call", n)
		}
		wantScoreState(t, "stuck job", getScoreStateRow(t, db, id), afterThirdFailure)
		wantScoreSummary(t, logOutput, scoreSummary{checked: anyCount, stuck: 1})
	})

	t.Run("a job loaded with attempts 3 gets no call and is counted as stuck", func(t *testing.T) {
		db := newTestDB(t)
		company := addScoreCompany(t, db)
		other := addScoreJob(t, db, company, 1, scoreJob{})
		stuck := addScoreJob(t, db, company, 2, scoreJob{attempts: 3, lastError: str("timeout")})
		scorer := newFakeScorer()
		logOutput := captureLog(t)
		before := getScoreStateRow(t, db, stuck)

		runScoreStage(t, db, scorer, oneWorkerConfig(), scoreNow)

		wantCallsInOrder(t, scorer, 1)
		wantScoreState(t, "stuck job", getScoreStateRow(t, db, stuck), before)
		wantScoreState(t, "the other job", getScoreStateRow(t, db, other), scoredRow(scoreNow))
		wantScoreSummary(t, logOutput, scoreSummary{checked: anyCount, scored: 1, stuck: 1,
			tokensIn: defaultInputTokens, tokensCached: defaultCachedTokens, tokensOut: defaultOutputTokens})
	})
}

// ---------------------------------------------------------------------------
// 3. A score outside 0 to 10, or an answer that does not parse
// ---------------------------------------------------------------------------

// changedAnswerJSON is goodScoreResult as JSON text, after change has
// edited it as a tree of maps: for answers the typed result cannot say,
// like a missing key.
func changedAnswerJSON(t *testing.T, change func(answer map[string]any)) string {
	t.Helper()
	var answer map[string]any
	if err := json.Unmarshal([]byte(answerJSON(goodScoreResult())), &answer); err != nil {
		t.Fatal(err)
	}
	change(answer)
	text, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// categoriesOf returns the "categories" object of an answer tree.
func categoriesOf(answer map[string]any) map[string]any {
	return answer["categories"].(map[string]any)
}

func TestScore_BadAnswerIsAJobError(t *testing.T) {
	goodJSON := answerJSON(goodScoreResult())
	tests := []struct {
		name       string
		answerText string
	}{
		// --- a score outside 0 to 10 ---
		{"a score of 11", answerJSON(scoreResultWithScores(11, 8, 6, 4))},
		{"a score of 14 in the last category", answerJSON(scoreResultWithScores(10, 8, 6, 14))},
		{"a score of -1", answerJSON(scoreResultWithScores(10, -1, 6, 4))},

		// --- an answer that does not parse ---
		{"plain text, no JSON", "Sorry, I cannot score this job."},
		{"an empty answer", ""},
		{"JSON that is cut off", goodJSON[:len(goodJSON)/2]},
		{"a score that is a word", changedAnswerJSON(t, func(answer map[string]any) {
			categoriesOf(answer)["tech_fit"].(map[string]any)["score"] = "high"
		})},

		// --- lesson deck, slide 5: a missing score must not pass as 0 ---
		{"a category without a score", changedAnswerJSON(t, func(answer map[string]any) {
			delete(categoriesOf(answer)["tech_fit"].(map[string]any), "score")
		})},
		{"a category is missing", changedAnswerJSON(t, func(answer map[string]any) {
			delete(categoriesOf(answer), "seniority_fit")
		})},
		{"no categories at all", changedAnswerJSON(t, func(answer map[string]any) {
			delete(answer, "categories")
		})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			scorer := newFakeScorer()
			scorer.answerWithText(1, tt.answerText)
			captureLog(t)
			before := getScoreStateRow(t, db, id)

			runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)

			if n := scorer.callCount(); n != 1 {
				t.Fatalf("%d calls, want 1", n)
			}
			got := getScoreStateRow(t, db, id)
			if !got.Error.Valid || got.Error.String == "" {
				t.Errorf("error = %v, want a text that says what is wrong with the answer", got.Error)
			}
			got.Error = sql.NullString{}
			want := before
			want.Attempts = 1
			wantScoreState(t, "after a bad answer", got, want)
			if n := countScores(t, db); n != 0 {
				t.Errorf("%d scores rows, want 0", n)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. Evidence: a quote that is not in the job text is removed and counted
// ---------------------------------------------------------------------------

func TestScore_QuoteNotInJobText(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	result := goodScoreResult()
	result.Categories.TechFit.Evidence = []string{quoteTech, quoteInvented}                     // one honest, one invented
	result.Categories.SeniorityFit.Evidence = []string{quoteInventedOther}                      // only an invented one
	result.Categories.LocationFit.Evidence = []string{quoteLocation, "5+ years", quoteInvented} // a short quote is still a quote
	scorer := newFakeScorer()
	scorer.answerWith(1, result)
	logOutput := captureLog(t)

	runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)

	t.Run("the job is still scored", func(t *testing.T) {
		wantScoreState(t, "job with three invented quotes", getScoreStateRow(t, db, id), scoredRow(scoreNow))
	})

	t.Run("the invented quotes are not stored, the others are", func(t *testing.T) {
		categories := storedCategories(t, getOnlyScore(t, db, id))
		wantEvidence(t, "tech_fit", categories.TechFit, quoteTech)
		wantEvidence(t, "role_fit", categories.RoleFit, quoteRole)
		wantEvidence(t, "seniority_fit", categories.SeniorityFit)
		wantEvidence(t, "location_fit", categories.LocationFit, quoteLocation, "5+ years")
	})

	t.Run("the scores do not change", func(t *testing.T) {
		score := getOnlyScore(t, db, id)
		if math.Abs(score.Overall-7.8) > 0.001 {
			t.Errorf("overall = %v, want 7.8: a removed quote does not change a score", score.Overall)
		}
	})

	t.Run("the summary line counts them", func(t *testing.T) {
		wantScoreSummary(t, logOutput, scoreSummary{checked: 1, scored: 1, quotesRemoved: 3,
			tokensIn: defaultInputTokens, tokensCached: defaultCachedTokens, tokensOut: defaultOutputTokens})
	})
}

// A red flag stands on its one quote: an invented or empty quote drops the
// flag and counts as one removed quote. Red flags have no column of their
// own (they are in result_json, as the model sent them), so this checks
// the checked answer directly.
func TestCheckAnswer_DropsRedFlagsWithInventedQuotes(t *testing.T) {
	result := goodScoreResult()
	result.RedFlags = []testRedFlag{
		{Flag: "on call at night", Evidence: quoteRole},        // in the job text: kept
		{Flag: "manages people", Evidence: quoteInventedOther}, // invented: dropped
		{Flag: "no quote", Evidence: ""},                       // backs nothing: dropped
	}

	checked, err := checkAnswer(ScoreAnswer{Text: answerJSON(result)}, scoreJobText, DefaultScoreWeights)
	if err != nil {
		t.Fatalf("checkAnswer: %v", err)
	}
	if checked.QuotesRemoved != 2 {
		t.Errorf("QuotesRemoved = %d, want 2 (two red flags dropped)", checked.QuotesRemoved)
	}
	if flags := checked.Score.RedFlags; len(flags) != 1 || flags[0].Flag != "on call at night" {
		t.Errorf("red flags kept = %+v, want only \"on call at night\"", flags)
	}
}

// Lesson deck, slide 6: the job text has a line break where the quote has
// a space. The words are the same, so the quote is honest and is kept.
func TestScore_QuoteAcrossALineBreakIsKept(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	result := goodScoreResult()
	result.Categories.RoleFit.Evidence = []string{quoteAcrossLineBreak}
	scorer := newFakeScorer()
	scorer.answerWith(1, result)
	logOutput := captureLog(t)

	runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)

	wantEvidence(t, "role_fit", storedCategories(t, getOnlyScore(t, db, id)).RoleFit, quoteAcrossLineBreak)
	if got := readScoreSummary(t, logOutput); got.quotesRemoved != 0 {
		t.Errorf("quotes_removed = %d, want 0: only the white space differs", got.quotesRemoved)
	}
}

// ---------------------------------------------------------------------------
// 5. overall: computed in Go from the weights; "not_eligible" caps it at 3
// ---------------------------------------------------------------------------

func TestScore_Overall(t *testing.T) {
	otherWeights := testScoreWeights{TechFit: 0.10, RoleFit: 0.20, SeniorityFit: 0.30, LocationFit: 0.40}
	tests := []struct {
		name                            string
		tech, role, seniority, location int
		verdict                         string
		weights                         testScoreWeights
		wantOverall                     float64
	}{
		// --- the weighted sum ---
		{"default weights: 0.40×10 + 0.25×8 + 0.20×6 + 0.15×4", 10, 8, 6, 4, verdictEligible, defaultScoreWeights, 7.8},
		{"other weights: 0.10×10 + 0.20×8 + 0.30×6 + 0.40×4", 10, 8, 6, 4, verdictEligible, otherWeights, 6.0},
		{"all scores 10: the highest overall", 10, 10, 10, 10, verdictEligible, defaultScoreWeights, 10},
		{"all scores 0: the lowest overall", 0, 0, 0, 0, verdictEligible, defaultScoreWeights, 0},

		// --- the location verdict ---
		{"unclear: no cap", 10, 8, 6, 4, verdictUnclear, defaultScoreWeights, 7.8},
		{"not eligible: 7.8 is capped at 3", 10, 8, 6, 4, verdictNotEligible, defaultScoreWeights, 3},
		{"not eligible: the deck's job B, 7.4 is capped at 3", 9, 9, 7, 1, verdictNotEligible, defaultScoreWeights, 3},
		{"not eligible: 1.7 is below the cap and stays", 2, 2, 2, 0, verdictNotEligible, defaultScoreWeights, 1.7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			result := scoreResultWithScores(tt.tech, tt.role, tt.seniority, tt.location)
			result.LocationVerdict = tt.verdict
			scorer := newFakeScorer()
			scorer.answerWith(1, result)
			cfg := defaultScoreConfig()
			cfg.Weights = tt.weights
			captureLog(t)

			runScoreStage(t, db, scorer, cfg, scoreNow)

			if got := getOnlyScore(t, db, id).Overall; math.Abs(got-tt.wantOverall) > 0.001 {
				t.Errorf("overall = %v, want %v", got, tt.wantOverall)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 6. The caps: per run and per day
// ---------------------------------------------------------------------------

func TestScore_CapPerRun(t *testing.T) {
	t.Run("5 jobs wait, cap 2: the two newest are called", func(t *testing.T) {
		db := newTestDB(t)
		ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 5, scoreJob{})
		scorer := newFakeScorer()
		cfg := oneWorkerConfig()
		cfg.MaxPerRun = 2
		logOutput := captureLog(t)
		before := getScoreStateRows(t, db, ids)

		runScoreStage(t, db, scorer, cfg, scoreNow)

		wantCallsInOrder(t, scorer, 5, 4)
		for i, id := range ids {
			want := before[i] // jobs 1 to 3: over the cap, untouched
			if i >= 3 {
				want = scoredRow(scoreNow)
			}
			wantScoreState(t, fmt.Sprintf("job %d", id), getScoreStateRow(t, db, id), want)
		}
		wantScoreSummary(t, logOutput, scoreSummary{checked: anyCount, scored: 2, waiting: 3,
			tokensIn: 2 * defaultInputTokens, tokensCached: 2 * defaultCachedTokens, tokensOut: 2 * defaultOutputTokens})
	})

	t.Run("a failed call uses the cap too", func(t *testing.T) {
		db := newTestDB(t)
		addScoreJobs(t, db, addScoreCompany(t, db), 1, 5, scoreJob{})
		scorer := newFakeScorer()
		for n := 1; n <= 5; n++ {
			scorer.failWith(n, errors.New("connection reset by test"))
		}
		cfg := defaultScoreConfig()
		cfg.MaxPerRun = 2
		captureLog(t)

		runScoreStage(t, db, scorer, cfg, scoreNow)

		if n := scorer.callCount(); n != 2 {
			t.Errorf("%d calls, want 2 (cap per run 2, every call fails)", n)
		}
	})

	t.Run("stuck and delisted jobs do not use the cap", func(t *testing.T) {
		db := newTestDB(t)
		company := addScoreCompany(t, db)
		addScoreJobs(t, db, company, 1, 3, scoreJob{})
		addScoreJob(t, db, company, 4, scoreJob{delisted: true})
		addScoreJob(t, db, company, 5, scoreJob{attempts: 3})
		scorer := newFakeScorer()
		cfg := oneWorkerConfig()
		cfg.MaxPerRun = 2
		captureLog(t)

		runScoreStage(t, db, scorer, cfg, scoreNow)

		wantCallsInOrder(t, scorer, 3, 2)
	})

	t.Run("cap 0: no call", func(t *testing.T) {
		db := newTestDB(t)
		addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
		scorer := newFakeScorer()
		cfg := defaultScoreConfig()
		cfg.MaxPerRun = 0
		captureLog(t)

		runScoreStage(t, db, scorer, cfg, scoreNow)

		if n := scorer.callCount(); n != 0 {
			t.Errorf("%d calls, want 0 (cap per run 0)", n)
		}
	})
}

// In every row 5 jobs wait. The cap per day counts the scores rows made
// today; rows of other days do not count.
func TestScore_CapPerDay(t *testing.T) {
	tests := []struct {
		name                 string
		madeToday            int // scores rows made 5 minutes before now
		madeTwoDaysAgo       int // scores rows made 48 hours before now
		maxPerRun, maxPerDay int
		wantCalls            int
	}{
		{"nothing made today: the cap per run decides", 0, 0, 2, 150, 2},
		{"nothing made today: the cap per day decides", 0, 0, 25, 3, 3},
		{"8 of 10 made today: 2 calls left", 8, 0, 25, 10, 2},
		{"10 of 10 made today: no call", 10, 0, 25, 10, 0},
		{"the cap per day was lowered below today's count: no call, not all", 8, 0, 25, 3, 0},
		{"rows of two days ago do not count", 0, 8, 25, 10, 5},
		{"only today's rows count: 8 today, 8 two days ago, cap 10", 8, 8, 25, 10, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			company := addScoreCompany(t, db)
			addScoreJobs(t, db, company, 1, 5, scoreJob{})
			addScoresMadeAt(t, db, company, 101, tt.madeToday, earlierToday)
			addScoresMadeAt(t, db, company, 201, tt.madeTwoDaysAgo, twoDaysAgo)
			scorer := newFakeScorer()
			cfg := defaultScoreConfig()
			cfg.MaxPerRun, cfg.MaxPerDay = tt.maxPerRun, tt.maxPerDay
			captureLog(t)

			runScoreStage(t, db, scorer, cfg, scoreNow)

			if n := scorer.callCount(); n != tt.wantCalls {
				t.Errorf("%d calls, want %d", n, tt.wantCalls)
			}
		})
	}
}

// The counting fake over three polls of one day: cap per run 2, cap per
// day 3, 5 jobs wait. The scores made by an earlier run count in the next.
func TestScore_CapPerDayHoldsOverSeveralRuns(t *testing.T) {
	db := newTestDB(t)
	addScoreJobs(t, db, addScoreCompany(t, db), 1, 5, scoreJob{})
	scorer := newFakeScorer()
	cfg := defaultScoreConfig()
	cfg.MaxPerRun, cfg.MaxPerDay = 2, 3
	captureLog(t)

	for _, run := range []struct {
		now            time.Time
		wantCallsSoFar int
	}{
		{scoreNow, 2},      // the cap per run
		{scoreLaterRun, 3}, // 3 − 2 made today = 1 call
		{scoreThirdRun, 3}, // 3 − 3 = no call
	} {
		runScoreStage(t, db, scorer, cfg, run.now)
		if n := scorer.callCount(); n != run.wantCallsSoFar {
			t.Errorf("after the run at %s: %d calls so far, want %d",
				run.now.Format("15:04"), n, run.wantCallsSoFar)
		}
	}
	if n := countScores(t, db); n != 3 {
		t.Errorf("%d scores rows after three runs, want 3 (the cap per day)", n)
	}
}

// The cap per day looks back 24 hours: a run 23 hours later still sees
// the calls, a run 25 hours later no longer does.
func TestScore_CapPerDayLooksBack24Hours(t *testing.T) {
	db := newTestDB(t)
	addScoreJobs(t, db, addScoreCompany(t, db), 1, 6, scoreJob{})
	scorer := newFakeScorer()
	cfg := defaultScoreConfig()
	cfg.MaxPerRun, cfg.MaxPerDay = 2, 2
	captureLog(t)

	for _, run := range []struct {
		after          time.Duration
		wantCallsSoFar int
	}{
		{0, 2},              // the cap per day
		{23 * time.Hour, 2}, // the 2 calls are still in the last 24 h: no call
		{25 * time.Hour, 4}, // they are not any more: 2 new calls
	} {
		runScoreStage(t, db, scorer, cfg, scoreNow.Add(run.after))
		if n := scorer.callCount(); n != run.wantCallsSoFar {
			t.Errorf("after the run %v later: %d calls so far, want %d", run.after, n, run.wantCallsSoFar)
		}
	}
}

// Failed calls count toward the cap per day too: an answer that fails a
// check was paid for. Three jobs fail every call; the cap per day is 4.
func TestScore_CapPerDayCountsFailedCalls(t *testing.T) {
	db := newTestDB(t)
	addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
	scorer := newFakeScorer()
	for n := 1; n <= 3; n++ {
		scorer.failWith(n, errors.New("fake scorer: the answer was cut off (a made-up job error)"))
	}
	cfg := defaultScoreConfig()
	cfg.MaxPerDay = 4
	captureLog(t)

	for _, run := range []struct {
		after          time.Duration
		wantCallsSoFar int
	}{
		{0, 3},                // 3 failed calls
		{10 * time.Minute, 4}, // 4 − 3 failed today = 1 call
		{20 * time.Minute, 4}, // 4 − 4 = no call
		{25 * time.Hour, 7},   // the failures are older than 24 h: 3 calls (the jobs with attempts left)
	} {
		runScoreStage(t, db, scorer, cfg, scoreNow.Add(run.after))
		if n := scorer.callCount(); n != run.wantCallsSoFar {
			t.Errorf("after the run %v later: %d calls so far, want %d", run.after, n, run.wantCallsSoFar)
		}
	}
}

// A call stays counted whatever happens to its job afterwards. In every
// case job 1 gets some calls, then 3 new jobs wait, and the cap per day
// has room for exactly 1 more call.
func TestScore_CapPerDayCountsEveryCall(t *testing.T) {
	cutOff := errors.New("fake scorer: the answer was cut off (a made-up job error)")
	tests := []struct {
		name      string
		job1Calls int
		callJob1  func(t *testing.T, db *sql.DB, scorer *fakeScorer, jobID int64, run func())
	}{
		{"failed twice, then scored", 3, func(_ *testing.T, _ *sql.DB, scorer *fakeScorer, _ int64, run func()) {
			scorer.failWith(1, cutOff)
			run()
			run()
			scorer.answerWith(1, goodScoreResult())
			run()
		}},
		{"failed, then its content changed", 1, func(t *testing.T, db *sql.DB, scorer *fakeScorer, jobID int64, run func()) {
			scorer.failWith(1, cutOff)
			run()
			setBackToNew(t, db, jobID)
		}},
		{"its content changed during the call", 1, func(t *testing.T, db *sql.DB, scorer *fakeScorer, jobID int64, run func()) {
			scorer.duringCall = func(context.Context, testScoreJob) { setBackToNew(t, db, jobID) }
			run()
			scorer.duringCall = nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			company := addScoreCompany(t, db)
			jobID := addScoreJob(t, db, company, 1, scoreJob{})
			scorer := newFakeScorer()
			cfg := defaultScoreConfig()
			cfg.MaxPerDay = tt.job1Calls + 1
			captureLog(t)
			now := scoreNow
			run := func() {
				runScoreStage(t, db, scorer, cfg, now)
				now = now.Add(time.Minute)
			}

			tt.callJob1(t, db, scorer, jobID, run)
			addScoreJobs(t, db, company, 2, 4, scoreJob{})
			run()

			if n := scorer.callCount(); n != tt.job1Calls+1 {
				t.Errorf("%d calls, want %d (%d for job 1, then 1 more)", n, tt.job1Calls+1, tt.job1Calls)
			}
		})
	}
}

// setBackToNew does to the job's row what the upsert does when the job's
// content changes. t.Error, not t.Fatal: a worker goroutine may call it.
func setBackToNew(t *testing.T, db *sql.DB, jobID int64) {
	t.Helper()
	if _, err := db.Exec(`UPDATE applications SET state = 'new', attempts = 0, error = NULL WHERE job_id = ?`, jobID); err != nil {
		t.Error(err)
	}
}

// ---------------------------------------------------------------------------
// 7. A systemic error stops the run
// ---------------------------------------------------------------------------

func TestScore_SystemicErrorStopsTheRun(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
	scorer := newFakeScorer()
	scorer.failSystemic(2) // job 3 is called first and works; job 2 hits the systemic error
	captureLog(t)
	before := getScoreStateRows(t, db, ids)

	err := callScoreStage(context.Background(), db, scorer, oneWorkerConfig(), scoreNow)

	t.Run("the stage returns it, so the poll fails", func(t *testing.T) {
		if !errors.Is(err, ErrScoreSystemic) {
			t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
		}
	})

	t.Run("no call starts after it", func(t *testing.T) {
		wantCallsInOrder(t, scorer, 3, 2)
		if n := scorer.callsAfterSystemic(); n != 0 {
			t.Errorf("%d calls started after the systemic error, want 0", n)
		}
	})

	t.Run("the job that hit it is unchanged", func(t *testing.T) {
		wantScoreState(t, "job 2", getScoreStateRow(t, db, ids[1]), before[1])
	})

	t.Run("the job after it is unchanged", func(t *testing.T) {
		wantScoreState(t, "job 1", getScoreStateRow(t, db, ids[0]), before[0])
	})

	t.Run("the job scored before it stays scored", func(t *testing.T) {
		wantScoreState(t, "job 3", getScoreStateRow(t, db, ids[2]), scoredRow(scoreNow))
		if n := countScores(t, db); n != 1 {
			t.Errorf("%d scores rows, want 1 (job 3 only)", n)
		}
	})

	t.Run("the next run, with the cause fixed, scores the two jobs", func(t *testing.T) {
		scorer.answerWith(2, goodScoreResult())
		runScoreStage(t, db, scorer, oneWorkerConfig(), scoreLaterRun)
		for _, id := range ids[:2] {
			wantScoreState(t, fmt.Sprintf("job %d", id), getScoreStateRow(t, db, id), scoredRow(scoreLaterRun))
		}
	})
}

// Two workers. The call for job 6 gets the systemic error while the call
// for job 5 is still running (the test holds it for 150 ms, or until its
// context ends). After the error no worker may start a call.
//
// Job 5 itself: #28 does not say whether its call is cut off or may finish.
// So it is either scored, or exactly as before. It never gets attempts + 1:
// the stop is not its fault.
func TestScore_SystemicErrorStopsEveryWorker(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 6, scoreJob{})
	scorer := newFakeScorer()
	scorer.failSystemic(6)
	otherCallStarted := make(chan struct{})
	var closeOnce sync.Once
	scorer.duringCall = func(ctx context.Context, job testScoreJob) {
		if job.Title == scoreTitleOf(6) {
			// Wait until the other worker's call is running, then fail.
			select {
			case <-otherCallStarted:
			case <-time.After(time.Second):
			}
			return
		}
		closeOnce.Do(func() { close(otherCallStarted) })
		// Stay in the call while the systemic error comes back.
		select {
		case <-ctx.Done():
		case <-time.After(150 * time.Millisecond):
		}
	}
	captureLog(t)
	before := getScoreStateRows(t, db, ids)

	runScoreStageMayFail(t, context.Background(), db, scorer, defaultScoreConfig(), scoreNow)

	if n := scorer.callsAfterSystemic(); n != 0 {
		t.Errorf("%d calls started after the systemic error, want 0", n)
	}
	for _, title := range scorer.titlesCalled() {
		if title != scoreTitleOf(6) && title != scoreTitleOf(5) {
			t.Errorf("call for %q, want calls for jobs 6 and 5 only", title)
		}
	}
	for i, id := range ids {
		got := getScoreStateRow(t, db, id)
		if id == 5 && got == scoredRow(scoreNow) {
			continue // its call was allowed to finish
		}
		wantScoreState(t, fmt.Sprintf("job %d", id), got, before[i])
	}
}

// A cancelled run (cron kill, Ctrl-C) says nothing about the jobs: no job
// gets attempts + 1, and no call starts after the cancel. Not in #28's
// list; it is the rule of the detail stage, and of the lesson deck (step 10).
func TestScore_CancelledRunBlamesNoJob(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	scorer := newFakeScorer()
	ctx, cancel := context.WithCancel(context.Background())
	scorer.duringCall = func(context.Context, testScoreJob) { cancel() } // cancelled while the first call is out
	captureLog(t)
	before := getScoreStateRows(t, db, ids)

	runScoreStageMayFail(t, ctx, db, scorer, oneWorkerConfig(), scoreNow)

	if n := scorer.callCount(); n != 1 {
		t.Errorf("%d calls, want 1 (no call after the cancel)", n)
	}
	for i, id := range ids {
		wantScoreState(t, fmt.Sprintf("job %d", id), getScoreStateRow(t, db, id), before[i])
	}
}

// A failed write stops the run like a systemic error: no call starts after
// it. One worker, newest first; saving job 4 fails. The call for job 3 may
// already run by then (the worker starts it while the writer saves), but
// jobs 2 and 1 get none. Not in #28's list: it guards the money.
func TestScore_DatabaseErrorStopsTheRun(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 4, scoreJob{})
	if _, err := db.Exec(`
		CREATE TRIGGER refuse_score BEFORE INSERT ON scores
		BEGIN SELECT RAISE(ABORT, 'test: insert refused'); END`); err != nil {
		t.Fatal(err)
	}
	scorer := newFakeScorer()
	captureLog(t)
	before := getScoreStateRows(t, db, ids)

	runScoreStageMayFail(t, context.Background(), db, scorer, oneWorkerConfig(), scoreNow)

	for _, title := range scorer.titlesCalled() {
		if title != scoreTitleOf(4) && title != scoreTitleOf(3) {
			t.Errorf("call for %q after the failed write, want calls for jobs 4 and 3 only", title)
		}
	}
	for i, id := range ids {
		wantScoreState(t, fmt.Sprintf("job %d", id), getScoreStateRow(t, db, id), before[i])
	}
}

// An answer that came back is saved even when a systemic error reached the
// writer first: it is paid for, and the next run would pay for it again.
// Which outcome reaches the writer first is up to the goroutines, so this
// test feeds writeOutcomes directly.
func TestWriteOutcomes_SavesAnswersThatCameBackAfterASystemicError(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	before := getScoreStateRows(t, db, ids)
	outcomes := make(chan scoreOutcome, 2)
	outcomes <- scoreOutcome{job: detailedJob{ID: ids[1]}, err: fmt.Errorf("%w: test: 429", ErrScoreSystemic)}
	outcomes <- scoreOutcome{job: detailedJob{ID: ids[0]}, checked: checkedGoodAnswer(t)}
	close(outcomes)
	isStopped := false

	counts, err := writeOutcomes(context.Background(), db, outcomes, func() { isStopped = true }, scoreNowText)

	if !errors.Is(err, ErrScoreSystemic) {
		t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
	}
	if !isStopped {
		t.Error("stop was not called")
	}
	wantScoreState(t, "job 2 (systemic error)", getScoreStateRow(t, db, ids[1]), before[1])
	wantScoreState(t, "job 1 (its answer came back)", getScoreStateRow(t, db, ids[0]), scoredRow(scoreNow))
	if counts.scored != 1 {
		t.Errorf("counts.scored = %d, want 1", counts.scored)
	}
}

// After a database error the writer saves nothing more: the database may
// be broken. Only job 2's insert is refused; job 1's answer comes after.
func TestWriteOutcomes_SavesNothingAfterADatabaseError(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	if _, err := db.Exec(fmt.Sprintf(`
		CREATE TRIGGER refuse_score BEFORE INSERT ON scores WHEN NEW.job_id = %d
		BEGIN SELECT RAISE(ABORT, 'test: insert refused'); END`, ids[1])); err != nil {
		t.Fatal(err)
	}
	before := getScoreStateRows(t, db, ids)
	outcomes := make(chan scoreOutcome, 2)
	outcomes <- scoreOutcome{job: detailedJob{ID: ids[1]}, checked: checkedGoodAnswer(t)}
	outcomes <- scoreOutcome{job: detailedJob{ID: ids[0]}, checked: checkedGoodAnswer(t)}
	close(outcomes)

	_, err := writeOutcomes(context.Background(), db, outcomes, func() {}, scoreNowText)

	if err == nil {
		t.Error("err = nil, want the database error")
	}
	for i, id := range ids {
		wantScoreState(t, fmt.Sprintf("job %d", i+1), getScoreStateRow(t, db, id), before[i])
	}
}

// checkedGoodAnswer is goodScoreResult as checkAnswer returns it.
func checkedGoodAnswer(t *testing.T) checkedAnswer {
	t.Helper()
	answer := ScoreAnswer{Text: answerJSON(goodScoreResult()), Model: testScoreModel, PromptVersion: testScorePromptVersion}
	checked, err := checkAnswer(answer, scoreJobText, DefaultScoreWeights)
	if err != nil {
		t.Fatalf("test setup: checkAnswer: %v", err)
	}
	return checked
}

// A call cut off by the stop (another job's systemic error, or a cancelled
// run) is not its job's fault: the writer saves nothing and counts nothing.
// Whether such an outcome reaches the writer before the systemic one is up
// to the goroutines, so this test calls saveOutcome directly.
func TestSaveOutcome_CutOffCallBlamesNoJob(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	before := getScoreStateRow(t, db, id)
	var counts scoreCounts
	outcome := scoreOutcome{job: detailedJob{ID: id}, err: context.Canceled, cutOff: true}

	if err := saveOutcome(context.Background(), db, outcome, &counts, scoreNowText); err != nil {
		t.Errorf("err = %v, want nil: a cut-off call does not stop the run by itself", err)
	}
	wantScoreState(t, "job with a cut-off call", getScoreStateRow(t, db, id), before)
	if counts != (scoreCounts{}) {
		t.Errorf("counts = %+v, want all 0", counts)
	}
}

// ---------------------------------------------------------------------------
// 8. Which jobs are scored, and what the scorer is given
// ---------------------------------------------------------------------------

func TestScore_SkipsOtherJobs(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	ids := map[string]int64{
		"new":                   addScoreJob(t, db, company, 1, scoreJob{state: "new"}),
		"kept":                  addScoreJob(t, db, company, 2, scoreJob{state: "kept"}),
		"filtered_out":          addScoreJob(t, db, company, 3, scoreJob{state: "filtered_out"}),
		"scored":                addScoreJob(t, db, company, 4, scoreJob{state: "scored"}),
		"detailed but delisted": addScoreJob(t, db, company, 5, scoreJob{delisted: true}),
	}
	before := map[string]scoreStateRow{}
	for name, id := range ids {
		before[name] = getScoreStateRow(t, db, id)
	}
	scorer := newFakeScorer()
	captureLog(t)

	runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)

	if n := scorer.callCount(); n != 0 {
		t.Errorf("%d calls, want 0 (no job is detailed and listed): %q", n, scorer.titlesCalled())
	}
	for name, id := range ids {
		wantScoreState(t, name, getScoreStateRow(t, db, id), before[name])
	}
	if n := countScores(t, db); n != 0 {
		t.Errorf("%d scores rows, want 0", n)
	}
}

func TestScore_HiddenJobIsScoredLikeAnyOther(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{hidden: true})
	scorer := newFakeScorer()
	captureLog(t)

	runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)

	wantScoreState(t, "hidden job", getScoreStateRow(t, db, id), scoredRow(scoreNow))
	getOnlyScore(t, db, id)
}

// Highest rank first, and the newest only among equal ranks (#40; this was
// TestScore_NewestFirst). The other order rules are in rank_test.go.
func TestScore_BestRankThenNewest(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addRankJob(t, db, company, 1, rank2Title(1), nil, scoreJob{})
	addRankJob(t, db, company, 2, rank0Title(2), nil, scoreJob{})
	addRankJob(t, db, company, 3, rank1Title(3), nil, scoreJob{})
	addRankJob(t, db, company, 4, rank0Title(4), nil, scoreJob{})
	scorer := newFakeScorer()
	logOutput := captureLog(t)

	runRankedStage(t, db, scorer, testBoostWords, 25, scoreNow)

	wantTitlesCalled(t, scorer, rank2Title(1), rank1Title(3), rank0Title(4), rank0Title(2))
	if lines := boostLogLines(logOutput); len(lines) != 0 {
		t.Errorf("with boost words, log lines about them = %q, want none", lines)
	}
}

// The scorer is given everything the model reads (#28, part B: company,
// title, location, employment type, hidden flag, job text). A NULL
// location or employment type is missing data: "", never an error.
func TestScore_ScorerIsGivenWhatTheModelReads(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoreJob(t, db, company, 1, scoreJob{missingFields: true})
	addScoreJob(t, db, company, 2, scoreJob{hidden: true, text: str("We run GPU clusters. Other text.")})
	scorer := newFakeScorer()
	captureLog(t)

	runScoreStage(t, db, scorer, oneWorkerConfig(), scoreNow)

	calls := scorer.requests()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	wantJobs := []testScoreJob{ // job 2 is the newer one: called first
		{Company: scoreCompanyName, Title: scoreTitleOf(2), Location: scoreJobLocation,
			EmploymentType: scoreJobEmploymentType, Hidden: true, Text: "We run GPU clusters. Other text."},
		{Company: scoreCompanyName, Title: scoreTitleOf(1), Text: scoreJobText},
	}
	for i, want := range wantJobs {
		if got := calls[i].job; got != want {
			t.Errorf("call %d: the scorer was given\n got  %+v\n want %+v", i+1, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// 9. Every call has its own deadline
// ---------------------------------------------------------------------------

// The call for job 2 hangs until its context ends. That is an error for
// job 2 only: the run's own context is alive, so the stage goes on, and
// the call for job 1 starts with a full deadline of its own.
func TestScore_EachCallHasItsOwnDeadline(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	next := addScoreJob(t, db, company, 1, scoreJob{})
	slow := addScoreJob(t, db, company, 2, scoreJob{})
	scorer := newFakeScorer()
	scorer.waitForDeadline(2)
	cfg := oneWorkerConfig()
	cfg.RequestTimeout = 100 * time.Millisecond
	captureLog(t)

	runScoreStage(t, db, scorer, cfg, scoreNow)

	calls := scorer.requests()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2 (the stage must go on after a timeout)", len(calls))
	}
	for i, call := range calls {
		if call.timeLeft <= 0 || call.timeLeft > cfg.RequestTimeout {
			t.Errorf("call %d: time left on its context = %v, want between 0 and %v (is the timeout passed on?)",
				i+1, call.timeLeft, cfg.RequestTimeout)
		}
	}
	if left := calls[1].timeLeft; left < cfg.RequestTimeout/2 {
		t.Errorf("second call: time left = %v, want nearly %v: a deadline of its own, not what the first call left over",
			left, cfg.RequestTimeout)
	}
	if got := getScoreStateRow(t, db, slow); got.State != "detailed" || got.Attempts != 1 || !got.Error.Valid {
		t.Errorf("timed-out job: state %q attempts %d error %v, want detailed, 1, an error text", got.State, got.Attempts, got.Error)
	}
	wantScoreState(t, "next job", getScoreStateRow(t, db, next), scoredRow(scoreNow))
}

// ---------------------------------------------------------------------------
// 10. Workers, and who writes
// ---------------------------------------------------------------------------

func TestScore_Workers(t *testing.T) {
	t.Run("two workers: two calls run at the same time", func(t *testing.T) {
		db := newTestDB(t)
		ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
		scorer := newFakeScorer()
		scorer.duringCall = func(context.Context, testScoreJob) {
			scorer.waitUntilRunning(2, 500*time.Millisecond) // hold the call until the other one is in
		}
		captureLog(t)

		runScoreStage(t, db, scorer, defaultScoreConfig(), scoreNow)

		if got := scorer.mostRunningAtOnce(); got != 2 {
			t.Errorf("most calls running at the same time = %d, want 2 (score.workers)", got)
		}
		for _, id := range ids {
			wantScoreState(t, fmt.Sprintf("job %d", id), getScoreStateRow(t, db, id), scoredRow(scoreNow))
		}
	})

	for _, workers := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d workers: never more calls at the same time", workers), func(t *testing.T) {
			db := newTestDB(t)
			addScoreJobs(t, db, addScoreCompany(t, db), 1, 8, scoreJob{})
			scorer := newFakeScorer()
			scorer.duringCall = func(context.Context, testScoreJob) { time.Sleep(5 * time.Millisecond) }
			cfg := defaultScoreConfig()
			cfg.Workers = workers
			captureLog(t)

			runScoreStage(t, db, scorer, cfg, scoreNow)

			if n := scorer.callCount(); n != 8 {
				t.Errorf("%d calls, want 8", n)
			}
			if got := scorer.mostRunningAtOnce(); got > workers {
				t.Errorf("most calls running at the same time = %d, want at most %d", got, workers)
			}
		})
	}
}

// For go test -race: 4 workers, 12 jobs, and every kind of answer. The
// race detector reports a counter or a list that several goroutines use
// without a lock; with one goroutine that writes and counts there is none.
// Without -race the test still checks that no answer is lost or counted twice.
//
//	jobs 3, 6, 9, 12   the call fails           → failed
//	jobs 1, 4, 7, 10   one invented quote each  → scored, quote removed
//	the other 4 jobs   a good answer            → scored
func TestScore_ManyWorkersCountsAddUp(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 12, scoreJob{})
	scorer := newFakeScorer()
	withInventedQuote := goodScoreResult()
	withInventedQuote.Categories.TechFit.Evidence = []string{quoteTech, quoteInvented}
	for n := 1; n <= 12; n++ {
		switch n % 3 {
		case 0:
			scorer.failWith(n, errors.New("connection reset by test"))
		case 1:
			scorer.answerWith(n, withInventedQuote)
		}
	}
	scorer.duringCall = func(context.Context, testScoreJob) { time.Sleep(time.Millisecond) } // let the calls overlap
	cfg := defaultScoreConfig()
	cfg.Workers = 4
	logOutput := captureLog(t)

	runScoreStage(t, db, scorer, cfg, scoreNow)

	if n := scorer.callCount(); n != 12 {
		t.Errorf("%d calls, want 12: one per job", n)
	}
	for _, id := range ids {
		got := getScoreStateRow(t, db, id)
		scores := len(getStoredScores(t, db, id))
		if id%3 == 0 {
			if got.State != "detailed" || got.Attempts != 1 || scores != 0 {
				t.Errorf("job %d (failed call): state %q, attempts %d, %d scores rows, want detailed, 1, 0", id, got.State, got.Attempts, scores)
			}
			continue
		}
		if got != scoredRow(scoreNow) || scores != 1 {
			t.Errorf("job %d: row %+v, %d scores rows, want scored and 1", id, got, scores)
		}
	}
	// No job waits and none is stuck, so "checked" is 12 however it is counted.
	wantScoreSummary(t, logOutput, scoreSummary{checked: 12, scored: 8, failed: 4, quotesRemoved: 4,
		tokensIn: 8 * defaultInputTokens, tokensCached: 8 * defaultCachedTokens, tokensOut: 8 * defaultOutputTokens})
}

// Inside the call, the test writes to the same DB. If the stage held a
// write transaction open across the call, this write would wait for
// busy_timeout (5 s in store.Open) and fail. The write gives up after 1 s,
// so the test fails fast. (Same check as for the detail stage.)
func TestScore_NoOpenTransactionDuringCall(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoreJob(t, db, company, 1, scoreJob{})
	scorer := newFakeScorer()
	var writeErr error
	scorer.duringCall = func(context.Context, testScoreJob) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, writeErr = db.ExecContext(ctx, `UPDATE companies SET name = name WHERE id = ?`, company)
	}
	captureLog(t)

	runScoreStage(t, db, scorer, oneWorkerConfig(), scoreNow)

	if n := scorer.callCount(); n != 1 {
		t.Fatalf("%d calls, want 1 (the check needs a call to run in)", n)
	}
	if writeErr != nil {
		t.Errorf("a write during the call failed: %v\nwant it to succeed: the stage must not hold a write transaction across a call", writeErr)
	}
}

// ---------------------------------------------------------------------------
// 11. The summary log line
// ---------------------------------------------------------------------------

// Jobs, newest first, with cap per run 3 and one worker:
//
//	job 8  good answer with one invented quote  → scored (call 1), quote removed
//	job 7  good answer                          → scored (call 2)
//	job 6  attempts = 3                         → stuck, no call, uses no cap
//	job 5  the call fails                       → failed (call 3)
//	job 4  the cap is used up                   → waiting
//	job 3  the cap is used up                   → waiting
//	job 2  detailed but delisted                → not counted
//	job 1  state 'kept'                         → not counted
//
// scored = 2, failed = 1, waiting = 2, stuck = 1, quotes_removed = 1.
// The tokens are those of the two scored answers. "checked" is 3 if it
// counts the jobs loaded for a call, 6 if it counts every listed
// 'detailed' job: #28 does not say, so both pass.
func TestScore_SummaryLogLine(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoreJob(t, db, company, 1, scoreJob{state: "kept"})
	addScoreJob(t, db, company, 2, scoreJob{delisted: true})
	addScoreJobs(t, db, company, 3, 5, scoreJob{})
	addScoreJob(t, db, company, 6, scoreJob{attempts: 3})
	addScoreJobs(t, db, company, 7, 8, scoreJob{})
	scorer := newFakeScorer()
	withInventedQuote := goodScoreResult()
	withInventedQuote.Categories.RoleFit.Evidence = []string{quoteRole, quoteInvented}
	scorer.answerWithTokens(8, withInventedQuote, 5000, 2000, 1000)
	scorer.answerWithTokens(7, goodScoreResult(), 4000, 2500, 900)
	scorer.failWith(5, errors.New("connection reset by test"))
	cfg := oneWorkerConfig()
	cfg.MaxPerRun = 3
	logOutput := captureLog(t)

	runScoreStage(t, db, scorer, cfg, scoreNow)

	wantCallsInOrder(t, scorer, 8, 7, 5)
	wantScoreSummary(t, logOutput, scoreSummary{checked: anyCount, scored: 2, failed: 1, waiting: 2, stuck: 1,
		quotesRemoved: 1, tokensIn: 9000, tokensCached: 4500, tokensOut: 1900})
	if checked := readScoreSummary(t, logOutput).checked; checked != 3 && checked != 6 {
		t.Errorf("checked = %d, want 3 (the jobs loaded for a call) or 6 (every listed 'detailed' job)", checked)
	}
}

// ---------------------------------------------------------------------------
// 12. No scorer (until part B): one log line, nothing else
// ---------------------------------------------------------------------------

func TestScore_NoScorerLogsOneLineAndDoesNothing(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	logOutput := captureLog(t)
	before := getScoreStateRow(t, db, id)

	err := callScoreStage(context.Background(), db, nil, defaultScoreConfig(), scoreNow)

	if err != nil {
		t.Fatalf("scoring stage without a scorer: err = %v, want nil", err)
	}
	wantScoreState(t, "waiting job", getScoreStateRow(t, db, id), before)
	if n := countScores(t, db); n != 0 {
		t.Errorf("%d scores rows, want 0", n)
	}
	lines := strings.Split(strings.TrimSpace(logOutput.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "match: score") {
		t.Errorf("log = %q, want one line that starts with \"match: score\" and says there is no scorer", lines)
	}
}

// ---------------------------------------------------------------------------
// 13. prompt_version (part B): "score-v1-" + first 8 hex digits of the
//     profile's SHA-256, so editing the profile changes it
// ---------------------------------------------------------------------------

func TestPromptVersion(t *testing.T) {
	profile := "GPU engineer, 5 years of CUDA, wants remote work in the EU." // made up

	t.Run("prefix plus first 8 hex digits of SHA-256", func(t *testing.T) {
		// "abc" is the standard SHA-256 test text: its hash starts with ba7816bf.
		if got := promptVersion("abc"); got != "score-v1-ba7816bf" {
			t.Errorf(`promptVersion("abc") = %q, want "score-v1-ba7816bf"`, got)
		}
	})

	t.Run("one changed letter gives a new version", func(t *testing.T) {
		edited := "GPU engineer, 6 years of CUDA, wants remote work in the EU." // 5 → 6
		if promptVersion(edited) == promptVersion(profile) {
			t.Errorf("edited profile kept the version %q", promptVersion(profile))
		}
	})
}

// ---------------------------------------------------------------------------
// 14. Part B, recorded answer: an answer in the API's shape becomes the four
//     scores and the token counts (testdata/score_answer.json, made up)
// ---------------------------------------------------------------------------

func TestSendMessage_RecordedAnswerBecomesScoresAndTokens(t *testing.T) {
	answer, err := os.ReadFile("testdata/score_answer.json")
	if err != nil {
		t.Fatal(err)
	}
	newFakeAnthropicAPI(t, http.StatusOK, answer)
	client := newAnthropicClient(newAnthropicConfig(0, "", ""), "CUDA engineer, wants remote work in the EU.") // made up

	message, err := client.sendMessage(context.Background(), "Inference Engineer at Example GPU Cloud") // made up
	if err != nil {
		t.Fatalf("sendMessage: %v", err)
	}

	score, err := parseJobScore(message)
	if err != nil {
		t.Fatalf("parseJobScore: %v", err)
	}
	salaryText := "EUR 80,000 - 100,000"
	wantScore := JobScore{
		Categories: ScoreCategories{
			TechFit: CriterionScore{Score: 9, Reason: "Core overlap: CUDA kernels in C++.",
				Evidence: []string{"Write and tune CUDA kernels for LLM inference", "3+ years of C++ and CUDA"}},
			RoleFit: CriterionScore{Score: 8, Reason: "Hands-on engineering, no management.",
				Evidence: []string{"Own the inference stack end to end"}},
			SeniorityFit: CriterionScore{Score: 7, Reason: "Mid to senior level.",
				Evidence: []string{"3+ years of C++ and CUDA"}},
			LocationFit: CriterionScore{Score: 10, Reason: "Remote inside the EU.",
				Evidence: []string{"Remote within the EU"}},
		},
		RedFlags:        []RedFlag{{Flag: "on-call", Evidence: "Join the on-call rotation"}},
		LocationVerdict: "eligible",
		EmploymentType:  "full_time",
		Salary:          Salary{Text: &salaryText, Source: "job_text"},
		Summary:         "CUDA inference engineer, remote in the EU: strong match, but on-call.",
	}
	// reflect.DeepEqual compares what slices and pointers hold; == cannot.
	if !reflect.DeepEqual(score, wantScore) {
		t.Errorf("score =\n  %+v\nwant\n  %+v", score, wantScore)
	}

	usage := getTokenUsage(message)
	wantUsage := TokenUsage{InputTokens: 729, CacheReadInputTokens: 1113, CacheCreationInputTokens: 0, TotalInputTokens: 1842, OutputTokens: 543}
	if usage != wantUsage {
		t.Errorf("usage = %+v, want %+v", usage, wantUsage)
	}
}

// ---------------------------------------------------------------------------
// 15. Part B, bad answers: a refusal, a cut-off answer, a score outside 0–10,
//     a missing score or text that is not JSON is an error for this job,
//     never a systemic one
// ---------------------------------------------------------------------------

func TestParseJobScore_BadAnswerIsAnErrorForThisJob(t *testing.T) {
	tests := []struct {
		name    string
		body    []byte // the API's answer
		wantErr bool
	}{
		// --- errors for this job ---
		{name: "refusal", body: fakeAnswerBody(t, "refusal"), wantErr: true},
		{name: "cut off at max_tokens", body: fakeAnswerBody(t, "max_tokens", textBlock(`{"categories":{"tech_fit":{"sco`)), wantErr: true},
		{name: "tech_fit score 11", wantErr: true,
			body: fakeAnswerBody(t, "end_turn", textBlock(answerTextWith(t, func(s *JobScore) { s.Categories.TechFit.Score = 11 })))},
		{name: "location_fit score -1", wantErr: true,
			body: fakeAnswerBody(t, "end_turn", textBlock(answerTextWith(t, func(s *JobScore) { s.Categories.LocationFit.Score = -1 })))},
		{name: "text that is not JSON", body: fakeAnswerBody(t, "end_turn", textBlock("Score: 8 out of 10")), wantErr: true},
		{name: "an empty object: no score at all", body: fakeAnswerBody(t, "end_turn", textBlock("{}")), wantErr: true},
		{name: "role_fit without a score", wantErr: true,
			body: fakeAnswerBody(t, "end_turn", textBlock(changedAnswerJSON(t, func(answer map[string]any) {
				delete(categoriesOf(answer)["role_fit"].(map[string]any), "score")
			})))},
		{name: "no text block", body: fakeAnswerBody(t, "end_turn"), wantErr: true},
		{name: "unknown stop reason", body: fakeAnswerBody(t, "pause_turn", textBlock(answerTextWith(t, func(*JobScore) {}))), wantErr: true},

		// --- the edges of the range are fine ---
		{name: "scores 0 and 10", wantErr: false,
			body: fakeAnswerBody(t, "end_turn", textBlock(answerTextWith(t, func(s *JobScore) {
				s.Categories.TechFit.Score = 0
				s.Categories.LocationFit.Score = 10
			})))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newFakeAnthropicAPI(t, http.StatusOK, tt.body)
			client := newAnthropicClient(newAnthropicConfig(0, "", ""), "CUDA engineer.") // made up
			message, err := client.sendMessage(context.Background(), "made-up job text")
			if err != nil {
				t.Fatalf("sendMessage: %v (the answer came with status 200)", err)
			}

			_, err = parseJobScore(message)
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Fatalf("parseJobScore: err = %v, want an error: %v", err, tt.wantErr)
			}
			if errors.Is(err, ErrScoreSystemic) {
				t.Errorf("err = %v is systemic; a bad answer is an error for this job only", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 16. Part B, error piles: 400, 401, 404, 429 and 529 would hit every job,
//     so they stop the run (ErrScoreSystemic); another HTTP error is an
//     error for this job. Both keep the API's error and its status.
// ---------------------------------------------------------------------------

func TestSendMessage_HTTPErrorGoesOnTheRightPile(t *testing.T) {
	tests := []struct {
		name         string
		status       int
		wantSystemic bool
	}{
		// --- every job would fail the same way: stop the run ---
		{name: "400 wrong request", status: http.StatusBadRequest, wantSystemic: true},
		{name: "401 wrong key", status: http.StatusUnauthorized, wantSystemic: true},
		{name: "404 wrong model name", status: http.StatusNotFound, wantSystemic: true},
		{name: "429 rate limit", status: http.StatusTooManyRequests, wantSystemic: true},
		{name: "529 API overloaded", status: 529, wantSystemic: true},

		// --- this job only ---
		{name: "500 server error", status: http.StatusInternalServerError, wantSystemic: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newFakeAnthropicAPI(t, tt.status, []byte(`{"type":"error","error":{"type":"made_up_error","message":"made up"}}`))
			client := newAnthropicClient(newAnthropicConfig(0, "", ""), "CUDA engineer.") // made up

			_, err := client.sendMessage(context.Background(), "made-up job text")
			if err == nil {
				t.Fatal("err = nil, want an error")
			}
			if got := errors.Is(err, ErrScoreSystemic); got != tt.wantSystemic {
				t.Errorf("errors.Is(err, ErrScoreSystemic) = %v, want %v; err = %v", got, tt.wantSystemic, err)
			}
			var apiErr *anthropic.Error
			if !errors.As(err, &apiErr) || apiErr.StatusCode != tt.status {
				t.Errorf("err does not keep the API error with status %d: %v", tt.status, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 17. Part B, profile file: a missing or empty profile is an error at start,
//     not 25 failed jobs; the text comes back without the spaces around it
// ---------------------------------------------------------------------------

func TestReadScoreProfile(t *testing.T) {
	tests := []struct {
		name    string
		content string
		noFile  bool // true: the profile file doesn't exist

		want    string
		wantErr bool
	}{
		{name: "missing file stops the start", noFile: true, wantErr: true},
		{name: "empty file stops the start", content: "", wantErr: true},
		{name: "only spaces and line breaks stop the start", content: " \n\t\n", wantErr: true},
		{name: "text comes back trimmed", content: "\n  CUDA engineer, remote in the EU.\n\n", want: "CUDA engineer, remote in the EU."}, // made up
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "score-profile.md")
			if !tt.noFile {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			profile, err := readScoreProfile(path)
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Fatalf("readScoreProfile: err = %v, want an error: %v", err, tt.wantErr)
			}
			if profile != tt.want {
				t.Errorf("profile = %q, want %q", profile, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 18. Part B, the request: prompt and profile go in the system prompt with
//     the cache mark, the job text is the only user message, and the answer
//     must follow scoreSchema. Without the mark or with the job in the
//     system prompt, every call pays the full prompt again.
// ---------------------------------------------------------------------------

func TestSendMessage_RequestCachesPromptAndAsksForSchema(t *testing.T) {
	answer := fakeAnswerBody(t, "end_turn", textBlock(answerTextWith(t, func(*JobScore) {})))
	fake := newFakeAnthropicAPI(t, http.StatusOK, answer)
	profile := "CUDA engineer, wants remote work in the EU." // made up
	jobText := "Inference Engineer at Example GPU Cloud"     // made up
	config := newAnthropicConfig(0, "", "")
	client := newAnthropicClient(config, profile)

	if _, err := client.sendMessage(context.Background(), jobText); err != nil {
		t.Fatalf("sendMessage: %v", err)
	}

	var request struct {
		Model     string `json:"model"`
		MaxTokens int64  `json:"max_tokens"`
		System    []struct {
			Text         string `json:"text"`
			CacheControl struct {
				Type string `json:"type"`
			} `json:"cache_control"`
		} `json:"system"`
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
		OutputConfig struct {
			Effort string `json:"effort"`
			Format struct {
				Type   string `json:"type"`
				Schema any    `json:"schema"`
			} `json:"format"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal(fake.lastRequest, &request); err != nil {
		t.Fatalf("request is not JSON: %v\n%s", err, fake.lastRequest)
	}

	// --- system prompt: scorePrompt, then the profile, with the cache mark ---
	if len(request.System) != 1 {
		t.Fatalf("system has %d blocks, want 1", len(request.System))
	}
	system := request.System[0]
	if !strings.HasPrefix(system.Text, scorePrompt) || !strings.HasSuffix(system.Text, profile) {
		t.Errorf("system text = %q..., want scorePrompt, then the profile", system.Text[:min(80, len(system.Text))])
	}
	if system.CacheControl.Type != "ephemeral" {
		t.Errorf("system cache_control.type = %q, want %q", system.CacheControl.Type, "ephemeral")
	}
	if strings.Contains(system.Text, jobText) {
		t.Errorf("job text is in the system prompt; it must be only in the user message")
	}

	// --- messages: one user message, the job text ---
	if len(request.Messages) != 1 || len(request.Messages[0].Content) != 1 {
		t.Fatalf("messages = %+v, want one user message with one block", request.Messages)
	}
	message := request.Messages[0]
	if message.Role != "user" || message.Content[0].Text != jobText {
		t.Errorf("message = %+v, want role user and text %q", message, jobText)
	}

	// --- settings: model, max_tokens, effort and scoreSchema ---
	if request.Model != config.model || request.MaxTokens != config.maxTokens {
		t.Errorf("model, max_tokens = %q, %d, want %q, %d", request.Model, request.MaxTokens, config.model, config.maxTokens)
	}
	if request.OutputConfig.Effort != string(config.effort) {
		t.Errorf("effort = %q, want %q", request.OutputConfig.Effort, config.effort)
	}
	if request.OutputConfig.Format.Type != "json_schema" {
		t.Errorf("format.type = %q, want %q", request.OutputConfig.Format.Type, "json_schema")
	}
	// scoreSchema through JSON and back, so both sides hold the same Go types.
	schemaJSON, err := json.Marshal(scoreSchema)
	if err != nil {
		t.Fatal(err)
	}
	var wantSchema any
	if err := json.Unmarshal(schemaJSON, &wantSchema); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request.OutputConfig.Format.Schema, wantSchema) {
		t.Errorf("format.schema =\n  %v\nwant scoreSchema\n  %v", request.OutputConfig.Format.Schema, wantSchema)
	}
}

// ---------------------------------------------------------------------------
// 19. Part A, step 3: a quote is kept only if its words stand in the job
//     text; white space does not count, letters and case do
// ---------------------------------------------------------------------------

func TestKeepFoundQuotes(t *testing.T) {
	tests := []struct {
		name        string
		quotes      []string
		wantKept    []string
		wantRemoved int
	}{
		// --- kept ---
		{"a quote inside one line", []string{quoteTech}, []string{quoteTech}, 0},
		{"a line break in the text where the quote has a space",
			[]string{quoteAcrossLineBreak}, []string{quoteAcrossLineBreak}, 0},
		{"extra spaces and a tab in the quote",
			[]string{"large  GPU\tclusters "}, []string{"large  GPU\tclusters "}, 0},
		{"a short quote is still a quote", []string{"5+ years"}, []string{"5+ years"}, 0},

		// --- removed and counted ---
		{"an invented quote", []string{quoteInvented}, []string{}, 1},
		{"one honest, two invented", []string{quoteInvented, quoteRole, quoteInventedOther}, []string{quoteRole}, 2},
		{"the same words in another case", []string{"LARGE GPU CLUSTERS"}, []string{}, 1},
		{"an empty quote", []string{""}, []string{}, 1},
		{"a quote of only white space", []string{" \n "}, []string{}, 1},

		// --- nothing to check ---
		{"no quotes", nil, []string{}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kept, removed := keepFoundQuotes(tt.quotes, scoreJobText)

			// reflect.DeepEqual tells nil from an empty list: stored as "[]", never "null".
			if !reflect.DeepEqual(kept, tt.wantKept) || removed != tt.wantRemoved {
				t.Errorf("kept %#v, removed %d; want %#v, %d", kept, removed, tt.wantKept, tt.wantRemoved)
			}
		})
	}
}

// fakeAnthropicAPI is what newFakeAnthropicAPI started.
type fakeAnthropicAPI struct {
	lastRequest []byte // body of the last request, JSON
}

// newFakeAnthropicAPI starts a fake Anthropic API that answers every request
// with status and body, and points newAnthropicClient at it: the SDK reads
// ANTHROPIC_BASE_URL and ANTHROPIC_API_KEY (a made-up key) from the
// environment. "x-should-retry: false" turns off the SDK's own retries, so a
// 429 comes back at once.
func newFakeAnthropicAPI(t *testing.T, status int, body []byte) *fakeAnthropicAPI {
	t.Helper()
	fake := &fakeAnthropicAPI{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("fake API: read request: %v", err)
		}
		fake.lastRequest = request
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-should-retry", "false")
		w.WriteHeader(status)
		w.Write(body)
	}))
	t.Cleanup(server.Close)
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	t.Setenv("ANTHROPIC_API_KEY", "made-up-test-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "") // set in the shell, it would only add a warning
	return fake
}

// fakeAnswerBody is an answer of the API (one message) with stopReason and
// the given content blocks, as JSON.
func fakeAnswerBody(t *testing.T, stopReason string, content ...map[string]any) []byte {
	t.Helper()
	if content == nil {
		content = []map[string]any{} // "content": [] rather than null
	}
	body, err := json.Marshal(map[string]any{
		"id":          "msg_made_up",
		"type":        "message",
		"role":        "assistant",
		"model":       "claude-sonnet-5-5",
		"content":     content,
		"stop_reason": stopReason,
		"usage":       map[string]any{"input_tokens": 1, "output_tokens": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// textBlock is one text block of an answer's content.
func textBlock(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

// answerTextWith is a valid answer in scoreSchema's shape, as JSON text,
// after change has edited it. Every score starts at 8.
func answerTextWith(t *testing.T, change func(*JobScore)) string {
	t.Helper()
	score := JobScore{
		Categories: ScoreCategories{
			TechFit:      CriterionScore{Score: 8},
			RoleFit:      CriterionScore{Score: 8},
			SeniorityFit: CriterionScore{Score: 8},
			LocationFit:  CriterionScore{Score: 8},
		},
		LocationVerdict: "eligible",
		EmploymentType:  "full_time",
		Salary:          Salary{Source: "none"},
		Summary:         "Made-up job, made-up answer.",
	}
	change(&score)
	text, err := json.Marshal(score)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}
