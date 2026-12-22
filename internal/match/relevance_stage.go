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
	DefaultRelevanceMinScore  = 5.0 // the cut line
	DefaultRelevanceMaxPerRun = 500 // checks in one run
)

// relevanceWorkers is how many checks run at the same time.
const relevanceWorkers = 4

// relevanceTimeout is the deadline of one check, the SDK's retries included.
// A check takes 1 to 3 seconds.
const relevanceTimeout = 30 * time.Second

// maxRelevanceFailuresInARow failed checks in a row stop the check for this
// run: then the API is in trouble, not the jobs.
const maxRelevanceFailuresInARow = 10

// maxRelevanceAttempts is how many failed checks a job gets. After that it
// goes to the scorer unchecked: the check must not lose a job.
const maxRelevanceAttempts = 3

// Values of applications.relevance_verdict; NULL = not checked yet.
const (
	relevanceDropped = "dropped" // the predicted score is below the cut line
	relevancePassed  = "passed"  // ready for the scorer
	relevanceFailed  = "failed"  // maxRelevanceAttempts failed checks: ready for the scorer, unchecked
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
// checker and the score.relevance.* keys of config.yaml.
type RelevanceConfig struct {
	Checker   RelevanceChecker // who checks; nil = switched off: every job goes to the scorer
	MinScore  float64          // the cut line, 0 to 10: a job with a lower predicted score is dropped; 0 = none is
	MaxPerRun int              // most checks in one run; they do not count for ScoreConfig.MaxPerDay
}

// relevanceCounts are the numbers of the check's summary log line.
type relevanceCounts struct {
	dropped, passed, failed int
	dropCountByReason       map[string]int // applications.reason → number of jobs dropped by it
	failuresInARow          int            // failed checks since the last answer
}

// runRelevanceCheck checks at most cfg.Relevance.MaxPerRun jobs that were
// never checked, in the order they would be scored (loadDetailedJobs). See
// saveRelevance for what each answer does. It returns an error when the
// check had to stop, like scoreJobs. The error wraps ErrScoreSystemic when
// only the checker is in trouble: the jobs that have passed can be scored.
//
// It logs one summary line, also after a stop:
//
//	match: relevance checked=N dropped=N passed=N failed=N waiting=N top: "check: place"=N, …
//
//	checked  dropped + passed + failed
//	dropped  predicted score below the cut line; now 'filtered_out' with a reason
//	passed   every other predicted score; ready for the scorer
//	failed   failed calls and broken answers; the job waits for the next run
//	waiting  jobs the cap kept out of this run
func runRelevanceCheck(ctx context.Context, db *sql.DB, cfg ScoreConfig, changedAt string) error {
	unchecked, _, err := countDetailedJobs(ctx, db, queueUnchecked)
	if err != nil {
		return err
	}
	jobs, err := loadDetailedJobs(ctx, db, queueUnchecked, cfg.Relevance.MaxPerRun, cfg)
	if err != nil {
		return err
	}

	counts := relevanceCounts{dropCountByReason: map[string]int{}}
	err = callForJobs(ctx, jobs, relevanceWorkers,
		func(callCtx context.Context, job detailedJob) scoreOutcome { return checkOneJob(callCtx, job, cfg) },
		func(outcome scoreOutcome) error {
			return saveRelevance(ctx, db, outcome, cfg.Relevance.MinScore, &counts, changedAt)
		})

	// max: a job can turn 'detailed' between the count and the load.
	waiting := max(0, unchecked-len(jobs))
	log.Printf("match: relevance checked=%d dropped=%d passed=%d failed=%d waiting=%d%s",
		counts.dropped+counts.passed+counts.failed, counts.dropped, counts.passed, counts.failed, waiting,
		formatTopReasons(counts.dropCountByReason, topReasonCount))
	return err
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
//	                                           error saved; the 3rd time verdict 'failed'
//	predicted score below minScore           → 'filtered_out', reason "check: …"
//	any other predicted score                → stays 'detailed', ready for the scorer
//
// In every line the call also gets its score_calls row (saveScoreCall). It
// returns an error only when the check must stop: a systemic error, a
// database error, or maxRelevanceFailuresInARow failures in a row.
func saveRelevance(ctx context.Context, db *sql.DB, outcome scoreOutcome, minScore float64, counts *relevanceCounts, changedAt string) error {
	if outcome.isNotTheJobsFault() {
		return saveCallOnly(ctx, db, outcome, changedAt)
	}

	jobID, answer := outcome.job.ID, outcome.relevance
	counts.failuresInARow++
	if outcome.err == nil {
		counts.failuresInARow = 0
	}
	var err error
	switch {
	case outcome.err != nil:
		counts.failed++
		log.Printf("match: relevance failed job=%d attempt=%d of %d: %v", jobID, outcome.job.RelevanceAttempts+1, maxRelevanceAttempts, outcome.err)
		err = saveRelevanceFailure(ctx, db, jobID, outcome.err, changedAt)
	case answer.PredictedScore < minScore:
		counts.dropped++
		counts.dropCountByReason[answer.dropReason()]++
		err = dropIrrelevantJob(ctx, db, jobID, answer, changedAt)
	default:
		counts.passed++
		err = saveRelevancePass(ctx, db, jobID, answer.PredictedScore)
	}
	if err != nil {
		return err
	}
	if err := saveScoreCall(ctx, db, outcome, noScoresRow, changedAt); err != nil {
		return err
	}
	if counts.failuresInARow >= maxRelevanceFailuresInARow {
		return fmt.Errorf("score: %d relevance checks failed in a row, the last at job %d: %w: %w",
			counts.failuresInARow, jobID, ErrScoreSystemic, outcome.err)
	}
	return nil
}

// dropReason is applications.reason of a dropped job, e.g. "check: place".
func (answer relevanceAnswer) dropReason() string {
	return "check: " + cmp.Or(answer.ruledOutBy(), "poor fit")
}

// The three updates below keep the guard "AND state = stateDetailed": a job
// whose content changed during its check is 'new' again, and the verdict is
// about the old content.

// saveRelevanceFailure records one failed check on the job's row. The
// failure number maxRelevanceAttempts also sets the verdict 'failed': the
// job leaves queueUnchecked for queueChecked.
func saveRelevanceFailure(ctx context.Context, db *sql.DB, jobID int64, checkErr error, failedAt string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE applications
		SET relevance_attempts = relevance_attempts + 1,
		    relevance_verdict = CASE WHEN relevance_attempts + 1 >= ? THEN ? END,
		    error = ?, last_failed_at = ?
		WHERE job_id = ? AND state = ?`,
		maxRelevanceAttempts, relevanceFailed, checkErr.Error(), failedAt, jobID, stateDetailed)
	if err != nil {
		return fmt.Errorf("score: save failed relevance check of job %d: %w", jobID, err)
	}
	return nil
}

// dropIrrelevantJob moves a job to 'filtered_out', where its reason stays visible.
func dropIrrelevantJob(ctx context.Context, db *sql.DB, jobID int64, answer relevanceAnswer, changedAt string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE applications
		SET state = ?, reason = ?, state_changed_at = ?, relevance_verdict = ?, relevance_score = ?, error = NULL
		WHERE job_id = ? AND state = ?`,
		stateFilteredOut, answer.dropReason(), changedAt, relevanceDropped, answer.PredictedScore, jobID, stateDetailed)
	if err != nil {
		return fmt.Errorf("score: drop irrelevant job %d: %w", jobID, err)
	}
	return nil
}

// saveRelevancePass records that a job is ready for the scorer.
func saveRelevancePass(ctx context.Context, db *sql.DB, jobID int64, predictedScore float64) error {
	_, err := db.ExecContext(ctx, `
		UPDATE applications
		SET relevance_verdict = ?, relevance_score = ?, error = NULL
		WHERE job_id = ? AND state = ?`,
		relevancePassed, predictedScore, jobID, stateDetailed)
	if err != nil {
		return fmt.Errorf("score: save relevance of job %d: %w", jobID, err)
	}
	return nil
}
