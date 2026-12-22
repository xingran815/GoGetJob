package match

// The relevance check in the scoring stage (issue #69): a cheap model reads
// each new job and predicts the score the scorer would give. A job below
// the cut line (RelevanceConfig.MinScore) is dropped. The rules and their
// tests are at the top of relevance_test.go.

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"
)

// Defaults of the score.relevance.* keys in config.yaml, used when the file
// sets none.
const (
	DefaultRelevanceMinScore  = 5.0  // the cut line
	DefaultRelevanceMaxPerRun = 500  // checks in one run
	DefaultRelevanceMaxPerDay = 5000 // checks in scoreDay, failed ones included
)

// relevanceWorkers is how many checks run at the same time.
const relevanceWorkers = 4

// relevanceTimeout is the deadline of one check, the SDK's retries included.
// A check takes 1 to 3 seconds.
const relevanceTimeout = 30 * time.Second

// Failures in a row that stop the check for this run: then the jobs are
// not the problem.
const (
	maxUnansweredInARow = 10 // calls without an answer: the API is in trouble
	maxFailedInARow     = 30 // failed checks of any kind: the prompt or the model is, e.g. every answer is cut off
)

// maxRelevanceAttempts is how many failed checks a job gets. After that it
// goes to the scorer unchecked: the check must not lose a job.
const maxRelevanceAttempts = 3

// Values of applications.relevance_verdict; NULL = not checked yet.
const (
	relevanceDropped = "dropped" // the predicted score is below the cut line
	relevanceKept    = "kept"    // ready for the scorer
	relevanceUnknown = "unknown" // maxRelevanceAttempts failed checks: ready for the scorer, unchecked
)

// RelevanceChecker asks a cheap model to predict the score of one job; the
// stage reads the answer (decodeRelevance) and decides. anthropicChecker is
// the real one. It answers like a Scorer: the answer text as it came and the
// call's facts, also with an error, and an error that wraps
// ErrScoreSystemic stops the check for this run.
type RelevanceChecker interface {
	CheckRelevance(ctx context.Context, job JobToCheck) (ScoreAnswer, error)
}

// JobToCheck is what the checker is given about one job.
type JobToCheck struct {
	Company        string   // companies.name
	Title          string   // jobs.title
	Location       string   // jobs.location; "" = unknown
	EmploymentType string   // jobs.employment_type; "" = unknown
	Departments    []string // jobs.departments; nil = unknown
	Text           string   // jobs.description; the model reads its first maxCheckTextLength characters
}

// RelevanceConfig is what the relevance check needs for one run: the
// checker and the score.relevance.* keys of config.yaml. Its two caps count
// checks only, and ScoreConfig's caps count scoring calls only.
type RelevanceConfig struct {
	Checker   RelevanceChecker // who checks; nil = switched off: every job goes to the scorer
	MinScore  float64          // the cut line, 0 to 10: a job with a lower predicted score is dropped; 0 = none is
	MaxPerRun int              // most checks in one run; 0 = none
	MaxPerDay int              // most checks in scoreDay, failed ones included; 0 = none
}

// relevanceCounts are the numbers of the check's summary log line.
type relevanceCounts struct {
	dropped, kept, failed int
	dropCountByReason     map[string]int // applications.reason → number of jobs dropped by it
	unansweredInARow      int            // calls without an answer since the last answer, usable or not
	failedInARow          int            // failed checks of any kind since the last usable answer
}

// runRelevanceCheck checks the jobs without a verdict, within the caps
// (allowedChecks), in the order of loadDetailedJobs. See saveRelevance for
// what each answer does. It returns an error when the check had to stop,
// like scoreJobs. The error wraps ErrScoreSystemic when only the checker is
// in trouble: the kept jobs can be scored.
//
// It logs one summary line, also after a stop:
//
//	match: relevance checked=N dropped=N kept=N failed=N waiting=N top: "check: place"=N, …
//
//	checked  dropped + kept + failed
//	dropped  predicted score below the cut line; now 'filtered_out' with a reason
//	kept     every other predicted score; ready for the scorer
//	failed   failed calls and broken answers; the job waits for the next run
//	waiting  jobs the caps kept out of this run
//
// A second line names the cap per day when that cap keeps jobs waiting.
func runRelevanceCheck(ctx context.Context, db *sql.DB, cfg ScoreConfig, now time.Time) error {
	unchecked, _, err := countDetailedJobs(ctx, db, queueUnchecked)
	if err != nil {
		return err
	}
	allowed, err := allowedChecks(ctx, db, cfg.Relevance, now)
	if err != nil {
		return err
	}
	jobs, err := loadDetailedJobs(ctx, db, queueUnchecked, allowed, cfg)
	if err != nil {
		return err
	}

	changedAt := now.UTC().Format(time.RFC3339)
	counts := relevanceCounts{dropCountByReason: map[string]int{}}
	err = callForJobs(ctx, jobs, relevanceWorkers,
		func(callCtx context.Context, job detailedJob) scoreOutcome { return checkOneJob(callCtx, job, cfg) },
		func(outcome scoreOutcome) error {
			return saveRelevance(ctx, db, outcome, cfg.Relevance.MinScore, &counts, changedAt)
		})

	// max: a job can turn 'detailed' between the count and the load.
	waiting := max(0, unchecked-len(jobs))
	log.Printf("match: relevance checked=%d dropped=%d kept=%d failed=%d waiting=%d%s",
		counts.dropped+counts.kept+counts.failed, counts.dropped, counts.kept, counts.failed, waiting,
		formatTopReasons(counts.dropCountByReason, topReasonCount))
	if waiting > 0 && allowed < cfg.Relevance.MaxPerRun {
		log.Printf("match: relevance cap per day reached: score.relevance.max_per_day=%d left %d checks for this run, waiting=%d",
			cfg.Relevance.MaxPerDay, allowed, waiting)
	}
	return err
}

// allowedChecks is how many checks this run may make, like allowedCalls for
// the scoring calls. The cap per day stops the bill of a board whose texts
// change on every fetch: its jobs are checked again in every run.
//
// It counts score_calls rows, without those of the debug run. After a
// database error the few checks under way are paid for, but have no row.
func allowedChecks(ctx context.Context, db *sql.DB, cfg RelevanceConfig, now time.Time) (int, error) {
	since := now.Add(-scoreDay).UTC().Format(time.RFC3339)
	var checksToday int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM score_calls
		WHERE called_at > ?
		  AND is_relevance_check = 1
		  AND is_debug = 0`,
		since).Scan(&checksToday); err != nil {
		return 0, fmt.Errorf("score: count the relevance checks of the last 24 h: %w", err)
	}
	return max(0, min(cfg.MaxPerRun, cfg.MaxPerDay-checksToday)), nil
}

// checkOneJob asks the checker about one job, with a deadline of its own,
// and decodes the answer. It touches no database.
func checkOneJob(ctx context.Context, job detailedJob, cfg ScoreConfig) scoreOutcome {
	callCtx, cancel := context.WithTimeout(ctx, min(cfg.RequestTimeout, relevanceTimeout))
	defer cancel()

	start := time.Now() // only for the call's duration: stored times come from the run's clock
	answer, err := cfg.Relevance.Checker.CheckRelevance(callCtx, JobToCheck{
		Company:        job.Input.Company,
		Title:          job.Input.Title,
		Location:       job.Input.Location,
		EmploymentType: job.Input.EmploymentType,
		Departments:    job.Departments,
		Text:           job.Input.Text,
	})
	outcome := scoreOutcome{
		job:  job,
		call: callRecord{isSent: true, isRelevanceCheck: true, answer: answer, duration: time.Since(start)},
	}
	if err == nil {
		outcome.relevance, err = decodeRelevance(answer.Text, cfg.Weights)
	}
	if err != nil {
		outcome.err = fmt.Errorf("relevance check: %w", err)
	}
	return outcome
}

// saveRelevance saves the outcome of one check and counts it. The first
// line that fits wins:
//
//	a systemic error, or cut off by the stop → row unchanged (saveCallOnly)
//	the call failed, or a broken answer      → stays 'detailed', relevance_attempts + 1,
//	                                           error saved; the 3rd time verdict 'unknown'
//	predicted score below minScore           → 'filtered_out', reason "check: …"
//	any other predicted score                → stays 'detailed', ready for the scorer
//
// A job that is no longer 'detailed' keeps its row and is not counted as
// dropped or kept. In every line the call also gets its score_calls row
// (saveScoreCall). It returns an error only when the check must stop: a
// systemic error, a database error, or too many failures in a row
// (countFailuresInARow).
func saveRelevance(ctx context.Context, db *sql.DB, outcome scoreOutcome, minScore float64, counts *relevanceCounts, changedAt string) error {
	if outcome.isNotTheJobsFault() {
		return saveCallOnly(ctx, db, outcome, changedAt)
	}

	jobID, answer := outcome.job.ID, outcome.relevance
	stopErr := counts.countFailuresInARow(outcome) // returned last: this check is saved first
	isSaved := true
	var err error
	switch {
	case outcome.err != nil:
		counts.failed++
		log.Printf("match: relevance failed job=%d attempt=%d of %d: %v", jobID, outcome.job.RelevanceAttempts+1, maxRelevanceAttempts, outcome.err)
		err = saveRelevanceFailure(ctx, db, jobID, outcome.err, changedAt)
	case answer.PredictedScore < minScore:
		isSaved, err = dropIrrelevantJob(ctx, db, jobID, answer, changedAt)
		if isSaved {
			counts.dropped++
			counts.dropCountByReason[answer.dropReason()]++
		}
	default:
		isSaved, err = keepRelevantJob(ctx, db, jobID, answer.PredictedScore)
		if isSaved {
			counts.kept++
		}
	}
	if err != nil {
		return err
	}
	if !isSaved {
		log.Printf("match: relevance skip job=%d: its state changed since the load; not saved, the check still counts for the cap per day", jobID)
	}
	if err := saveScoreCall(ctx, db, outcome, noScoresRow, changedAt); err != nil {
		return err
	}
	return stopErr
}

// countFailuresInARow adds one check to the two rows of failures. It returns
// an error that wraps ErrScoreSystemic when one of them is too long.
func (counts *relevanceCounts) countFailuresInARow(outcome scoreOutcome) error {
	if outcome.err == nil {
		counts.unansweredInARow, counts.failedInARow = 0, 0
		return nil
	}
	counts.failedInARow++
	counts.unansweredInARow++
	if outcome.call.answer.hasArrived() {
		counts.unansweredInARow = 0 // a refusal or a broken answer: the API works
	}

	switch {
	case counts.unansweredInARow >= maxUnansweredInARow:
		return fmt.Errorf("score: %d relevance checks got no answer in a row, the last at job %d: %w: %w",
			counts.unansweredInARow, outcome.job.ID, ErrScoreSystemic, outcome.err)
	case counts.failedInARow >= maxFailedInARow:
		return fmt.Errorf("score: %d relevance checks failed in a row, the last at job %d: %w: %w",
			counts.failedInARow, outcome.job.ID, ErrScoreSystemic, outcome.err)
	default:
		return nil
	}
}

// dropReason is applications.reason of a dropped job, e.g. "check: place".
func (answer relevanceAnswer) dropReason() string {
	return "check: " + cmp.Or(answer.ruledOutBy(), "poor fit")
}

// The three updates below keep the guard "AND state = stateDetailed": a job
// whose content changed during its check is 'new' again, and the verdict is
// about the old content.

// saveRelevanceFailure records one failed check on the job's row. The
// failure number maxRelevanceAttempts also sets the verdict 'unknown': the
// job leaves queueUnchecked for queueChecked.
func saveRelevanceFailure(ctx context.Context, db *sql.DB, jobID int64, checkErr error, failedAt string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE applications
		SET relevance_attempts = relevance_attempts + 1,
		    relevance_verdict = CASE WHEN relevance_attempts + 1 >= ? THEN ? END,
		    error = ?, last_failed_at = ?
		WHERE job_id = ? AND state = ?`,
		maxRelevanceAttempts, relevanceUnknown, checkErr.Error(), failedAt, jobID, stateDetailed)
	if err != nil {
		return fmt.Errorf("score: save failed relevance check of job %d: %w", jobID, err)
	}
	return nil
}

// dropIrrelevantJob moves a job to 'filtered_out', where its reason stays
// visible. isSaved: see updateDetailedJob.
func dropIrrelevantJob(ctx context.Context, db *sql.DB, jobID int64, answer relevanceAnswer, changedAt string) (isSaved bool, err error) {
	return updateDetailedJob(ctx, db, jobID, `
		UPDATE applications
		SET state = ?, reason = ?, state_changed_at = ?, relevance_verdict = ?, relevance_score = ?, error = NULL
		WHERE job_id = ? AND state = ?`,
		stateFilteredOut, answer.dropReason(), changedAt, relevanceDropped, answer.PredictedScore, jobID, stateDetailed)
}

// keepRelevantJob records that a job is ready for the scorer. isSaved: see
// updateDetailedJob.
func keepRelevantJob(ctx context.Context, db *sql.DB, jobID int64, predictedScore float64) (isSaved bool, err error) {
	return updateDetailedJob(ctx, db, jobID, `
		UPDATE applications
		SET relevance_verdict = ?, relevance_score = ?, error = NULL
		WHERE job_id = ? AND state = ?`,
		relevanceKept, predictedScore, jobID, stateDetailed)
}

// updateDetailedJob runs one of the two updates above. isSaved is false when
// it changed no row: the job is no longer 'detailed'.
func updateDetailedJob(ctx context.Context, db *sql.DB, jobID int64, update string, args ...any) (isSaved bool, err error) {
	result, err := db.ExecContext(ctx, update, args...)
	if err != nil {
		return false, fmt.Errorf("score: save relevance of job %d: %w", jobID, err)
	}
	changedRows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("score: save relevance of job %d: %w", jobID, err)
	}
	return changedRows == 1, nil
}
