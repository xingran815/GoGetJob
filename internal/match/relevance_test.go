package match

// Tests for issue #69: the relevance check, the first step of the scoring
// stage. A cheap model predicts the four scores the scorer would give, Go
// computes the predicted overall from them, and one number, the cut line
// (score.relevance.min_score), decides.
//
//	'detailed' ──check──▶ below the cut line → 'filtered_out', reason "check: …", no scoring call
//	                  ├─▶ any other score    → scored in the same run (highest first, same caps)
//	                  └─▶ failed             → waits for the next run; the 3rd time it is scored unchecked
//
// applications.relevance_verdict: 'dropped', 'kept' (goes to the scorer), or
// 'unknown' (3 failed checks: goes to the scorer too).
//
// Rules these tests check:
//
//   - The predicted score is computed like overall, with the weights of
//     score.weights. A job marked as ruled out (place 0 to 2, level 0 to 2,
//     or a deal-breaker) loses 1 point (ruledOutPenalty): a good job is kept
//     in spite of a wrong mark, a middling one is dropped.
//   - That score alone decides, not rounded. The reason of a drop is the
//     first mark: place, level, deal-breaker, else "check: poor fit".
//   - An answer that does not parse, lacks a field, or has a value that is
//     not allowed (scores: 0 to 10) is a failed check: it drops nothing. So
//     is a refusal by the model. The letter case of deal_breaker is free.
//   - One check per job: applications.relevance_verdict and relevance_score
//     keep the answer. The poller sets them back when the content changes
//     (internal/poller/queue_test.go).
//   - A scored job is not dropped by a later check, unless its content
//     changed: a score sets an empty verdict to 'kept', also when the check
//     is switched off.
//   - A job that changed during its check is not counted as dropped or
//     kept; a log line names it.
//   - A failed check costs no scoring attempt (applications.attempts).
//   - Order of the checks: fewest failed checks first, so that jobs whose
//     checks fail again and again do not block the others; then best rank,
//     then newest.
//   - Two caps of its own count the checks: per run, and per day (24 hours,
//     from the score_calls rows, without the debug run). Checks do not count
//     for score.max_per_day.
//   - Scoring order: highest predicted score, then best rank, then newest. A
//     job without a predicted score (3 failed checks, or scored before the
//     check existed) counts as on the cut line. A dropped job brought back
//     by hand gets the score 10 (docs/deploy.md), so it goes first.
//   - Checks run also when no scoring call is allowed (score.max_per_run 0).
//   - A systemic error stops the check and blames no job. Then the kept
//     jobs are still scored, and the run ends with the error.
//   - Two rows of failures stop the check in the same way. After
//     maxUnansweredInARow calls without an answer the API is in trouble, not
//     the jobs; any answer ends that row, also a refusal or a broken one.
//     After maxFailedInARow failed checks of any kind the prompt or the model
//     is; only a usable answer ends that row.
//   - A database error or a cancel during the check stops the stage: no
//     scoring call.
//   - A check has its own short deadline (relevanceTimeout).
//   - Not checked: delisted jobs, jobs in another state, and stuck jobs (3
//     failed scoring calls).
//   - Switched off (no checker), the stage works as before #69.
//   - Every check that was sent leaves one score_calls row with
//     is_relevance_check = 1, and its prompt in score_prompts.
//   - One summary line:
//     match: relevance checked=N dropped=N kept=N failed=N waiting=N
//     A second line names the cap per day, only when that cap (not the one
//     per run) keeps jobs waiting.
//   - The debug run prints the check too, and goes on to the scoring call
//     whatever the predicted score is.
//   - What the model reads: title, company, location, employment type,
//     departments, and the job text, cut after maxCheckTextLength characters.
//
// All data here is made up. No network.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// The fake checker and helpers
// ---------------------------------------------------------------------------

// Answers of the checker, as the model sends them. The cut line of these
// tests is testMinScore.
const (
	testMinScore  = 5
	answerKept    = `{"work":"polishes zorbs","skills":8,"role":7,"level":8,"place":9,"deal_breaker":"no"}` // predicted 7.9
	answerDropped = `{"work":"polishes zorbs","skills":5,"role":6,"level":7,"place":1,"deal_breaker":"no"}` // 5.05 − 1 = 4.05
)

// answerWithScore is the answer whose predicted score is score.
func answerWithScore(score int) string {
	return fmt.Sprintf(`{"work":"polishes zorbs","skills":%d,"role":%d,"level":%d,"place":%d,"deal_breaker":"no"}`, score, score, score, score)
}

// fakeChecker plays the cheap model. A job without a script gets
// answerKept. Safe for concurrent use.
type fakeChecker struct {
	mu         sync.Mutex
	answers    map[string]string    // title → answer text
	errs       map[string]error     // title → the error of its call
	calls      []JobToCheck         // every call, in the order they started
	duringCall func(job JobToCheck) // runs inside every call, when set
}

func newFakeChecker() *fakeChecker {
	return &fakeChecker{answers: map[string]string{}, errs: map[string]error{}}
}

// CheckRelevance answers one call the way the job's script says. Like the
// real checker it returns the request's facts also with an error.
func (f *fakeChecker) CheckRelevance(_ context.Context, job JobToCheck) (ScoreAnswer, error) {
	f.mu.Lock()
	f.calls = append(f.calls, job)
	text, hasText := f.answers[job.Title]
	err := f.errs[job.Title]
	f.mu.Unlock()
	if f.duringCall != nil {
		f.duringCall(job)
	}

	answer := ScoreAnswer{
		PromptVersion: "relevance-test-00000000",
		Facts: ScoreCallFacts{
			SystemPrompt:   "Made-up check instructions and profile.",
			UserMessage:    formatCheckMessage(job),
			RequestedModel: "fake-cheap-model",
			Effort:         "low",
			MaxTokens:      1000,
		},
	}
	if err != nil {
		return answer, err
	}
	if !hasText {
		text = answerKept
	}
	answer.Text, answer.Model = text, "fake-cheap-model"
	answer.InputTokens, answer.CachedTokens, answer.OutputTokens = 900, 600, 20
	return answer, nil
}

// answerWith makes the checks of job number n answer with text.
func (f *fakeChecker) answerWith(n int, text string) { f.answers[scoreTitleOf(n)] = text }

// failWith makes the checks of job number n fail with err.
func (f *fakeChecker) failWith(n int, err error) { f.errs[scoreTitleOf(n)] = err }

// titlesChecked returns the title of every check so far, sorted: several
// checks run at once, so their order is not fixed.
func (f *fakeChecker) titlesChecked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var titles []string
	for _, job := range f.calls {
		titles = append(titles, job.Title)
	}
	slices.Sort(titles)
	return titles
}

// relevanceConfig is the stage's config with both fakes: caps 25 and 150
// for the scoring calls, 500 and 5000 for the checks.
func relevanceConfig(checker RelevanceChecker, scorer *fakeScorer) ScoreConfig {
	return ScoreConfig{
		Scorer:         fakeScorerAdapter{scorer},
		MaxPerRun:      25,
		MaxPerDay:      150,
		RequestTimeout: 2 * time.Second,
		Workers:        1,
		Weights:        DefaultScoreWeights,
		Relevance:      RelevanceConfig{Checker: checker, MinScore: testMinScore, MaxPerRun: 500, MaxPerDay: 5000},
	}
}

// runRelevanceStage runs the scoring stage once and stops the test when it
// returns an error.
func runRelevanceStage(t *testing.T, db *sql.DB, cfg ScoreConfig, now time.Time) {
	t.Helper()
	if err := RunScore(context.Background(), db, cfg, now); err != nil {
		t.Fatalf("RunScore: %v", err)
	}
}

// relevanceRow is the part of an applications row the check may change.
type relevanceRow struct {
	State    string
	Verdict  string          // relevance_verdict; "" = NULL: not checked yet
	Score    sql.NullFloat64 // relevance_score, see predicted
	Failures int             // relevance_attempts
	Reason   string          // "" = NULL
	Error    string          // "" = NULL
	Attempts int             // failed scoring calls: no check may touch it
}

// predicted is a relevance_score that is not NULL.
func predicted(score float64) sql.NullFloat64 {
	return sql.NullFloat64{Float64: score, Valid: true}
}

func getRelevanceRow(t *testing.T, db *sql.DB, jobID int64) relevanceRow {
	t.Helper()
	var row relevanceRow
	err := db.QueryRow(`
		SELECT state, COALESCE(relevance_verdict, ''), relevance_score, relevance_attempts, COALESCE(reason, ''), COALESCE(error, ''), attempts
		FROM applications
		WHERE job_id = ?`, jobID).Scan(&row.State, &row.Verdict, &row.Score, &row.Failures, &row.Reason, &row.Error, &row.Attempts)
	if err != nil {
		t.Fatalf("applications row of job %d: %v", jobID, err)
	}
	return row
}

func wantRelevanceRow(t *testing.T, what string, got, want relevanceRow) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got  %+v\n want %+v", what, got, want)
	}
}

// wantChecked checks which jobs were checked so far, by their numbers.
func wantChecked(t *testing.T, checker *fakeChecker, wantNumbers ...int) {
	t.Helper()
	want := titlesOf(wantNumbers...)
	slices.Sort(want)
	if got := checker.titlesChecked(); !slices.Equal(got, want) {
		t.Errorf("checked %q, want %q", got, want)
	}
}

// countChecks returns how many score_calls rows are checks, or scoring calls.
func countChecks(t *testing.T, db *sql.DB, isRelevanceCheck bool) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM score_calls WHERE is_relevance_check = ?`, isRelevanceCheck).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// wantLogLine checks that the log has line in it.
func wantLogLine(t *testing.T, logOutput fmt.Stringer, line string) {
	t.Helper()
	if !strings.Contains(logOutput.String(), line) {
		t.Errorf("the log lacks %q:\n%s", line, logOutput)
	}
}

// ---------------------------------------------------------------------------
// 1. The predicted score decides
// ---------------------------------------------------------------------------

func TestRelevance_OnlyAScoreBelowTheCutLineDropsAJob(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 4, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answerWith(1, answerDropped)
	checker.answerWith(2, answerWithScore(4))
	checker.answerWith(3, answerWithScore(5))
	checker.answerWith(4, `{"work":"polishes zorbs","skills":9,"role":9,"level":9,"place":1,"deal_breaker":"no"}`)
	logOutput := captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreNow)

	wantRelevanceRow(t, "middling, and ruled out", getRelevanceRow(t, db, ids[0]),
		relevanceRow{State: "filtered_out", Verdict: "dropped", Score: predicted(4.05), Reason: "check: place"})
	wantRelevanceRow(t, "below the cut line", getRelevanceRow(t, db, ids[1]),
		relevanceRow{State: "filtered_out", Verdict: "dropped", Score: predicted(4), Reason: "check: poor fit"})
	wantRelevanceRow(t, "on the cut line", getRelevanceRow(t, db, ids[2]),
		relevanceRow{State: "scored", Verdict: "kept", Score: predicted(5)})
	wantRelevanceRow(t, "very good, and ruled out by the same mark", getRelevanceRow(t, db, ids[3]),
		relevanceRow{State: "scored", Verdict: "kept", Score: predicted(6.8)})
	if changedAt := getScoreStateRow(t, db, ids[0]).StateChangedAt; changedAt != scoreNowText {
		t.Errorf("dropped job: state_changed_at = %q, want the run's clock %q", changedAt, scoreNowText)
	}
	wantCallsInOrder(t, scorer, 4, 3) // jobs 1 and 2 get no scoring call
	wantLogLine(t, logOutput, `match: relevance checked=4 dropped=2 kept=2 failed=0 waiting=0 top: "check: place"=1, "check: poor fit"=1`)
	wantLogLine(t, logOutput, "match: score checked=2 scored=2 failed=0 waiting=0 stuck=0")
}

// The score alone decides: a cut line of 0 keeps every job, also one that is
// ruled out.
func TestRelevance_CutLineZeroDropsNothing(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	checker := newFakeChecker()
	checker.answerWith(1, answerWithScore(0))
	cfg := relevanceConfig(checker, newFakeScorer())
	cfg.Relevance.MinScore = 0
	captureLog(t)

	runRelevanceStage(t, db, cfg, scoreNow)

	wantRelevanceRow(t, "job 1", getRelevanceRow(t, db, id), relevanceRow{State: "scored", Verdict: "kept", Score: predicted(0)})
}

func TestComputePredictedScore(t *testing.T) {
	roleOnly := ScoreWeights{RoleFit: 1}
	tests := []struct {
		name                       string
		skills, role, level, place int
		dealBreaker                string
		weights                    ScoreWeights
		want                       float64
		wantReason                 string // of a drop
	}{
		// --- the sum of weight × score, as in computeOverall ---
		{"the default weights", 8, 7, 6, 9, "no", DefaultScoreWeights, 7.5, "check: poor fit"},
		{"the weights of the config", 8, 7, 6, 9, "no", roleOnly, 7, "check: poor fit"},
		{"not rounded: 4.95 is below a cut line of 5", 5, 5, 4, 6, "no", DefaultScoreWeights, 4.95, "check: poor fit"},
		{"no noise of float64: 4 on paper is 4", 2, 6, 4, 6, "no", DefaultScoreWeights, 4, "check: poor fit"},

		// --- ruled out: 1 point less ---
		{"place 3: unchanged", 8, 7, 8, 3, "no", DefaultScoreWeights, 7, "check: poor fit"},
		{"place 2: 6.85 − 1", 8, 7, 8, 2, "no", DefaultScoreWeights, 5.85, "check: place"},
		{"level 3: unchanged", 8, 7, 3, 9, "no", DefaultScoreWeights, 6.9, "check: poor fit"},
		{"level 2: 6.7 − 1", 8, 7, 2, 9, "no", DefaultScoreWeights, 5.7, "check: level"},
		{"a deal-breaker: 7.9 − 1", 8, 7, 8, 9, "yes", DefaultScoreWeights, 6.9, "check: deal-breaker"},
		{"never below 0", 1, 1, 1, 0, "no", DefaultScoreWeights, 0, "check: place"},

		// --- several marks: the first one is the reason, and still 1 point ---
		{"place before level and deal-breaker: 4.95 − 1", 8, 7, 0, 0, "yes", DefaultScoreWeights, 3.95, "check: place"},
		{"level before deal-breaker: 6.3 − 1", 8, 7, 0, 9, "yes", DefaultScoreWeights, 5.3, "check: level"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answer := relevanceAnswer{Skills: tt.skills, Role: tt.role, Level: tt.level, Place: tt.place, DealBreaker: tt.dealBreaker}
			if got := computePredictedScore(answer, tt.weights); got != tt.want {
				t.Errorf("predicted score = %v, want %v", got, tt.want)
			}
			if got := answer.dropReason(); got != tt.wantReason {
				t.Errorf("reason = %q, want %q", got, tt.wantReason)
			}
		})
	}
}

// The caps on scoring calls go to the highest predicted scores. Equal ones:
// best rank first, then newest, as without the check (TestScore_BestRankThenNewest).
func TestRelevance_HighestPredictedScoreIsScoredFirst(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addRankJob(t, db, company, 1, rank0Title(1), nil, scoreJob{}) // 9, the oldest, after 2 failed checks: they do not matter here
	addRankJob(t, db, company, 2, rank2Title(2), nil, scoreJob{}) // scored before the check existed: no predicted score
	addRankJob(t, db, company, 3, rank1Title(3), nil, scoreJob{}) // 6
	addRankJob(t, db, company, 4, rank1Title(4), nil, scoreJob{}) // 5, the cut line
	addRankJob(t, db, company, 5, rank0Title(5), nil, scoreJob{}) // 6
	addRankJob(t, db, company, 6, rank0Title(6), nil, scoreJob{}) // 3 failed checks: no predicted score
	for title, verdict := range map[string]string{rank2Title(2): "kept", rank0Title(6): "unknown"} {
		if _, err := db.Exec(`UPDATE applications SET relevance_verdict = ? WHERE job_id = (SELECT id FROM jobs WHERE title = ?)`, verdict, title); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE applications SET relevance_attempts = 2 WHERE job_id = (SELECT id FROM jobs WHERE title = ?)`, rank0Title(1)); err != nil {
		t.Fatal(err)
	}
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answers[rank0Title(1)] = answerWithScore(9)
	checker.answers[rank1Title(3)] = answerWithScore(6)
	checker.answers[rank1Title(4)] = answerWithScore(5)
	checker.answers[rank0Title(5)] = answerWithScore(6)
	cfg := relevanceConfig(checker, scorer)
	cfg.BoostWords = testBoostWords
	captureLog(t)

	runRelevanceStage(t, db, cfg, scoreNow)

	wantTitlesCalled(t, scorer, rank0Title(1), rank1Title(3), rank0Title(5), rank2Title(2), rank1Title(4), rank0Title(6))
}

func TestDecodeRelevance(t *testing.T) {
	good := relevanceAnswer{Work: "polishes zorbs", Skills: 8, Role: 7, Level: 8, Place: 9, DealBreaker: "no", PredictedScore: 7.9}
	withDealBreaker := good
	withDealBreaker.DealBreaker, withDealBreaker.PredictedScore = "yes", 6.9
	// keptWith is answerKept with old replaced by new.
	keptWith := func(old, new string) string { return strings.Replace(answerKept, old, new, 1) }
	tests := []struct {
		name    string
		text    string
		want    relevanceAnswer
		wantErr string // part of the error; "" = no error
	}{
		{name: "every field", text: answerKept, want: good},
		{name: "score 0 is a score", text: answerWithScore(0), want: relevanceAnswer{Work: "polishes zorbs", DealBreaker: "no"}},
		{name: "a field the schema does not have does not matter", text: keptWith("{", `{"PredictedScore":1,`), want: good},

		{name: "deal_breaker No is no", text: keptWith(`"no"`, `"No"`), want: good},
		{name: "deal_breaker YES is yes", text: keptWith(`"no"`, `"YES"`), want: withDealBreaker},

		// --- a failed check: it must never drop the job ---
		{name: "not JSON", text: "no", wantErr: "decode"},
		{name: "work missing", text: keptWith(`"work"`, `"job"`), wantErr: "work"},
		{name: "skills missing", text: keptWith(`"skills":8,`, ""), wantErr: "skills"},
		{name: "role missing", text: keptWith(`"role":7,`, ""), wantErr: "role"},
		{name: "level missing", text: keptWith(`"level":8,`, ""), wantErr: "level"},
		{name: "place missing", text: keptWith(`"place":9,`, ""), wantErr: "place"},
		{name: "a score that is null", text: keptWith(`"place":9`, `"place":null`), wantErr: "place"},
		{name: "a score above 10", text: keptWith(`"place":9`, `"place":11`), wantErr: "place"},
		{name: "a score below 0", text: keptWith(`"place":9`, `"place":-2`), wantErr: "place"},
		{name: "a score that is no whole number", text: keptWith(`"place":9`, `"place":3.5`), wantErr: "decode"},
		{name: "deal_breaker missing", text: keptWith(`,"deal_breaker":"no"`, ""), wantErr: "deal_breaker"},
		{name: "deal_breaker outside the list", text: keptWith(`"no"`, `"unclear"`), wantErr: "deal_breaker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decodeRelevance(tt.text, DefaultScoreWeights)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("err = %v, want one that says %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("answer = %+v, err %v; want %+v", got, err, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2. One check per job
// ---------------------------------------------------------------------------

func TestRelevance_ACheckedJobIsNotCheckedAgain(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answerWith(1, answerDropped)
	captureLog(t)
	cfg := relevanceConfig(checker, scorer)
	cfg.MaxPerRun = 0 // no scoring call is allowed: the checks run all the same

	runRelevanceStage(t, db, cfg, scoreNow)
	wantChecked(t, checker, 1, 2)
	wantRelevanceRow(t, "kept job", getRelevanceRow(t, db, ids[1]), relevanceRow{State: "detailed", Verdict: "kept", Score: predicted(7.9)})
	if n := scorer.callCount(); n != 0 {
		t.Errorf("%d scoring calls, want 0", n)
	}

	cfg.MaxPerRun = 25
	runRelevanceStage(t, db, cfg, scoreLaterRun)
	wantChecked(t, checker, 1, 2) // no new check
	wantCallsInOrder(t, scorer, 2)
}

// The owner can bring a dropped job back by hand, with the UPDATE of
// docs/deploy.md. Its verdict is there, so it is not checked again, and the
// score 10 puts it before the waiting jobs.
func TestRelevance_ADroppedJobBroughtBackByHandIsScoredFirst(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answerWith(1, answerDropped)
	captureLog(t)
	cfg := relevanceConfig(checker, scorer)
	cfg.MaxPerRun = 0 // job 2 is kept and waits
	runRelevanceStage(t, db, cfg, scoreNow)

	if _, err := db.Exec(`UPDATE applications SET state = 'detailed', reason = NULL, relevance_score = 10 WHERE job_id = ? AND state = 'filtered_out'`, ids[0]); err != nil {
		t.Fatal(err)
	}
	cfg.MaxPerRun = 25
	runRelevanceStage(t, db, cfg, scoreLaterRun)

	wantChecked(t, checker, 1, 2) // no new check
	wantCallsInOrder(t, scorer, 1, 2)
}

// Scored while the check was switched off, then sent back to be scored again
// (docs/queries/redo-*.sql) with the check on: the job has shown its worth,
// a check must not drop it now.
func TestRelevance_AScoredJobIsNeverDroppedByALaterCheck(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answerWith(1, answerDropped)
	captureLog(t)
	runRelevanceStage(t, db, relevanceConfig(nil, scorer), scoreNow)

	if _, err := db.Exec(`UPDATE applications SET state = 'detailed', attempts = 0, error = NULL WHERE job_id = ? AND state = 'scored'`, id); err != nil {
		t.Fatal(err)
	}
	runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreLaterRun)

	wantChecked(t, checker) // none
	wantRelevanceRow(t, "job 1", getRelevanceRow(t, db, id), relevanceRow{State: "scored", Verdict: "kept"})
	wantCallsInOrder(t, scorer, 1, 1)
}

// ---------------------------------------------------------------------------
// 3. A failed check never drops a job
// ---------------------------------------------------------------------------

func TestRelevance_AFailedCheckWaitsAndTheThirdOneIsScoredUnchecked(t *testing.T) {
	tests := []struct {
		name      string
		script    func(checker *fakeChecker)
		wantError string // part of applications.error
	}{
		{name: "the call failed", script: func(checker *fakeChecker) { checker.failWith(1, errors.New("made-up timeout")) },
			wantError: "made-up timeout"},
		{name: "a broken answer", script: func(checker *fakeChecker) { checker.answerWith(1, "{}") },
			wantError: "relevance check"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			checker, scorer := newFakeChecker(), newFakeScorer()
			tt.script(checker)
			logOutput := captureLog(t)

			for failures, now := range []time.Time{scoreNow, scoreLaterRun} {
				runRelevanceStage(t, db, relevanceConfig(checker, scorer), now)
				got := getRelevanceRow(t, db, id)
				if !strings.Contains(got.Error, tt.wantError) {
					t.Errorf("error = %q, want it to say %q", got.Error, tt.wantError)
				}
				got.Error = ""
				wantRelevanceRow(t, fmt.Sprintf("after run %d", failures+1), got, relevanceRow{State: "detailed", Failures: failures + 1})
				var lastFailedAt string
				if err := db.QueryRow(`SELECT COALESCE(last_failed_at, '') FROM applications WHERE job_id = ?`, id).Scan(&lastFailedAt); err != nil || lastFailedAt != now.UTC().Format(time.RFC3339) {
					t.Errorf("last_failed_at = %q, err %v; want the run's clock", lastFailedAt, err)
				}
				if n := scorer.callCount(); n != 0 {
					t.Fatalf("%d scoring calls after run %d, want 0: the job waits for its check", n, failures+1)
				}
			}
			wantLogLine(t, logOutput, "match: relevance checked=1 dropped=0 kept=0 failed=1 waiting=0")
			wantLogLine(t, logOutput, "attempt=2 of 3")

			runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreThirdRun)
			wantRelevanceRow(t, "after run 3", getRelevanceRow(t, db, id), relevanceRow{State: "scored", Verdict: "unknown", Failures: 3})
			wantCallsInOrder(t, scorer, 1)
		})
	}
}

func TestRelevance_ACheckThatWorksClearsTheErrorBefore(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	checker := newFakeChecker()
	checker.failWith(1, errors.New("made-up timeout"))
	checker.failWith(2, errors.New("made-up timeout"))
	captureLog(t)
	cfg := relevanceConfig(checker, newFakeScorer())
	cfg.MaxPerRun = 0
	runRelevanceStage(t, db, cfg, scoreNow)

	clear(checker.errs)
	checker.answerWith(2, answerDropped)
	runRelevanceStage(t, db, cfg, scoreLaterRun)

	wantRelevanceRow(t, "kept job", getRelevanceRow(t, db, ids[0]),
		relevanceRow{State: "detailed", Verdict: "kept", Score: predicted(7.9), Failures: 1})
	wantRelevanceRow(t, "dropped job", getRelevanceRow(t, db, ids[1]),
		relevanceRow{State: "filtered_out", Verdict: "dropped", Score: predicted(4.05), Reason: "check: place", Failures: 1})
}

func TestRelevance_ASystemicErrorBlamesNoJobAndKeptJobsAreScored(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	if _, err := db.Exec(`UPDATE applications SET relevance_verdict = 'kept' WHERE job_id = ?`, ids[0]); err != nil {
		t.Fatal(err) // job 1 was kept in an earlier run
	}
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.failWith(2, fmt.Errorf("%w: made-up 401", ErrScoreSystemic))
	captureLog(t)

	err := RunScore(context.Background(), db, relevanceConfig(checker, scorer), scoreNow)

	if !errors.Is(err, ErrScoreSystemic) {
		t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
	}
	wantRelevanceRow(t, "job 1", getRelevanceRow(t, db, ids[0]), relevanceRow{State: "scored", Verdict: "kept"})
	wantRelevanceRow(t, "job 2", getRelevanceRow(t, db, ids[1]), relevanceRow{State: "detailed"})
	wantCallsInOrder(t, scorer, 1)
	if n := countChecks(t, db, true); n != 1 {
		t.Errorf("%d score_calls rows, want 1: the call was sent", n)
	}
}

func TestRelevance_ADatabaseErrorOrACancelInTheCheckStopsTheStage(t *testing.T) {
	tests := []struct {
		name    string
		script  func(t *testing.T, db *sql.DB, checker *fakeChecker, cancel context.CancelFunc)
		wantErr string
	}{
		{name: "a database error", wantErr: "made-up disk error",
			script: func(t *testing.T, db *sql.DB, _ *fakeChecker, _ context.CancelFunc) {
				if _, err := db.Exec(`
					CREATE TRIGGER fail_verdict BEFORE UPDATE OF relevance_verdict ON applications
					BEGIN SELECT RAISE(ABORT, 'made-up disk error'); END`); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "the run is cancelled", wantErr: context.Canceled.Error(),
			script: func(_ *testing.T, _ *sql.DB, checker *fakeChecker, cancel context.CancelFunc) {
				checker.duringCall = func(JobToCheck) { cancel() }
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
			if _, err := db.Exec(`UPDATE applications SET relevance_verdict = 'kept' WHERE job_id = ?`, ids[0]); err != nil {
				t.Fatal(err) // job 1 waits for the scorer, job 2 for its check
			}
			checker, scorer := newFakeChecker(), newFakeScorer()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tt.script(t, db, checker, cancel)
			captureLog(t)

			err := RunScore(ctx, db, relevanceConfig(checker, scorer), scoreNow)

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want one that says %q", err, tt.wantErr)
			}
			wantChecked(t, checker, 2)
			if n := scorer.callCount(); n != 0 {
				t.Errorf("%d scoring calls, want 0", n)
			}
		})
	}
}

// The API is down, or no answer can be used, e.g. each one is cut off: the
// check gives up early. So few jobs lose an attempt, and the backlog does
// not go to the scorer unchecked three runs later.
func TestRelevance_ManyFailuresInARowStopTheCheck(t *testing.T) {
	const jobCount = 60
	const cutOffAnswer = `{"work":"polishes zo`
	tests := []struct {
		name    string
		script  func(checker *fakeChecker, n int) // for job n
		limit   int
		wantErr string
	}{
		{"no answer", func(checker *fakeChecker, n int) { checker.failWith(n, errors.New("made-up 500")) },
			maxUnansweredInARow, "got no answer in a row"},
		{"broken answers, and now and then none", func(checker *fakeChecker, n int) {
			checker.answerWith(n, cutOffAnswer)
			if n%10 == 0 {
				checker.failWith(n, errors.New("made-up 500"))
			}
		}, maxFailedInARow, "failed in a row"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			addScoreJobs(t, db, addScoreCompany(t, db), 1, jobCount, scoreJob{})
			checker, scorer := newFakeChecker(), newFakeScorer()
			for n := 1; n <= jobCount; n++ {
				tt.script(checker, n)
			}
			captureLog(t)

			err := RunScore(context.Background(), db, relevanceConfig(checker, scorer), scoreNow)

			if !errors.Is(err, ErrScoreSystemic) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want one that wraps ErrScoreSystemic and says %q", err, tt.wantErr)
			}
			// Each worker may have a check under way, and one more to send,
			// when the writer stops the run.
			if n, most := len(checker.titlesChecked()), tt.limit+2*relevanceWorkers; n < tt.limit || n > most {
				t.Errorf("%d checks, want %d to %d of %d", n, tt.limit, most, jobCount)
			}
			if n := scorer.callCount(); n != 0 {
				t.Errorf("%d scoring calls, want 0", n)
			}
		})
	}
}

func TestSaveRelevance_WhatEndsARowOfFailures(t *testing.T) {
	answered := callRecord{isSent: true, isRelevanceCheck: true, answer: ScoreAnswer{Model: "fake-cheap-model"}}
	usable := scoreOutcome{call: answered, relevance: relevanceAnswer{PredictedScore: 7.9}}
	broken := scoreOutcome{call: answered, err: errors.New("made-up refusal")}
	unanswered := scoreOutcome{err: errors.New("made-up 500")}
	tests := []struct {
		name    string
		failure scoreOutcome
		times   int // one less than the limit
		end     scoreOutcome
	}{
		{"a usable answer ends the calls without an answer", unanswered, maxUnansweredInARow - 1, usable},
		{"a refusal or a broken answer does too: the API works", unanswered, maxUnansweredInARow - 1, broken},
		{"a usable answer ends the failed checks", broken, maxFailedInARow - 1, usable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
			tt.failure.job.ID, tt.end.job.ID = ids[0], ids[1]
			counts := relevanceCounts{dropCountByReason: map[string]int{}}
			captureLog(t)
			save := func(outcome scoreOutcome) {
				t.Helper()
				if err := saveRelevance(context.Background(), db, outcome, testMinScore, &counts, scoreNowText); err != nil {
					t.Fatalf("the check stopped: %v", err)
				}
			}

			for range 2 {
				for range tt.times {
					save(tt.failure)
				}
				save(tt.end)
			}
		})
	}
}

// A hanging API must not hold the run for the scorer's long deadline.
func TestCheckOneJob_HasItsOwnShortDeadline(t *testing.T) {
	checker := deadlineChecker{}
	cfg := relevanceConfig(&checker, newFakeScorer())
	cfg.RequestTimeout = time.Hour

	checkOneJob(context.Background(), detailedJob{}, cfg)

	if checker.left <= 0 || checker.left > relevanceTimeout {
		t.Errorf("the check has %v left, want at most %v", checker.left, relevanceTimeout)
	}
}

// deadlineChecker keeps how much time its last call had.
type deadlineChecker struct{ left time.Duration }

func (c *deadlineChecker) CheckRelevance(ctx context.Context, _ JobToCheck) (ScoreAnswer, error) {
	if deadline, ok := ctx.Deadline(); ok {
		c.left = time.Until(deadline)
	}
	return ScoreAnswer{Text: answerKept}, nil
}

// Job 1 gets a systemic error while job 2 is still being checked: the stop
// cuts job 2 off, which is not its fault.
func TestRelevance_ACheckCutOffByTheStopBlamesNoJob(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	captureLog(t)

	err := RunScore(context.Background(), db, relevanceConfig(&cutOffChecker{isSecondSent: make(chan struct{})}, newFakeScorer()), scoreNow)

	if !errors.Is(err, ErrScoreSystemic) {
		t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
	}
	for i, id := range ids {
		wantRelevanceRow(t, fmt.Sprintf("job %d", i+1), getRelevanceRow(t, db, id), relevanceRow{State: "detailed"})
	}
}

// cutOffChecker fails job 1 with a systemic error once job 2 is being
// checked; the check of job 2 ends only when the run stops.
type cutOffChecker struct{ isSecondSent chan struct{} }

func (c *cutOffChecker) CheckRelevance(ctx context.Context, job JobToCheck) (ScoreAnswer, error) {
	if job.Title == scoreTitleOf(1) {
		<-c.isSecondSent
		return ScoreAnswer{}, fmt.Errorf("%w: made-up 401", ErrScoreSystemic)
	}
	close(c.isSecondSent)
	<-ctx.Done()
	return ScoreAnswer{}, ctx.Err()
}

// The job left 'detailed' during its check, e.g. its content changed: the
// result is about the old text, so it is not saved, and it is in no counter
// but failed=.
func TestRelevance_AJobThatChangedDuringItsCheckKeepsItsNewState(t *testing.T) {
	const skipLine = "match: relevance skip job=1: its state changed"
	tests := []struct {
		name, answer string
		wantLines    []string
	}{
		{"a low score", answerDropped, []string{skipLine, "match: relevance checked=0 dropped=0 kept=0 failed=0 waiting=0\n"}},
		{"a high score", answerKept, []string{skipLine, "match: relevance checked=0 dropped=0 kept=0 failed=0 waiting=0\n"}},
		{"a broken answer", "{}", []string{"match: relevance checked=1 dropped=0 kept=0 failed=1 waiting=0\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			checker, scorer := newFakeChecker(), newFakeScorer()
			checker.answerWith(1, tt.answer)
			checker.duringCall = func(JobToCheck) { setBackToNew(t, db, id) }
			logOutput := captureLog(t)

			runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreNow)

			wantRelevanceRow(t, "job 1", getRelevanceRow(t, db, id), relevanceRow{State: "new"})
			for _, line := range tt.wantLines {
				wantLogLine(t, logOutput, line)
			}
			if n := countChecks(t, db, true); n != 1 {
				t.Errorf("%d score_calls rows, want 1: the call was sent", n)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. Which jobs are checked, and how many
// ---------------------------------------------------------------------------

func TestRelevance_TheCapPerRunGoesToTheBestJobs(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	ids := addScoreJobs(t, db, company, 1, 5, scoreJob{})
	if _, err := db.Exec(`UPDATE jobs SET departments = '["Zorb Team"]' WHERE id = ?`, ids[0]); err != nil {
		t.Fatal(err) // the oldest job has the only boost word
	}
	checker, scorer := newFakeChecker(), newFakeScorer()
	logOutput := captureLog(t)
	cfg := relevanceConfig(checker, scorer)
	cfg.BoostWords = []string{"zorb"}
	cfg.Relevance.MaxPerRun = 2

	runRelevanceStage(t, db, cfg, scoreNow)
	wantChecked(t, checker, 1, 5)
	wantCallsInOrder(t, scorer, 1, 5)
	wantLogLine(t, logOutput, "match: relevance checked=2 dropped=0 kept=2 failed=0 waiting=3")

	runRelevanceStage(t, db, cfg, scoreLaterRun)
	wantChecked(t, checker, 1, 5, 4, 3)
}

// The newest job fails every time: the others are checked first.
func TestRelevance_JobsWithFailedChecksGoLast(t *testing.T) {
	db := newTestDB(t)
	addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
	checker := newFakeChecker()
	checker.failWith(3, errors.New("made-up timeout"))
	captureLog(t)
	cfg := relevanceConfig(checker, newFakeScorer())
	cfg.Relevance.MaxPerRun = 1

	for run := range 4 {
		runRelevanceStage(t, db, cfg, scoreNow.Add(time.Duration(run)*time.Minute))
	}

	var titles []string
	for _, job := range checker.calls {
		titles = append(titles, job.Title)
	}
	if want := titlesOf(3, 2, 1, 3); !slices.Equal(titles, want) {
		t.Errorf("checked %q, want %q", titles, want)
	}
}

func TestRelevance_TheLogNamesTheCapPerDayOnlyWhenItKeepsJobsWaiting(t *testing.T) {
	tests := []struct {
		name                 string
		maxPerRun, maxPerDay int
		wantLine             bool
	}{
		{"the cap per day keeps 1 of 3 jobs waiting", 500, 2, true},
		{"the cap per run does", 2, 500, false},
		{"the cap per day is used up, and no job waits", 500, 3, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
			logOutput := captureLog(t)
			cfg := relevanceConfig(newFakeChecker(), newFakeScorer())
			cfg.Relevance.MaxPerRun, cfg.Relevance.MaxPerDay = tt.maxPerRun, tt.maxPerDay

			runRelevanceStage(t, db, cfg, scoreNow)

			if got := strings.Contains(logOutput.String(), "score.relevance.max_per_day="); got != tt.wantLine {
				t.Errorf("the log names the cap per day: %v, want %v:\n%s", got, tt.wantLine, logOutput)
			}
		})
	}
}

// Scoring calls and the debug run do not count; failed checks do.
func TestRelevance_TheCapPerDayCountsTheChecksOfEarlierRuns(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 4, scoreJob{})
	checker := newFakeChecker()
	checker.failWith(4, errors.New("made-up timeout"))
	logOutput := captureLog(t)
	cfg := relevanceConfig(checker, newFakeScorer())
	cfg.Relevance.MaxPerRun, cfg.Relevance.MaxPerDay = 2, 3
	if err := RunScoreDebug(context.Background(), db, relevanceConfig(newFakeChecker(), newFakeScorer()), ids[:1], scoreNow, io.Discard); err != nil {
		t.Fatal(err)
	}

	runRelevanceStage(t, db, cfg, scoreNow)
	wantChecked(t, checker, 4, 3) // the cap per run

	runRelevanceStage(t, db, cfg, scoreLaterRun)
	wantChecked(t, checker, 4, 3, 2) // 1 left for this day
	wantLogLine(t, logOutput, "match: relevance checked=1 dropped=0 kept=1 failed=0 waiting=2")

	runRelevanceStage(t, db, cfg, scoreThirdRun)
	wantChecked(t, checker, 4, 3, 2) // none left

	runRelevanceStage(t, db, cfg, scoreNow.Add(scoreDay)) // the 2 checks of the first run no longer count
	wantChecked(t, checker, 4, 3, 2, 1, 4)
}

func TestRelevance_ChecksDoNotCountForTheScoringCapPerDay(t *testing.T) {
	db := newTestDB(t)
	addScoreJobs(t, db, addScoreCompany(t, db), 1, 4, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answerWith(4, answerDropped)
	checker.failWith(3, errors.New("made-up timeout"))
	captureLog(t)
	cfg := relevanceConfig(checker, scorer)
	cfg.MaxPerDay = 2

	runRelevanceStage(t, db, cfg, scoreNow)

	wantCallsInOrder(t, scorer, 2, 1) // 4 checks, and still 2 scoring calls
	if n := countRows(t, db, "unscored_calls"); n != 0 {
		t.Errorf("%d unscored_calls rows, want 0: they feed the cap per day", n)
	}
}

func TestRelevance_JobsThatGetNoScoringCallGetNoCheck(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoreJob(t, db, company, 1, scoreJob{delisted: true})
	addScoreJob(t, db, company, 2, scoreJob{attempts: 3}) // stuck
	addScoreJob(t, db, company, 3, scoreJob{state: "kept"})
	addScoreJob(t, db, company, 4, scoreJob{state: "scored"})
	addScoreJob(t, db, company, 5, scoreJob{hidden: true}) // like any other job
	checker, scorer := newFakeChecker(), newFakeScorer()
	logOutput := captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreNow)

	wantChecked(t, checker, 5)
	wantCallsInOrder(t, scorer, 5)
	wantLogLine(t, logOutput, "match: score checked=2 scored=1 failed=0 waiting=0 stuck=1")
}

// Every other test of the stage runs without a checker. This one adds what
// a run with the check left behind.
func TestRelevance_SwitchedOffEveryJobIsScored(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
	if _, err := db.Exec(`UPDATE applications SET relevance_verdict = 'kept', relevance_score = 9 WHERE job_id = ?`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE applications SET relevance_attempts = 1 WHERE job_id = ?`, ids[1]); err != nil {
		t.Fatal(err)
	}
	scorer := newFakeScorer()
	logOutput := captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(nil, scorer), scoreNow)

	wantCallsInOrder(t, scorer, 3, 2, 1)
	if strings.Contains(logOutput.String(), "relevance") {
		t.Errorf("the log names the check, want nothing about it:\n%s", logOutput)
	}
}

// ---------------------------------------------------------------------------
// 5. The record of every check
// ---------------------------------------------------------------------------

func TestRelevance_EveryCheckLeavesOneRow(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	checker := newFakeChecker()
	checker.answerWith(1, answerDropped)
	checker.failWith(2, errors.New("made-up timeout"))
	captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(checker, newFakeScorer()), scoreNow)

	if n := countChecks(t, db, true); n != 2 {
		t.Errorf("%d score_calls rows with is_relevance_check = 1, want 2", n)
	}
	if n := countChecks(t, db, false); n != 0 {
		t.Errorf("%d rows of scoring calls, want 0", n)
	}
	worked := getOnlyScoreCall(t, db, ids[0])
	wantText(t, "answer_text", worked.AnswerText, answerDropped)
	wantNull(t, "error", worked.Error)
	if !strings.Contains(worked.UserMessage, "Title: "+scoreTitleOf(1)) || worked.RequestedModel != "fake-cheap-model" ||
		worked.CalledAt != scoreNowText || worked.PromptVersion != "relevance-test-00000000" {
		t.Errorf("row = %+v, want the message, the model, the run's clock and the prompt version", worked)
	}
	if got := [3]int64{worked.InputTokens, worked.CacheReadTokens, worked.OutputTokens}; got != [3]int64{300, 600, 20} {
		t.Errorf("input (not cached), cache read, output tokens = %v, want [300 600 20]", got)
	}
	wantErrorContaining(t, getOnlyScoreCall(t, db, ids[1]).Error, "made-up timeout")

	var prompt string
	if err := db.QueryRow(`SELECT system_prompt FROM score_prompts WHERE prompt_version = 'relevance-test-00000000'`).Scan(&prompt); err != nil ||
		prompt != "Made-up check instructions and profile." {
		t.Errorf("stored prompt = %q, err %v", prompt, err)
	}
}

// ---------------------------------------------------------------------------
// 6. The debug run: `gogetjob score -job N`
// ---------------------------------------------------------------------------

func TestScoreDebug_PrintsTheCheckAndScoresWhateverItSays(t *testing.T) {
	tests := []struct {
		name   string
		script func(checker *fakeChecker)
		want   string
	}{
		{name: "a low score", script: func(checker *fakeChecker) { checker.answerWith(1, answerDropped) },
			want: "predicted:      4.05, below the cut line 5: poll drops this job (check: place)"},
		{name: "a high score", script: func(checker *fakeChecker) { checker.answerWith(1, answerKept) },
			want: "predicted:      7.90, the cut line is 5: poll scores this job"},
		{name: "a failed check", script: func(checker *fakeChecker) { checker.failWith(1, errors.New("made-up timeout")) }, want: "made-up timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{state: "scored"})
			if _, err := db.Exec(`UPDATE jobs SET departments = '["Zorbs"]' WHERE id = ?`, id); err != nil { // made up
				t.Fatal(err)
			}
			before := getRelevanceRow(t, db, id)
			checker, scorer := newFakeChecker(), newFakeScorer()
			tt.script(checker)
			captureLog(t)
			var out bytes.Buffer

			if err := RunScoreDebug(context.Background(), db, relevanceConfig(checker, scorer), []int64{id}, scoreNow, &out); err != nil {
				t.Fatalf("RunScoreDebug: %v\noutput:\n%s", err, &out)
			}

			for _, want := range []string{"== relevance check ==", tt.want, formatCheckMessage(checker.calls[0]), "Departments: Zorbs", "overall:        7.80"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("the output lacks %q:\n%s", want, &out)
				}
			}
			wantRelevanceRow(t, "job 1", getRelevanceRow(t, db, id), before)
			calls := getScoreCalls(t, db, id)
			if len(calls) != 2 || !calls[0].IsDebug || !calls[1].IsDebug || countChecks(t, db, true) != 1 {
				t.Errorf("score_calls rows = %+v, want one check and one scoring call, both with is_debug = 1", calls)
			}
		})
	}
}

func TestScoreDebug_ASystemicErrorOfTheCheckStopsTheRun(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.failWith(1, fmt.Errorf("%w: made-up 401", ErrScoreSystemic))
	captureLog(t)
	var out bytes.Buffer

	err := RunScoreDebug(context.Background(), db, relevanceConfig(checker, scorer), ids, scoreNow, &out)

	if !errors.Is(err, ErrScoreSystemic) {
		t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
	}
	wantChecked(t, checker, 1)
	if n := scorer.callCount(); n != 0 {
		t.Errorf("%d scoring calls, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// 7. What the model reads about a job
// ---------------------------------------------------------------------------

func TestFormatCheckMessage(t *testing.T) {
	job := JobToCheck{ // made up
		Company:        "Examplo Compute",
		Title:          "Zorb Engineer",
		Location:       "Example City",
		EmploymentType: "Full-time",
		Departments:    []string{"Zorbs", "Widgets"},
		Text:           "About us: we make zorbs.\n\n\tYour role: you polish zorbs.",
	}
	want := `Title: Zorb Engineer
Company: Examplo Compute
Location: Example City
Employment type: Full-time
Departments: Zorbs, Widgets

Job text:
About us: we make zorbs. Your role: you polish zorbs.`
	if got := formatCheckMessage(job); got != want {
		t.Errorf("message =\n%s\nwant\n%s", got, want)
	}

	job.Location, job.EmploymentType, job.Departments = "", "", nil
	for _, want := range []string{"Location: unknown", "Employment type: unknown", "Departments: unknown"} {
		if got := formatCheckMessage(job); !strings.Contains(got, want) {
			t.Errorf("message lacks %q:\n%s", want, got)
		}
	}

	job.Text = strings.Repeat("岗", maxCheckTextLength+1) // cut in characters, not in bytes
	if got, want := formatCheckMessage(job), "Job text:\n"+strings.Repeat("岗", maxCheckTextLength); !strings.HasSuffix(got, want) {
		t.Errorf("a long text is not cut after %d characters", maxCheckTextLength)
	}
}

// The stage hands the checker every field the message needs.
func TestRelevance_TheCheckerIsGivenTheJob(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	if _, err := db.Exec(`UPDATE jobs SET departments = '["Zorbs"]' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	checker := newFakeChecker()
	captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(checker, newFakeScorer()), scoreNow)

	want := []string{scoreCompanyName, scoreTitleOf(1), scoreJobLocation, scoreJobEmploymentType, "Zorbs", scoreJobText}
	job := checker.calls[0]
	if got := []string{job.Company, job.Title, job.Location, job.EmploymentType, strings.Join(job.Departments, ","), job.Text}; !slices.Equal(got, want) {
		t.Errorf("job =\n%q\nwant\n%q", got, want)
	}
}

// ---------------------------------------------------------------------------
// 8. The real checker: what it sends
// ---------------------------------------------------------------------------

// testCheckProfile is the private profile these tests send. Made up.
const testCheckProfile = "Wants to polish zorbs."

// checkedJob is the job these tests send.
var checkedJob = JobToCheck{Company: "Examplo Compute", Title: "Zorb Engineer", Text: "Your role: you polish zorbs."} // made up

// newRealChecker builds the real checker with testCheckProfile.
func newRealChecker(t *testing.T, model string) RelevanceChecker {
	t.Helper()
	path := filepath.Join(t.TempDir(), "score-profile.md")
	if err := os.WriteFile(path, []byte(testCheckProfile+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	checker, err := NewAnthropicRelevanceChecker(model, path)
	if err != nil {
		t.Fatal(err)
	}
	return checker
}

func TestRealChecker_Request(t *testing.T) {
	api := newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(answer map[string]any) {
		answer["model"] = "claude-haiku-5-5"
		answer["content"] = []any{textBlock(answerDropped)}
	}))

	answer, err := newRealChecker(t, "").CheckRelevance(context.Background(), checkedJob)
	if err != nil {
		t.Fatalf("CheckRelevance: %v", err)
	}

	if answer.Text != answerDropped || answer.Model != "claude-haiku-5-5" || answer.PromptVersion != "relevance-v5-"+profileHash(testCheckProfile) {
		t.Errorf("answer = %+v, want the text, the model and the prompt version", answer)
	}
	request := api.lastSentRequest(t)
	if request.Model != "claude-haiku-5-5" || request.OutputConfig.Effort != "medium" {
		t.Errorf("model %q, effort %q, want the defaults claude-haiku-5-5 and medium", request.Model, request.OutputConfig.Effort)
	}
	if len(request.System) != 1 || request.System[0].CacheControl.Type != "ephemeral" ||
		request.systemText() != relevancePrompt+"\n<profile>\nWants to polish zorbs.\n</profile>\n" {
		t.Errorf("system = %+v, want one block with the cache mark: the instructions, then the profile", request.System)
	}
	if got := request.userText(); got != formatCheckMessage(checkedJob) {
		t.Errorf("user message = %q, want %q", got, formatCheckMessage(checkedJob))
	}
	// Haiku has no refusal fallback on the API's side: the API would reject the field.
	if request.Fallbacks != nil || strings.Contains(strings.Join(api.lastHeader().Values("anthropic-beta"), ","), "fallback") {
		t.Errorf("fallbacks = %s, want none", request.Fallbacks)
	}

	var schema struct {
		Properties map[string]struct {
			Type        string
			Description string
			Enum        []string
		}
		Required []string
	}
	if err := json.Unmarshal(request.OutputConfig.Format.Schema, &schema); err != nil {
		t.Fatal(err)
	}
	fields := []string{"work", "skills", "role", "level", "place", "deal_breaker"}
	for _, name := range []string{"skills", "role", "level", "place"} {
		if field := schema.Properties[name]; field.Type != "integer" || field.Description != "0 to 10" {
			t.Errorf("%s has the type %q and the description %q, want integer and 0 to 10", name, field.Type, field.Description)
		}
	}
	if !slices.Equal(schema.Properties["deal_breaker"].Enum, []string{"yes", "no"}) || !slices.Equal(schema.Required, fields) {
		t.Errorf("schema = %s, want deal_breaker yes or no, and every field required", request.OutputConfig.Format.Schema)
	}
	// The model writes the fields in this order.
	for i := 1; i < len(fields); i++ {
		if schemaText := string(request.OutputConfig.Format.Schema); strings.Index(schemaText, `"`+fields[i-1]+`"`) > strings.Index(schemaText, `"`+fields[i]+`"`) {
			t.Errorf("schema has %s before %s: %s", fields[i], fields[i-1], schemaText)
		}
	}
}

func TestRealChecker_ModelFromTheConfigAndErrors(t *testing.T) {
	t.Run("the model of the config is asked", func(t *testing.T) {
		api := newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(map[string]any) {}))
		if _, err := newRealChecker(t, "claude-made-up-9").CheckRelevance(context.Background(), checkedJob); err != nil {
			t.Fatal(err)
		}
		if got := api.lastSentRequest(t).Model; got != "claude-made-up-9" {
			t.Errorf("model = %q, want claude-made-up-9", got)
		}
	})
	t.Run("a wrong API key is systemic", func(t *testing.T) {
		newFakeAnthropicAPI(t, http.StatusUnauthorized, []byte(`{"type":"error","error":{"type":"made_up_error","message":"made up"}}`))
		if _, err := newRealChecker(t, "").CheckRelevance(context.Background(), checkedJob); !errors.Is(err, ErrScoreSystemic) {
			t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
		}
	})
	t.Run("a missing or empty profile is an error that names the file", func(t *testing.T) {
		emptyPath := filepath.Join(t.TempDir(), "empty.md")
		if err := os.WriteFile(emptyPath, []byte(" \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{emptyPath, filepath.Join(t.TempDir(), "missing.md")} {
			if _, err := NewAnthropicRelevanceChecker("", path); err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("err = %v, want one that names %s", err, path)
			}
		}
	})
}

// The model declines job 1, as it did with a real job in the defence
// industry; Haiku has no other model to fall back to. The job keeps waiting,
// and job 2 is checked and scored.
func TestRealChecker_ARefusalIsAFailedCheckOfThatJobOnly(t *testing.T) {
	refusal := fakeAnswerWith(t, func(answer map[string]any) {
		answer["stop_reason"], answer["content"] = "refusal", []any{}
	})
	kept := fakeAnswerWith(t, func(answer map[string]any) { answer["content"] = []any{textBlock(answerKept)} })
	startFakeAnthropicAPI(t, func(w http.ResponseWriter, r *http.Request) {
		request, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("fake API: read request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(request), scoreTitleOf(1)) {
			w.Write(refusal)
			return
		}
		w.Write(kept)
	})
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	scorer := newFakeScorer()
	captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(newRealChecker(t, ""), scorer), scoreNow)

	refused := getRelevanceRow(t, db, ids[0])
	if !strings.Contains(refused.Error, "refused") {
		t.Errorf("error = %q, want it to say that the model refused", refused.Error)
	}
	refused.Error = ""
	wantRelevanceRow(t, "job 1", refused, relevanceRow{State: "detailed", Failures: 1})
	wantRelevanceRow(t, "job 2", getRelevanceRow(t, db, ids[1]), relevanceRow{State: "scored", Verdict: "kept", Score: predicted(7.9)})
	wantCallsInOrder(t, scorer, 2)
}

// relevanceRequestHashes pins what one relevancePromptPrefix stands for,
// like scoreRequestHashes: edited relevance_v5.md or checkSchema?
// Raise the prefix and add a line here; never change a line.
var relevanceRequestHashes = map[string]scoreRequestHash{
	"relevance-v5-": {prompt: "f58e86236116d5db2c1456f61225758701817401069dbc5d817044a1bf4b7fef",
		schema: "68bf6f7db0741ba02c8cfeb3bdae42f877071ae246ab5c29d10ae6a432aafb14"},
}

func TestRelevanceRequest_EditNeedsANewPromptVersion(t *testing.T) {
	schemaJSON, err := json.Marshal(checkSchema)
	if err != nil {
		t.Fatal(err)
	}
	hashOf := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	got := scoreRequestHash{prompt: hashOf([]byte(relevancePrompt)), schema: hashOf(schemaJSON)}
	if want := relevanceRequestHashes[relevancePromptPrefix]; got != want {
		t.Errorf("relevance_v5.md and checkSchema have the hashes\n  %+v\nbut %q is pinned to\n  %+v\n"+
			"raise relevancePromptPrefix in relevance.go and add the new prefix and hashes to relevanceRequestHashes", got, relevancePromptPrefix, want)
	}
}
