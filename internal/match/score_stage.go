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
	"regexp"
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
	DefaultScoreKeepCallsDays  = 30                // days a score_calls row is kept (#58)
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

// minAnswerTextLength is the shortest summary or reason, in characters, of
// an answer that is not broken (checkNotBroken). The shortest good one in
// the first 1,150 answers had 40; broken ones are empty, "x" or
// "placeholder" (#64).
const minAnswerTextLength = 20

// Two values of JobScore.LocationVerdict that the checks ask for.
const (
	locationEligible    = "eligible"
	locationNotEligible = "not_eligible"
)

// A job that isRuledOut gets at most this overall, so it stays below the
// alert line (computeOverall; notify.min_overall, default 6).
const ruledOutMaxOverall = 3.0

// ruledOutMaxSeniorityFit: a seniority_fit this low means a level the
// profile rules out. score_v1.md tells the model so: change both together.
const ruledOutMaxSeniorityFit = 2

// Scorer scores one job. anthropicClient is the real one (#39); the tests
// use a fake (score_fake_test.go). An error that wraps ErrScoreSystemic
// would hit every job the same way: the stage stops the run. Any other
// error is for this job only. With an error too, Score returns what it
// knows about the call (ScoreAnswer), for its score_calls row (#58).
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

// ScoreAnswer is what the scorer returns about one call. When the call
// worked, the stage decodes and checks Text itself, so every check is in
// one place, and the fields go into the scores row. With an error, it
// holds what came back: the request's facts always, the answer's when one
// came (a refusal, a cut-off answer). Every field goes into score_calls.
type ScoreAnswer struct {
	Text          string         // the model's answer, JSON in scoreSchema → result_json; "" = none came
	Model         string         // the model that really answered, e.g. "claude-sonnet-5-5" → model
	PromptVersion string         // e.g. "score-v5-3fa2c9e1", see promptVersion → prompt_version
	InputTokens   int64          // every input token: not cached + written to the cache + read from it → input_tokens
	CachedTokens  int64          // input tokens read from the prompt cache → cached_tokens
	OutputTokens  int64          // tokens the model wrote, thinking included → output_tokens
	Facts         ScoreCallFacts // what only score_calls and score_prompts keep (#58)
}

// ScoreCallFacts are the facts of one call that only score_calls and
// score_prompts keep (#58), and the thinking summary the debug run prints.
// "" or 0 = unknown, or no answer came.
type ScoreCallFacts struct {
	SystemPrompt     string // the whole system prompt → score_prompts, once per prompt version
	UserMessage      string // the exact user message sent (formatJobMessage)
	RequestedModel   string // the model asked for: score.model or the default
	Effort           string // score.effort or the default, e.g. "low"
	MaxTokens        int64  // the request's max_tokens
	StopReason       string // why the model stopped, e.g. "end_turn", "max_tokens", "refusal"
	RefusalCategory  string // stop_details.category of a refusal, e.g. "cyber"
	MessageID        string // the answer's id, e.g. "msg_01…"
	RequestID        string // the request-id header of the API's last answer, e.g. "req_01…"
	CacheWriteTokens int64  // input tokens written to the prompt cache
	ThinkingSummary  string // the model's thinking, summarized: printed by the debug run, not stored
}

// hasArrived reports whether the model answered at all, also with a refusal
// or a broken answer. False: a network error, a timeout or an API error.
func (answer ScoreAnswer) hasArrived() bool {
	return answer.Model != ""
}

// uncachedInputTokens are the input tokens neither written to the cache
// nor read from it: score_calls.input_tokens, as the API counts them.
func (answer ScoreAnswer) uncachedInputTokens() int64 {
	return answer.InputTokens - answer.Facts.CacheWriteTokens - answer.CachedTokens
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
	KeepCallsDays  int           // score_calls rows older than this many days are deleted at the start; 0 = keep forever

	Relevance RelevanceConfig // the relevance check before the scoring calls (#69)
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
	ID                int64      // jobs.id
	Attempts          int        // failed calls so far; always < maxScoreAttempts
	RelevanceAttempts int        // failed relevance checks so far
	PredictedScore    float64    // of the relevance check: a higher one is scored first; without one: the cut line
	Rank              int        // rankJob: a higher rank is scored first
	Departments       []string   // jobs.departments: for the rank and the relevance check
	Input             JobToScore // what the scorer is given
}

// jobQueue says which of the listed jobs in state 'detailed' a step reads:
// a condition in SQL on the applications row a.
type jobQueue string

const (
	queueAll       jobQueue = "TRUE"                            // no relevance check: every job is scored
	queueUnchecked jobQueue = "a.relevance_verdict IS NULL"     // waits for the relevance check
	queueChecked   jobQueue = "a.relevance_verdict IS NOT NULL" // ready for the scorer: kept, or the check failed 3 times
)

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

// scoreOutcome is what a worker sends the writer about one job: after a
// scoring call, or after a relevance check.
type scoreOutcome struct {
	job       detailedJob
	call      callRecord      // the call as it went, for its score_calls row
	checked   checkedAnswer   // a scoring call's answer; only when err is nil
	relevance relevanceAnswer // a relevance check's answer; only when err is nil
	err       error           // the call failed, or the answer failed a check
	cutOff    bool            // err came from the stop, not from the job
}

// callRecord is one call as the stage saw it (#58).
type callRecord struct {
	isSent           bool          // false: no call went out (job text over the limit), so no row
	isDebug          bool          // made by the debug run (RunScoreDebug), not the stage
	isRelevanceCheck bool          // a relevance check, not a scoring call
	answer           ScoreAnswer   // what the scorer returned, also with an error
	duration         time.Duration // from the call's start to its return
}

// noScoresRow is the scoresID of a call that made no scores row.
const noScoresRow = 0

// scoreJobs scores the jobs with cfg.Workers workers (callForJobs): each
// call is one scoreOneJob, saveOutcome saves and counts each outcome. The
// counts are returned in every case: the summary line shows what was done.
func scoreJobs(ctx context.Context, db *sql.DB, jobs []detailedJob, cfg ScoreConfig, changedAt string) (scoreCounts, error) {
	var counts scoreCounts
	err := callForJobs(ctx, jobs, cfg.Workers,
		func(callCtx context.Context, job detailedJob) scoreOutcome { return scoreOneJob(callCtx, job, cfg) },
		func(outcome scoreOutcome) error { return saveOutcome(ctx, db, outcome, &counts, changedAt) })
	return counts, err
}

// callForJobs makes one call per job with this many workers. A worker only
// runs call. One goroutine, the writer, runs save for every outcome, so
// what save counts is not shared:
//
//	work: all jobs ──▶ worker 1 ──┐
//	              ──▶ worker 2 ──┴──▶ outcomes ──▶ writer (save)
//
// With one worker the calls go in the order given.
//
// The stop: a systemic error (pulled by the worker that sees it, at once),
// a database error (pulled by the writer) or the end of ctx cancels
// stopCtx. Then no call starts: the workers take the jobs left without
// calling. A call still running is cut off, because its deadline is made
// from stopCtx; that costs its job no attempt. What the writer still saves
// is in writeOutcomes. It returns the first error that stopped the run.
//
// "No call starts after a systemic error" means: after the worker that got
// it calls stop(). Between the model returning that error and stop(),
// another worker may pass its check and start a call. No lock can close
// that gap, as the stage learns of the error only when the call returns; it
// is far shorter than a call.
func callForJobs(ctx context.Context, jobs []detailedJob, workers int, call func(context.Context, detailedJob) scoreOutcome, save func(scoreOutcome) error) error {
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
	for range max(1, workers) {
		wg.Go(func() {
			for job := range work {
				if stopCtx.Err() != nil {
					continue // stopped: take the job, call nothing (return would leave jobs in work)
				}
				outcome := call(stopCtx, job)
				outcome.cutOff = outcome.err != nil && stopCtx.Err() != nil // asked before this worker's own stop below
				if errors.Is(outcome.err, ErrScoreSystemic) {
					stop() // at once: before any worker starts another call
				}
				outcomes <- outcome
			}
		})
	}
	// The closer: once every worker is done, the writer's loop ends.
	go func() {
		wg.Wait()
		close(outcomes)
	}()

	return writeOutcomes(ctx, outcomes, stop, save)
}

// writeOutcomes is the writer: the only goroutine that saves and counts. It
// reads every outcome until the channel closes, so no worker waits forever
// to send. After an error that stops the run it calls stop, and then:
//
//	a systemic error → goes on saving: an answer that already came back is
//	                   paid for, and the next run would pay for it again
//	a database error → saves nothing more
//
// It returns the first error that stopped the run.
func writeOutcomes(ctx context.Context, outcomes <-chan scoreOutcome, stop context.CancelFunc, save func(scoreOutcome) error) error {
	var stopErr error
	hasWriteFailed := false
	for outcome := range outcomes {
		if hasWriteFailed {
			continue // read on, so every worker can finish
		}
		err := save(outcome)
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
	return stopErr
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
// In every line, a call that was sent also gets its score_calls row
// (saveScoreCall, #58). It is written last: if it fails, the rows the cap
// per day and the attempts need are saved already.
//
// It returns an error only when the run must stop: then the error says
// why, and RunScore returns it, so the poll shows it. A database error
// stops the run too. A systemic error from another job does not keep an
// answer that came back from being saved (see writeOutcomes).
func saveOutcome(ctx context.Context, db *sql.DB, outcome scoreOutcome, counts *scoreCounts, changedAt string) error {
	job, err := outcome.job, outcome.err

	switch {
	case outcome.isNotTheJobsFault():
		return saveCallOnly(ctx, db, outcome, changedAt)
	case err != nil:
		if err := saveScoreFailure(ctx, db, job.ID, err, changedAt); err != nil {
			return err
		}
		counts.failed++
		log.Printf("match: score failed job=%d attempt=%d of %d: %v", job.ID, job.Attempts+1, maxScoreAttempts, err)
		return saveScoreCall(ctx, db, outcome, noScoresRow, changedAt)
	default:
		scoresID, err := saveScore(ctx, db, job.ID, outcome.checked, changedAt)
		if err != nil {
			return err
		}
		if scoresID == noScoresRow {
			if err := saveUnscoredCall(ctx, db, job.ID, changedAt); err != nil {
				return err
			}
			log.Printf("match: score skip job=%d: its state changed since the load; not saved, the call still counts for the cap per day", job.ID)
			return saveScoreCall(ctx, db, outcome, noScoresRow, changedAt)
		}
		counts.scored++
		counts.quotesRemoved += outcome.checked.QuotesRemoved
		counts.tokensIn += outcome.checked.Answer.InputTokens
		counts.tokensCached += outcome.checked.Answer.CachedTokens
		counts.tokensOut += outcome.checked.Answer.OutputTokens
		return saveScoreCall(ctx, db, outcome, scoresID, changedAt)
	}
}

// isNotTheJobsFault reports whether the call failed for a reason that says
// nothing about its job: a systemic error, or the run stopped during the
// call (another job's systemic error, or the run was cancelled). It is not
// true for the call's own deadline. Such a job loses no attempt.
func (outcome scoreOutcome) isNotTheJobsFault() bool {
	return errors.Is(outcome.err, ErrScoreSystemic) || outcome.cutOff
}

// saveCallOnly records the call of an outcome that isNotTheJobsFault and
// leaves the job's row unchanged. A systemic error is returned: it stops
// the run.
func saveCallOnly(ctx context.Context, db *sql.DB, outcome scoreOutcome, changedAt string) error {
	// The special error first: errors.Is also sees it inside a wrapped error.
	if errors.Is(outcome.err, ErrScoreSystemic) {
		// Join: a failed record must not hide why the run stops.
		stopErr := fmt.Errorf("score: stopped at job %d: %w", outcome.job.ID, outcome.err)
		if recordErr := saveScoreCall(ctx, db, outcome, noScoresRow, changedAt); recordErr != nil {
			return errors.Join(stopErr, recordErr)
		}
		return stopErr
	}
	// The call went out and is paid for: WithoutCancel records it even in a
	// cancelled run.
	return saveScoreCall(context.WithoutCancel(ctx), db, outcome, noScoresRow, changedAt)
}

// countDetailedJobs counts the listed jobs in state 'detailed': those of
// queue that are ready for a call (attempts < maxScoreAttempts), and the
// stuck ones of every queue. The stuck ones are never loaded, so they need
// a count of their own.
func countDetailedJobs(ctx context.Context, db *sql.DB, queue jobQueue) (ready, stuck int, err error) {
	err = db.QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (WHERE a.attempts < ? AND `+string(queue)+`),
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
//	any other scoring call → unscored_calls (called_at, see saveUnscoredCall)
//	a relevance check      → neither: it has its own caps (allowedChecks)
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

// loadDetailedJobs returns at most limit listed jobs of queue, in state
// 'detailed' and not stuck, in the order they are scored (compareScoreOrder);
// in queueUnchecked the jobs with fewer failed checks go before that.
// A delisted job is left alone: nobody can apply to it. A hidden job
// (is_listed = 0) is loaded like any other.
//
// Every waiting job is read and ranked before the cut to limit: a LIMIT in
// SQL would rank only the newest ones.
func loadDetailedJobs(ctx context.Context, db *sql.DB, queue jobQueue, limit int, cfg ScoreConfig) ([]detailedJob, error) {
	if limit == 0 {
		return nil, nil // no call is allowed (a cap is used up): read nothing
	}
	// COALESCE: a NULL location, employment type or description is
	// missing data, read as "". A job without a predicted score (its checks
	// failed, or it was scored before) goes in as if it were on the cut line.
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, a.attempts, a.relevance_attempts, COALESCE(a.relevance_score, ?),
		       c.name, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''),
		       j.is_listed = 0, COALESCE(j.description, ''), COALESCE(j.departments, '')
		FROM applications a
		JOIN jobs j      ON j.id = a.job_id
		JOIN companies c ON c.id = j.company_id
		WHERE a.state = ?
		  AND j.delisted_at IS NULL
		  AND a.attempts < ?
		  AND `+string(queue)+`
		ORDER BY j.first_seen_at DESC, j.id DESC`, cfg.Relevance.MinScore, stateDetailed, maxScoreAttempts)
	if err != nil {
		return nil, fmt.Errorf("score: load detailed jobs: %w", err)
	}
	defer rows.Close()

	var jobs []detailedJob
	for rows.Next() {
		job, err := scanDetailedJob(rows, cfg.BoostWords)
		if err != nil {
			return nil, err
		}
		if queue == queueAll {
			// The check is switched off: scores left from earlier runs must
			// not change the order, the stage works as before #69.
			job.PredictedScore = 0
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("score: load detailed jobs: %w", err)
	}

	// Stable: equal jobs keep the order of the query, newest first.
	slices.SortStableFunc(jobs, compareScoreOrder)
	if queue == queueUnchecked {
		// Jobs whose checks fail again and again must not block the others.
		slices.SortStableFunc(jobs, func(a, b detailedJob) int { return cmp.Compare(a.RelevanceAttempts, b.RelevanceAttempts) })
	}
	return jobs[:min(limit, len(jobs))], nil
}

// scanDetailedJob reads the current row of loadDetailedJobs' query and ranks
// the job (rankJob).
func scanDetailedJob(rows *sql.Rows, boostWords []string) (detailedJob, error) {
	var job detailedJob
	var departmentsJSON string // e.g. ["Example Team"]; "" = NULL
	if err := rows.Scan(&job.ID, &job.Attempts, &job.RelevanceAttempts, &job.PredictedScore,
		&job.Input.Company, &job.Input.Title, &job.Input.Location, &job.Input.EmploymentType,
		&job.Input.Hidden, &job.Input.Text, &departmentsJSON); err != nil {
		return detailedJob{}, fmt.Errorf("score: load detailed jobs: scan: %w", err)
	}
	// Unreadable departments are missing data: nil. No log line here, it
	// would come on every poll; loadNewJobs has logged it once.
	job.Departments, _ = util.DecodeList(departmentsJSON)
	job.Rank = rankJob(job.Input.Title, job.Departments, boostWords)
	return job, nil
}

// compareScoreOrder says which of two jobs is scored first, for a sort:
//
//  1. the higher score predicted by the relevance check
//  2. the higher rank (rankJob)
//
// 0 = equal: the caller keeps them newest first. So the caps on scoring
// calls go to the likely matches.
func compareScoreOrder(a, b detailedJob) int {
	return cmp.Or(
		cmp.Compare(b.PredictedScore, a.PredictedScore),
		cmp.Compare(b.Rank, a.Rank),
	)
}

// scoreOneJob calls the scorer for one job, with a deadline of its own, and
// checks the answer. It touches no database. An answer that fails a check
// is an error for this job, like a failed call. It is a function of its own
// so that defer cancel() runs after each call, not at the end of the run.
// The outcome's cutOff is left to the caller.
func scoreOneJob(ctx context.Context, job detailedJob, cfg ScoreConfig) scoreOutcome {
	// A text over the limit is never sent: an error for this job, no call.
	if length := utf8.RuneCountInString(job.Input.Text); length > maxScoreTextLength {
		err := fmt.Errorf("%w: %d characters, the limit is %d: not sent to the scorer", errJobTextTooLong, length, maxScoreTextLength)
		return scoreOutcome{job: job, err: err}
	}

	callCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer cancel()

	start := time.Now() // only for the call's duration: stored times come from the run's clock
	answer, err := cfg.Scorer.Score(callCtx, job.Input)
	call := callRecord{isSent: true, answer: answer, duration: time.Since(start)}
	if err != nil {
		return scoreOutcome{job: job, call: call, err: err}
	}
	checked, err := checkAnswer(answer, job.Input.Text, cfg.Weights)
	return scoreOutcome{job: job, call: call, checked: checked, err: err}
}

// checkAnswer decodes the scorer's answer (decodeJobScore), cuts junk off
// the summary, fits and gap (trimJunkAtEnd), rejects a broken answer
// (checkNotBroken), removes the quotes that are not in the job text
// (keepFoundQuotes, keepFoundRedFlags) and computes overall. A decode error
// or a broken answer is an error for this job; a removed quote is not.
func checkAnswer(answer ScoreAnswer, jobText string, weights ScoreWeights) (checkedAnswer, error) {
	score, err := decodeJobScore(answer.Text)
	if err != nil {
		return checkedAnswer{}, err
	}
	score.Summary = trimJunkAtEnd(score.Summary)
	score.Fits = trimJunkAtEnd(score.Fits)
	score.Gap = trimJunkAtEnd(score.Gap)
	if err := checkNotBroken(score); err != nil {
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

// junkAtEnd matches what the model sometimes writes after the last sentence
// of the summary (#64), any number of these in a row:
//
//	</?[a-zA-Z][^<>]*>   a tag: </br>, <br/>, </parameter>
//	```\w*               a code fence: ```json
//	[^…]                 any character but a letter, a digit, . ) ! ? % + # …
//	                     or a currency sign
var junkAtEnd = regexp.MustCompile("(</?[a-zA-Z][^<>]*>|```\\w*|[^\\p{L}\\p{M}\\p{N}.)!?%+#…\\p{Sc}])+$")

// trimJunkAtEnd cuts junk off the end of the model's summary (also fits
// and gap). A closing quote or ] at the very end goes too: it is junk more
// often than not.
//
//	"It fits.}</br>"                    → "It fits."
//	"It fits.}</parameter>}</invoke>"   → "It fits."
//	"It needs C++ (remote)"             → unchanged
func trimJunkAtEnd(summary string) string {
	return junkAtEnd.ReplaceAllString(summary, "")
}

// checkNotBroken rejects an answer that fits the schema but is empty or
// contradicts itself (#64). Saved as a score it would be final, and a good
// job lost; as an error the job is tried again. The error names the rule:
//
//  1. all four scores are 0, and the verdict is not "not_eligible" (there
//     four zeros can be right)
//  2. the summary or a reason is shorter than minAnswerTextLength
//  3. the verdict is "eligible", and location_fit is 0
func checkNotBroken(score JobScore) error {
	categories, verdict := score.Categories, score.LocationVerdict

	// 1. All four scores 0.
	highestScore := max(categories.TechFit.Score, categories.RoleFit.Score, categories.SeniorityFit.Score, categories.LocationFit.Score)
	if highestScore == 0 && verdict != locationNotEligible {
		return fmt.Errorf("broken answer: all four scores are 0, but location_verdict is %q", verdict)
	}

	// 2. A text too short to say anything.
	texts := []struct{ name, text string }{
		{"summary", score.Summary},
		{"tech_fit: reason", categories.TechFit.Reason},
		{"role_fit: reason", categories.RoleFit.Reason},
		{"seniority_fit: reason", categories.SeniorityFit.Reason},
		{"location_fit: reason", categories.LocationFit.Reason},
	}
	for _, field := range texts {
		if length := utf8.RuneCountInString(strings.TrimSpace(field.text)); length < minAnswerTextLength {
			return fmt.Errorf("broken answer: %s: %d characters, want at least %d", field.name, length, minAnswerTextLength)
		}
	}

	// 3. He can work there, but the place does not fit at all.
	if verdict == locationEligible && categories.LocationFit.Score == 0 {
		return fmt.Errorf("broken answer: location_fit is 0, but location_verdict is %q", verdict)
	}
	return nil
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
// score over the four categories. The model never sends it. A job that
// isRuledOut is capped at ruledOutMaxOverall:
//
//	scores 9, 9, 7, 1 · weights 0.40, 0.25, 0.20, 0.15 → 7.4
//	the same, location verdict "not_eligible"         → 3
//
// Not rounded: the web UI chooses how many digits to show.
func computeOverall(score JobScore, weights ScoreWeights) float64 {
	categories := score.Categories
	overall := weights.weightedSum(categories.TechFit.Score, categories.RoleFit.Score, categories.SeniorityFit.Score, categories.LocationFit.Score)
	if isRuledOut(score) {
		overall = min(overall, ruledOutMaxOverall)
	}
	return overall
}

// weightedSum adds up weight × score over the four categories.
func (weights ScoreWeights) weightedSum(techFit, roleFit, seniorityFit, locationFit int) float64 {
	// Go never mixes int and float64 by itself: each score is converted.
	return weights.TechFit*float64(techFit) +
		weights.RoleFit*float64(roleFit) +
		weights.SeniorityFit*float64(seniorityFit) +
		weights.LocationFit*float64(locationFit)
}

// isRuledOut reports whether one fact rules the job out, however good its
// scores are (ruledOutReasons).
func isRuledOut(score JobScore) bool {
	return len(ruledOutReasons(score)) > 0
}

// ruledOutReasons names every fact that rules the job out, however good its
// scores are (#63); none = not ruled out:
//
//	location verdict "not_eligible"  he cannot work there
//	seniority_fit 0 to 2             the profile rules out the level
//	a red flag that IsDealBreaker    the job text states a deal-breaker
//
// Call it after keepFoundRedFlags: a flag with an invented quote must not
// rule out a good job.
func ruledOutReasons(score JobScore) []string {
	var reasons []string
	if score.LocationVerdict == locationNotEligible {
		reasons = append(reasons, "location verdict is "+locationNotEligible)
	}
	if seniorityFit := score.Categories.SeniorityFit.Score; seniorityFit <= ruledOutMaxSeniorityFit {
		reasons = append(reasons, fmt.Sprintf("seniority fit is %d (%d or less rules a job out)", seniorityFit, ruledOutMaxSeniorityFit))
	}
	for _, flag := range score.RedFlags {
		if flag.IsDealBreaker {
			reasons = append(reasons, "deal-breaker: "+flag.Flag)
		}
	}
	return reasons
}

// saveScore saves a checked answer: state 'scored' and one new scores row,
// together in one small transaction, opened only after the call has
// answered. Old scores rows of the job stay as history. scoresID is the
// new row's id, for the call's score_calls row; it is noScoresRow when the
// job is no longer 'detailed' (it changed since the load): then nothing
// is written.
func saveScore(ctx context.Context, db *sql.DB, jobID int64, checked checkedAnswer, changedAt string) (scoresID int64, err error) {
	// categories = the answer's "categories" object, invented quotes removed.
	categories, err := json.Marshal(checked.Score.Categories)
	if err != nil {
		return noScoresRow, fmt.Errorf("score: save job %d: categories: %w", jobID, err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return noScoresRow, fmt.Errorf("score: save job %d: begin: %w", jobID, err)
	}
	defer tx.Rollback() // does nothing after a successful Commit

	// 1. State first. "AND state = stateDetailed": never overwrite a state
	// set since the load. A success clears the failures before it. A job
	// scored without a check (switched off) counts as kept: sent back to be
	// scored again, it must not be dropped by its first check.
	result, err := tx.ExecContext(ctx, `
		UPDATE applications
		SET state = ?, state_changed_at = ?, attempts = 0, error = NULL,
		    relevance_verdict = COALESCE(relevance_verdict, ?)
		WHERE job_id = ? AND state = ?`,
		stateScored, changedAt, relevanceKept, jobID, stateDetailed)
	if err != nil {
		return noScoresRow, fmt.Errorf("score: save job %d: state: %w", jobID, err)
	}
	movedRows, err := result.RowsAffected()
	if err != nil {
		return noScoresRow, fmt.Errorf("score: save job %d: state: %w", jobID, err)
	}
	if movedRows == 0 {
		return noScoresRow, nil // the deferred Rollback ends the transaction
	}

	// 2. The scores row. result_json is the answer as the model sent it,
	// invented quotes included: they show what the model did. A nil salary
	// text is stored as NULL.
	answer := checked.Answer
	inserted, err := tx.ExecContext(ctx, `
		INSERT INTO scores (job_id, overall, categories, reasoning, fits, gap, salary_estimate, model, prompt_version,
		                    created_at, result_json, input_tokens, cached_tokens, output_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		jobID, checked.Overall, string(categories), checked.Score.Summary, checked.Score.Fits, checked.Score.Gap, checked.Score.Salary.Text,
		answer.Model, answer.PromptVersion, changedAt, answer.Text,
		answer.InputTokens, answer.CachedTokens, answer.OutputTokens)
	if err != nil {
		return noScoresRow, fmt.Errorf("score: save job %d: scores row: %w", jobID, err)
	}
	scoresID, err = inserted.LastInsertId()
	if err != nil {
		return noScoresRow, fmt.Errorf("score: save job %d: scores row id: %w", jobID, err)
	}
	if err := tx.Commit(); err != nil {
		return noScoresRow, fmt.Errorf("score: save job %d: commit: %w", jobID, err)
	}
	return scoresID, nil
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

// saveScoreCall records one sent call (#58), a scoring call or a relevance
// check (#69): its system prompt in score_prompts, if that prompt version
// is not there yet, and one score_calls row. scoresID is the scores row the
// call made, or noScoresRow. A job whose call was never sent (text over the
// limit) gets no row: then it does nothing. Rules: score_calls_test.go.
func saveScoreCall(ctx context.Context, db *sql.DB, outcome scoreOutcome, scoresID int64, calledAt string) error {
	call := outcome.call
	if !call.isSent {
		return nil
	}
	answer, facts := call.answer, call.answer.Facts
	if answer.PromptVersion != "" {
		// ON CONFLICT DO NOTHING: the first text of a version stays.
		if _, err := db.ExecContext(ctx, `
			INSERT INTO score_prompts (prompt_version, system_prompt, first_used_at)
			VALUES (?, ?, ?)
			ON CONFLICT (prompt_version) DO NOTHING`,
			answer.PromptVersion, facts.SystemPrompt, calledAt); err != nil {
			return fmt.Errorf("score: save prompt %s: %w", answer.PromptVersion, err)
		}
	}

	var scoresIDOrNull, errorOrNull any // nil = NULL
	if scoresID != noScoresRow {
		scoresIDOrNull = scoresID
	}
	if outcome.err != nil {
		errorOrNull = outcome.err.Error()
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model, effort, max_tokens,
		                         answer_text, stop_reason, refusal_category, model, message_id, request_id,
		                         input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, duration_ms,
		                         error, quotes_removed, scores_id, is_debug, is_relevance_check)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		outcome.job.ID, calledAt, answer.PromptVersion, facts.UserMessage, facts.RequestedModel, facts.Effort, facts.MaxTokens,
		nullIfEmpty(answer.Text), nullIfEmpty(facts.StopReason), nullIfEmpty(facts.RefusalCategory), nullIfEmpty(answer.Model),
		nullIfEmpty(facts.MessageID), nullIfEmpty(facts.RequestID),
		answer.uncachedInputTokens(), facts.CacheWriteTokens, answer.CachedTokens, answer.OutputTokens, call.duration.Milliseconds(),
		errorOrNull, outcome.checked.QuotesRemoved, scoresIDOrNull, call.isDebug, call.isRelevanceCheck)
	if err != nil {
		return fmt.Errorf("score: save call of job %d: %w", outcome.job.ID, err)
	}
	return nil
}

// deleteOldScoreCalls deletes the score_calls rows made more than keepDays
// days before now (score.keep_calls_days, #58); keepDays 0 keeps every
// row. scores and score_prompts rows are never deleted.
func deleteOldScoreCalls(ctx context.Context, db *sql.DB, keepDays int, now time.Time) error {
	if keepDays <= 0 {
		return nil
	}
	// All times are UTC RFC 3339 text, so they compare correctly as strings.
	oldestKeptAt := now.AddDate(0, 0, -keepDays).UTC().Format(time.RFC3339)
	result, err := db.ExecContext(ctx, `
		DELETE FROM score_calls
		WHERE called_at < ?`,
		oldestKeptAt)
	if err != nil {
		return fmt.Errorf("score: delete old calls: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("score: delete old calls: %w", err)
	}
	if deleted > 0 {
		log.Printf("match: score deleted old calls=%d keep_calls_days=%d", deleted, keepDays)
	}
	return nil
}
