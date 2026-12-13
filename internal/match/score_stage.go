package match

// The scoring stage (issue #28): each job in state 'detailed' goes to a
// Scorer once; the stage checks the answer and saves it in scores. The
// rules and their tests are at the top of score_test.go.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gogetjob/internal/util"
)

// maxScoreAttempts is how many failed calls a job gets. After that the
// stage leaves it 'detailed' and counts it as stuck, until its content
// changes (the upsert then sets attempts back to 0).
const maxScoreAttempts = 3

// Defaults of the score.* keys in config.yaml, used when the file sets none.
const (
	DefaultScoreMaxPerRun      = 25                // scoring calls in one run
	DefaultScoreMaxPerDay      = 150               // scoring calls in scoreDay, failed ones included
	DefaultScoreRequestTimeout = 120 * time.Second // one call: the model thinks before it answers
	DefaultScoreWorkers        = 2                 // calls running at the same time
)

// DefaultScoreWeights are the weights of overall when config.yaml sets none.
var DefaultScoreWeights = ScoreWeights{TechFit: 0.40, RoleFit: 0.25, SeniorityFit: 0.20, LocationFit: 0.15}

// scoreDay is the window of the cap per day: it counts the calls of the
// last 24 hours (see allowedCalls), not the calls since midnight.
const scoreDay = 24 * time.Hour

// A category score must be in this range. The schema cannot say so
// (structured outputs ignore minimum and maximum), so decodeJobScore checks.
const (
	minCategoryScore = 0
	maxCategoryScore = 10
)

// maxScoreTextLength is the longest job text, in characters, that the
// stage sends to the scorer (#39). About 50 000 tokens: the longest real
// job texts are 10 to 20 times shorter, and one call stays at about
// $0.10 of input on Sonnet. A longer text is an error for its job, without
// a call. The API would reject a text over the model's context with a 400,
// and every 400 stops the run (sortAPIError).
const maxScoreTextLength = 200_000

// errJobTextTooLong: the job text is over maxScoreTextLength, so the stage
// made no call. An error for the job, but no call for the cap per day.
var errJobTextTooLong = errors.New("job text too long")

// A job in a place where the owner cannot work gets at most this overall,
// so it never ranks above a job he can take (computeOverall).
const (
	locationNotEligible   = "not_eligible" // a JobScore.LocationVerdict
	notEligibleMaxOverall = 3.0
)

// Scorer scores one job. anthropicClient is the real one (#39); the tests
// use a fake (score_fake_test.go). An error that wraps ErrScoreSystemic
// would hit every job the same way: the stage stops the run. Any other
// error is for this job only.
type Scorer interface {
	Score(ctx context.Context, job JobToScore) (ScoreAnswer, error)
}

// JobToScore is what the scorer is given about one job: everything the
// model reads.
type JobToScore struct {
	Company        string // companies.name
	Title          string // jobs.title
	Location       string // jobs.location; "" = unknown
	EmploymentType string // jobs.employment_type; "" = unknown
	Hidden         bool   // the company hid the job from its public board (jobs.is_listed = 0)
	Text           string // jobs.description: every quote must come from it
}

// ScoreAnswer is what the scorer returns when the call worked. The stage
// decodes and checks Text itself, so every check is in one place. Each
// field goes into the scores row.
type ScoreAnswer struct {
	Text          string // the model's answer, JSON in scoreSchema → result_json
	Model         string // the model that really answered, e.g. "claude-sonnet-5-5" → model
	PromptVersion string // e.g. "score-v1-3fa2c9e1", see promptVersion → prompt_version
	InputTokens   int64  // every input token: not cached + written to the cache + read from it → input_tokens
	CachedTokens  int64  // input tokens read from the prompt cache → cached_tokens
	OutputTokens  int64  // tokens the model wrote, thinking included → output_tokens
}

// ScoreConfig is what the scoring stage needs for one run: the scorer, as
// DetailConfig holds the sources, and the score.* keys of config.yaml. The
// two caps guard the money: a bug that sends the same jobs again and again
// still makes only so many calls.
type ScoreConfig struct {
	Scorer         Scorer        // who scores; nil = no API key: the stage logs one line and does nothing
	MaxPerRun      int           // most scoring calls in one run; 0 = none
	MaxPerDay      int           // most scoring calls in scoreDay, failed ones included
	RequestTimeout time.Duration // deadline of one call; must be > 0
	Workers        int           // most calls running at the same time; below 1 means 1
	Weights        ScoreWeights  // how much each category counts in overall
	BoostWords     []string      // words that move a job up the queue (#40); none = newest first
}

// ScoreWeights says how much each category counts in overall
// (config.yaml: score.weights). When the four add up to 1, overall stays
// in 0 to 10. Changing a weight needs no new call: overall is computed in Go.
type ScoreWeights struct {
	TechFit      float64 `yaml:"tech_fit"`      // weight of tech_fit, e.g. 0.40
	RoleFit      float64 `yaml:"role_fit"`      // weight of role_fit, e.g. 0.25
	SeniorityFit float64 `yaml:"seniority_fit"` // weight of seniority_fit, e.g. 0.20
	LocationFit  float64 `yaml:"location_fit"`  // weight of location_fit, e.g. 0.15
}

// detailedJob is one job waiting in state 'detailed', with what the
// scorer reads about it.
type detailedJob struct {
	ID       int64      // jobs.id
	Attempts int        // failed calls so far; always < maxScoreAttempts
	Rank     int        // rankJob: a higher rank is scored first
	Input    JobToScore // what the scorer is given
}

// checkedAnswer is a scorer's answer that passed every check, ready to save.
type checkedAnswer struct {
	Score         JobScore    // decoded; quotes and red flags not backed by the job text are removed
	QuotesRemoved int         // how many quotes were removed, a dropped red flag counts as one
	Overall       float64     // computed in Go (computeOverall)
	Answer        ScoreAnswer // as the scorer returned it: text, model, prompt version, tokens
}

// scoreCounts are the numbers of the summary log line that the writer
// counts (see RunScore). Tokens are those of the saved answers only.
type scoreCounts struct {
	scored        int
	failed        int
	quotesRemoved int // of the saved answers
	tokensIn      int64
	tokensCached  int64
	tokensOut     int64
}

// scoreOutcome is what a worker sends the writer about one job.
type scoreOutcome struct {
	job     detailedJob
	checked checkedAnswer // the answer; only when err is nil
	err     error         // the call failed, or the answer failed a check
	cutOff  bool          // err came from the stop, not from the job
}

// scoreJobs scores the jobs with cfg.Workers workers. A worker only calls
// the scorer and checks the answer (scoreOneJob). One goroutine, the
// writer, saves every outcome and counts it, so no variable is shared:
//
//	work: all jobs ──▶ worker 1 ──┐
//	              ──▶ worker 2 ──┴──▶ outcomes ──▶ writer (saveOutcome, counts)
//
// With one worker the calls go in the order given.
//
// The stop: a systemic error (pulled by the worker that sees it, at once),
// a database error (pulled by the writer) or the end of ctx cancels
// stopCtx. Then no call starts: the workers take the jobs left without
// calling. A call still running is cut off, because its deadline is made
// from stopCtx; that costs its job no attempt. What the writer still saves
// is in writeOutcomes. The counts are returned in every case: the summary
// line shows what was done.
//
// "No call starts after a systemic error" means: after the worker that got
// it calls stop(). Between the scorer returning that error and stop(),
// another worker may pass its check and start a call. No lock can close
// that gap, as the stage learns of the error only when Score returns; it
// is far shorter than a call.
func scoreJobs(ctx context.Context, db *sql.DB, jobs []detailedJob, cfg ScoreConfig, changedAt string) (scoreCounts, error) {
	stopCtx, stop := context.WithCancel(ctx)
	defer stop()

	// Room for every job (at most the cap per run), so filling it never waits.
	work := make(chan detailedJob, len(jobs))
	for _, job := range jobs {
		work <- job
	}
	close(work)

	outcomes := make(chan scoreOutcome)
	var wg sync.WaitGroup
	for range max(1, cfg.Workers) {
		wg.Go(func() {
			for job := range work {
				if stopCtx.Err() != nil {
					continue // stopped: take the job, call nothing (return would leave jobs in work)
				}
				checked, err := scoreOneJob(stopCtx, job, cfg)
				cutOff := err != nil && stopCtx.Err() != nil // asked before this worker's own stop below
				if errors.Is(err, ErrScoreSystemic) {
					stop() // at once: before any worker starts another call
				}
				outcomes <- scoreOutcome{job: job, checked: checked, err: err, cutOff: cutOff}
			}
		})
	}
	// The closer: once every worker is done, the writer's loop ends.
	go func() {
		wg.Wait()
		close(outcomes)
	}()

	return writeOutcomes(ctx, db, outcomes, stop, changedAt)
}

// writeOutcomes is the writer: the only goroutine that writes to the
// database and counts. It reads every outcome until the channel closes, so
// no worker waits forever to send. After an error that stops the run it
// calls stop, and then:
//
//	a systemic error → goes on saving: an answer that already came back is
//	                   paid for, and the next run would pay for it again
//	a database error → saves nothing more
//
// It returns the first error that stopped the run.
func writeOutcomes(ctx context.Context, db *sql.DB, outcomes <-chan scoreOutcome, stop context.CancelFunc, changedAt string) (scoreCounts, error) {
	var counts scoreCounts
	var stopErr error
	hasWriteFailed := false
	for outcome := range outcomes {
		if hasWriteFailed {
			continue // read on, so every worker can finish
		}
		err := saveOutcome(ctx, db, outcome, &counts, changedAt)
		if err == nil {
			continue
		}
		stop() // no new call (a systemic error has pulled it already)
		if stopErr == nil {
			stopErr = err // the first reason is the one the poll shows
		}
		if !errors.Is(err, ErrScoreSystemic) {
			hasWriteFailed = true
		}
	}
	if stopErr == nil && ctx.Err() != nil {
		// The run was cancelled (cron kill, Ctrl-C); its cut-off calls blamed no job.
		stopErr = fmt.Errorf("score: stopped: %w", ctx.Err())
	}
	return counts, stopErr
}

// saveOutcome saves what a worker sent about one job, and counts it. The
// first line that fits wins:
//
//	a systemic error (ErrScoreSystemic)  → row unchanged, the run stops
//	the call was cut off by the stop      → row unchanged
//	the call failed, or the answer failed a check → stays 'detailed',
//	                                        attempts + 1, error saved,
//	                                        one unscored_calls row
//	answer passes the checks → state 'scored', one new scores row
//	answer passes, but the job is no longer 'detailed' → one unscored_calls
//	                                        row, nothing else
//
// It returns an error only when the run must stop: then the error says
// why, and RunScore returns it, so the poll shows it. A database error
// stops the run too. A systemic error from another job does not keep an
// answer that came back from being saved (see writeOutcomes).
func saveOutcome(ctx context.Context, db *sql.DB, outcome scoreOutcome, counts *scoreCounts, changedAt string) error {
	job, err := outcome.job, outcome.err

	// The special error first: errors.Is also sees it inside a wrapped error.
	switch {
	case errors.Is(err, ErrScoreSystemic):
		// Every job would fail the same way: nothing is this job's fault.
		return fmt.Errorf("score: stopped at job %d: %w", job.ID, err)
	case outcome.cutOff:
		// The run stopped during the call (another job's systemic error, or
		// the run was cancelled), not just the call's own deadline: not this
		// job's fault, so no attempt is counted.
		return nil
	case err != nil:
		if err := saveScoreFailure(ctx, db, job.ID, err, changedAt); err != nil {
			return err
		}
		counts.failed++
		log.Printf("match: score failed job=%d attempt=%d of %d: %v", job.ID, job.Attempts+1, maxScoreAttempts, err)
	default:
		saved, err := saveScore(ctx, db, job.ID, outcome.checked, changedAt)
		if err != nil {
			return err
		}
		if !saved {
			if err := saveUnscoredCall(ctx, db, job.ID, changedAt); err != nil {
				return err
			}
			log.Printf("match: score skip job=%d: its state changed since the load; not saved, the call still counts for the cap per day", job.ID)
			return nil
		}
		counts.scored++
		counts.quotesRemoved += outcome.checked.QuotesRemoved
		counts.tokensIn += outcome.checked.Answer.InputTokens
		counts.tokensCached += outcome.checked.Answer.CachedTokens
		counts.tokensOut += outcome.checked.Answer.OutputTokens
	}
	return nil
}

// countDetailedJobs counts the listed jobs in state 'detailed', in two
// groups: ready for a call (attempts < maxScoreAttempts) and stuck. The
// stuck ones are never loaded, so they need a count of their own.
func countDetailedJobs(ctx context.Context, db *sql.DB) (ready, stuck int, err error) {
	err = db.QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (WHERE a.attempts < ?),
		       COUNT(*) FILTER (WHERE a.attempts >= ?)
		FROM applications a
		JOIN jobs j ON j.id = a.job_id
		WHERE a.state = ?
		  AND j.delisted_at IS NULL`,
		maxScoreAttempts, maxScoreAttempts, stateDetailed).Scan(&ready, &stuck)
	if err != nil {
		return 0, 0, fmt.Errorf("score: count detailed jobs: %w", err)
	}
	return ready, stuck, nil
}

// allowedCalls is how many scoring calls this run may make: the smaller of
// the cap per run and what is left of the cap per day, never below 0.
//
//	140 calls in the last 24 h · caps 25 and 150 → min(25, 150 − 140) = 10
//	140 calls · the cap per day lowered to 100   → min(25, −40) → 0
//
// The calls of the last 24 h are counted from rows that are only added,
// one for each counted call:
//
//	a saved answer → scores (created_at)
//	any other call → unscored_calls (called_at, see saveUnscoredCall)
//
// Not from applications.attempts: a success or a content change sets it
// back to 0. A call with a systemic error, or cut off by the stop, leaves
// no row and is not counted.
// Never below 0: loadDetailedJobs cuts its list to this number.
func allowedCalls(ctx context.Context, db *sql.DB, cfg ScoreConfig, now time.Time) (int, error) {
	// All times are UTC RFC 3339 text, so they compare correctly as strings.
	since := now.Add(-scoreDay).UTC().Format(time.RFC3339)
	var callsToday int
	if err := db.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*)
		        FROM scores
		        WHERE created_at > ?)
		     + (SELECT COUNT(*)
		        FROM unscored_calls
		        WHERE called_at > ?)`,
		since, since).Scan(&callsToday); err != nil {
		return 0, fmt.Errorf("score: count the calls of the last 24 h: %w", err)
	}
	return max(0, min(cfg.MaxPerRun, cfg.MaxPerDay-callsToday)), nil
}

// loadDetailedJobs returns at most limit listed jobs in state 'detailed'
// that are not stuck: highest rank first (rankJob), then newest first. A
// delisted job is left alone: nobody can apply to it. A hidden job
// (is_listed = 0) is loaded like any other.
//
// Every waiting job is read and ranked before the cut to limit: a LIMIT in
// SQL would rank only the newest ones.
func loadDetailedJobs(ctx context.Context, db *sql.DB, limit int, boostWords []string) ([]detailedJob, error) {
	if limit == 0 {
		return nil, nil // no call is allowed (a cap is used up): read nothing
	}
	// COALESCE: a NULL location, employment type or description is
	// missing data, read as "".
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, a.attempts, c.name, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''),
		       j.is_listed = 0, COALESCE(j.description, ''), COALESCE(j.departments, '')
		FROM applications a
		JOIN jobs j      ON j.id = a.job_id
		JOIN companies c ON c.id = j.company_id
		WHERE a.state = ?
		  AND j.delisted_at IS NULL
		  AND a.attempts < ?
		ORDER BY j.first_seen_at DESC, j.id DESC`, stateDetailed, maxScoreAttempts)
	if err != nil {
		return nil, fmt.Errorf("score: load detailed jobs: %w", err)
	}
	defer rows.Close()

	var jobs []detailedJob
	for rows.Next() {
		var job detailedJob
		var departmentsJSON string // e.g. ["Example Team"]; "" = NULL
		if err := rows.Scan(&job.ID, &job.Attempts, &job.Input.Company, &job.Input.Title, &job.Input.Location,
			&job.Input.EmploymentType, &job.Input.Hidden, &job.Input.Text, &departmentsJSON); err != nil {
			return nil, fmt.Errorf("score: load detailed jobs: scan: %w", err)
		}
		// Unreadable departments are missing data: nil. No log line here, it
		// would come on every poll; loadNewJobs has logged it once.
		departments, _ := util.DecodeList(departmentsJSON)
		job.Rank = rankJob(job.Input.Title, departments, boostWords)
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("score: load detailed jobs: %w", err)
	}

	// Stable: equal ranks keep the order of the query, newest first.
	slices.SortStableFunc(jobs, func(a, b detailedJob) int { return cmp.Compare(b.Rank, a.Rank) })
	return jobs[:min(limit, len(jobs))], nil
}

// scoreOneJob calls the scorer for one job, with a deadline of its own, and
// checks the answer. It touches no database. An answer that fails a check
// is an error for this job, like a failed call. It is a function of its own
// so that defer cancel() runs after each call, not at the end of the run.
func scoreOneJob(ctx context.Context, job detailedJob, cfg ScoreConfig) (checkedAnswer, error) {
	// A text over the limit is never sent: an error for this job, no call.
	if length := utf8.RuneCountInString(job.Input.Text); length > maxScoreTextLength {
		return checkedAnswer{}, fmt.Errorf("%w: %d characters, the limit is %d: not sent to the scorer", errJobTextTooLong, length, maxScoreTextLength)
	}

	callCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer cancel()

	answer, err := cfg.Scorer.Score(callCtx, job.Input)
	if err != nil {
		return checkedAnswer{}, err
	}
	return checkAnswer(answer, job.Input.Text, cfg.Weights)
}

// checkAnswer decodes the scorer's answer (decodeJobScore), removes the
// quotes that are not in the job text (keepFoundQuotes, keepFoundRedFlags)
// and computes overall. A decode error is an error for this job; a removed
// quote is not.
func checkAnswer(answer ScoreAnswer, jobText string, weights ScoreWeights) (checkedAnswer, error) {
	score, err := decodeJobScore(answer.Text)
	if err != nil {
		return checkedAnswer{}, err
	}

	// Pointers, so the loop changes the categories inside score, not copies.
	categories := &score.Categories
	quotesRemoved := 0
	for _, category := range []*CriterionScore{&categories.TechFit, &categories.RoleFit, &categories.SeniorityFit, &categories.LocationFit} {
		var removed int
		category.Evidence, removed = keepFoundQuotes(category.Evidence, jobText)
		quotesRemoved += removed
	}
	var flagsRemoved int
	score.RedFlags, flagsRemoved = keepFoundRedFlags(score.RedFlags, jobText)
	quotesRemoved += flagsRemoved

	return checkedAnswer{
		Score:         score,
		QuotesRemoved: quotesRemoved,
		Overall:       computeOverall(score, weights),
		Answer:        answer,
	}, nil
}

// decodeJobScore turns the model's answer text into a JobScore. An answer
// that does not parse, a missing score or a score outside 0 to 10 is an
// error. The error names the category: it lands in applications.error.
func decodeJobScore(text string) (JobScore, error) {
	var score JobScore
	if err := json.Unmarshal([]byte(text), &score); err != nil {
		return JobScore{}, fmt.Errorf("decode the answer: %w", err)
	}

	// A missing key decodes as 0 without an error, and 0 passes the range
	// check. So read the four scores again as pointers: nil = no key.
	var scoresOnly struct {
		Categories map[string]struct {
			Score *int `json:"score"`
		} `json:"categories"`
	}
	if err := json.Unmarshal([]byte(text), &scoresOnly); err != nil {
		return JobScore{}, fmt.Errorf("decode the answer: %w", err)
	}

	categories := []struct {
		name  string
		score int
	}{
		{"tech_fit", score.Categories.TechFit.Score},
		{"role_fit", score.Categories.RoleFit.Score},
		{"seniority_fit", score.Categories.SeniorityFit.Score},
		{"location_fit", score.Categories.LocationFit.Score},
	}
	for _, category := range categories {
		if scoresOnly.Categories[category.name].Score == nil {
			return JobScore{}, fmt.Errorf("%s: the answer has no score", category.name)
		}
		if category.score < minCategoryScore || category.score > maxCategoryScore {
			return JobScore{}, fmt.Errorf("%s: score %d is not in %d to %d",
				category.name, category.score, minCategoryScore, maxCategoryScore)
		}
	}
	return score, nil
}

// keepFoundQuotes keeps the quotes that stand in jobText and counts the
// others: the model invented them. White space does not count, so a line
// break in the job text matches a space in the quote:
//
//	quote "the network fabric and the job scheduler"
//	text  "You tune the network fabric\nand the job scheduler."  → kept
//
// An empty quote backs nothing: it is removed and counted too.
func keepFoundQuotes(quotes []string, jobText string) (kept []string, removed int) {
	text := collapseSpaces(jobText)
	kept = make([]string, 0, len(quotes)) // "[]" in JSON, not "null", when none is kept
	for _, quote := range quotes {
		words := collapseSpaces(quote)
		if words == "" || !strings.Contains(text, words) {
			removed++
			continue
		}
		kept = append(kept, quote)
	}
	return kept, removed
}

// keepFoundRedFlags keeps the red flags whose quote stands in jobText, by
// the rule of keepFoundQuotes, and counts the others. A red flag stands on
// its one quote, so an invented quote drops the whole flag.
func keepFoundRedFlags(flags []RedFlag, jobText string) (kept []RedFlag, removed int) {
	kept = make([]RedFlag, 0, len(flags)) // "[]" in JSON, not "null", when none is kept
	for _, flag := range flags {
		if _, invented := keepFoundQuotes([]string{flag.Evidence}, jobText); invented > 0 {
			removed++
			continue
		}
		kept = append(kept, flag)
	}
	return kept, removed
}

// collapseSpaces turns every run of white space (spaces, tabs, line breaks)
// into one space and trims both ends: " GPU\n\tclusters " → "GPU clusters".
func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// computeOverall is the number the jobs are sorted by: the sum of weight ×
// score over the four categories. The model never sends it. A job the
// owner cannot take ("not_eligible") is capped at notEligibleMaxOverall:
//
//	scores 9, 9, 7, 1 · weights 0.40, 0.25, 0.20, 0.15 → 7.4
//	the same, location verdict "not_eligible"         → 3
//
// Not rounded: the web UI chooses how many digits to show.
func computeOverall(score JobScore, weights ScoreWeights) float64 {
	categories := score.Categories
	// Go never mixes int and float64 by itself: each score is converted.
	overall := weights.TechFit*float64(categories.TechFit.Score) +
		weights.RoleFit*float64(categories.RoleFit.Score) +
		weights.SeniorityFit*float64(categories.SeniorityFit.Score) +
		weights.LocationFit*float64(categories.LocationFit.Score)

	if score.LocationVerdict == locationNotEligible {
		overall = min(overall, notEligibleMaxOverall)
	}
	return overall
}

// saveScore saves a checked answer: state 'scored' and one new scores row,
// together in one small transaction, opened only after the call has
// answered. Old scores rows of the job stay as history. saved is false when
// the job is no longer 'detailed' (it changed since the load): then nothing
// is written.
func saveScore(ctx context.Context, db *sql.DB, jobID int64, checked checkedAnswer, changedAt string) (saved bool, err error) {
	// categories = the answer's "categories" object, invented quotes removed.
	categories, err := json.Marshal(checked.Score.Categories)
	if err != nil {
		return false, fmt.Errorf("score: save job %d: categories: %w", jobID, err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("score: save job %d: begin: %w", jobID, err)
	}
	defer tx.Rollback() // does nothing after a successful Commit

	// 1. State first. "AND state = stateDetailed": never overwrite a state
	// set since the load. A success clears the failures before it.
	result, err := tx.ExecContext(ctx, `
		UPDATE applications
		SET state = ?, state_changed_at = ?, attempts = 0, error = NULL
		WHERE job_id = ? AND state = ?`,
		stateScored, changedAt, jobID, stateDetailed)
	if err != nil {
		return false, fmt.Errorf("score: save job %d: state: %w", jobID, err)
	}
	movedRows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("score: save job %d: state: %w", jobID, err)
	}
	if movedRows == 0 {
		return false, nil // the deferred Rollback ends the transaction
	}

	// 2. The scores row. result_json is the answer as the model sent it,
	// invented quotes included: they show what the model did. A nil salary
	// text is stored as NULL.
	answer := checked.Answer
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO scores (job_id, overall, categories, reasoning, salary_estimate, model, prompt_version,
		                    created_at, result_json, input_tokens, cached_tokens, output_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		jobID, checked.Overall, string(categories), checked.Score.Summary, checked.Score.Salary.Text,
		answer.Model, answer.PromptVersion, changedAt, answer.Text,
		answer.InputTokens, answer.CachedTokens, answer.OutputTokens); err != nil {
		return false, fmt.Errorf("score: save job %d: scores row: %w", jobID, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("score: save job %d: commit: %w", jobID, err)
	}
	return true, nil
}

// saveScoreFailure records one failed call, or an answer that failed a
// check: the call (saveUnscoredCall), and on the job's row attempts + 1,
// the error and last_failed_at. The job stays 'detailed' and
// state_changed_at stays: nothing about its state changed. At
// maxScoreAttempts the job is no longer loaded: it is stuck.
func saveScoreFailure(ctx context.Context, db *sql.DB, jobID int64, jobErr error, failedAt string) error {
	// First: the call was made, whatever has happened to the job since.
	// A text over the limit was never sent: no call to count.
	if !errors.Is(jobErr, errJobTextTooLong) {
		if err := saveUnscoredCall(ctx, db, jobID, failedAt); err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, `
		UPDATE applications
		SET attempts = attempts + 1, error = ?, last_failed_at = ?
		WHERE job_id = ? AND state = ?`,
		jobErr.Error(), failedAt, jobID, stateDetailed)
	if err != nil {
		return fmt.Errorf("score: save failure of job %d: %w", jobID, err)
	}
	return nil
}

// saveUnscoredCall adds one unscored_calls row: a call that made no scores
// row, so that the cap per day still counts it (allowedCalls).
func saveUnscoredCall(ctx context.Context, db *sql.DB, jobID int64, calledAt string) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO unscored_calls (job_id, called_at)
		VALUES (?, ?)`,
		jobID, calledAt)
	if err != nil {
		return fmt.Errorf("score: save call of job %d: %w", jobID, err)
	}
	return nil
}
