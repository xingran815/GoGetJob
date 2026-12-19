package match

// The debug run of the scoring stage (issues #58 and #64): `gogetjob score
// -job N[,N...]` sends jobs to the scorer now, one after another, and
// prints everything about each call. The rules and their tests are at the
// top of score_calls_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"
)

// RunScoreDebug sends each job of jobIDs to cfg.Scorer now, one after
// another, whatever its state (debugOneJob). An id that is there twice is
// sent twice. With more than one id it prints a summary at the end
// (printDebugSummary). It uses cfg.RequestTimeout and cfg.Weights. now is
// written to score_calls.called_at.
//
// A job that failed (unknown id, failed call, rejected answer) does not
// stop the others, but the run then ends with an error. An error that every
// job would hit stops the run: ErrScoreSystemic, or a call that could not
// be recorded.
func RunScoreDebug(ctx context.Context, db *sql.DB, cfg ScoreConfig, jobIDs []int64, now time.Time, out io.Writer) error {
	if cfg.Scorer == nil {
		return errors.New("score: no scorer configured")
	}
	var outcomes []scoreOutcome
	var stopErr error
	failed := 0
	for i, jobID := range jobIDs {
		if i > 0 {
			fmt.Fprintln(out) // a blank line between two calls
		}
		outcome, err := debugOneJob(ctx, db, cfg, jobID, now, out)
		outcomes = append(outcomes, outcome)
		if outcome.err != nil {
			failed++
		}
		if err != nil {
			stopErr = err
			break
		}
	}

	// One id, as before #64: no summary, the job's own error.
	if len(jobIDs) == 1 {
		if stopErr != nil {
			return stopErr
		}
		return outcomes[0].err
	}
	printDebugSummary(out, outcomes)
	if stopErr != nil {
		return fmt.Errorf("score: stopped after %d of %d jobs: %w", len(outcomes), len(jobIDs), stopErr)
	}
	if failed > 0 {
		return fmt.Errorf("score: %d of %d jobs failed", failed, len(jobIDs))
	}
	return nil
}

// debugOneJob sends one job and prints to out what went in, what came back,
// what the checks did and the call's facts (printScoreDebug). It writes one
// score_calls row with is_debug = 1 and nothing else: no scores row, no
// state change, no alert, nothing for the cap per day.
//
// What went wrong with this job is in outcome.err. stopErr is an error that
// every following job would hit too.
func debugOneJob(ctx context.Context, db *sql.DB, cfg ScoreConfig, jobID int64, now time.Time, out io.Writer) (outcome scoreOutcome, stopErr error) {
	job, err := loadJobToScore(ctx, db, jobID)
	if err != nil {
		return scoreOutcome{job: detailedJob{ID: jobID}, err: err}, nil
	}

	outcome = scoreOneJob(ctx, job, cfg)
	outcome.call.isDebug = true
	printScoreDebug(out, outcome) // first: a failed save must not hide a paid call
	if err := saveScoreCall(ctx, db, outcome, noScoresRow, now.UTC().Format(time.RFC3339)); err != nil {
		return outcome, err
	}
	if outcome.call.isSent {
		fmt.Fprintln(out, "\nsaved: one score_calls row (is_debug = 1); no scores row, no state change, not counted for score.max_per_day")
	}
	if errors.Is(outcome.err, ErrScoreSystemic) {
		return outcome, outcome.err
	}
	return outcome, nil
}

// loadJobToScore reads one job by id with what the scorer reads about it,
// whatever its state, listed or not. A NULL location, employment type or
// description reads as "", as in loadDetailedJobs.
func loadJobToScore(ctx context.Context, db *sql.DB, jobID int64) (detailedJob, error) {
	job := detailedJob{ID: jobID}
	err := db.QueryRowContext(ctx, `
		SELECT c.name, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''),
		       j.is_listed = 0, COALESCE(j.description, '')
		FROM jobs j
		JOIN companies c ON c.id = j.company_id
		WHERE j.id = ?`, jobID).Scan(&job.Input.Company, &job.Input.Title, &job.Input.Location,
		&job.Input.EmploymentType, &job.Input.Hidden, &job.Input.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return detailedJob{}, fmt.Errorf("score: job %d not found", jobID)
	}
	if err != nil {
		return detailedJob{}, fmt.Errorf("score: load job %d: %w", jobID, err)
	}
	return job, nil
}

// printScoreDebug prints one debug call in six parts:
//
//	job, prompt version, request   what was asked for
//	== user message ==             what the model read about the job
//	== thinking summary ==         how the model reasoned
//	== answer ==                   the answer text as it came
//	== checks ==                   the error, or overall, scores, quotes removed
//	== call ==                     who answered, stop reason, ids, tokens, duration
//
// A part with nothing in it reads "(none)".
func printScoreDebug(out io.Writer, outcome scoreOutcome) {
	answer, facts := outcome.call.answer, outcome.call.answer.Facts
	printField(out, "job", fmt.Sprint(outcome.job.ID))
	printField(out, "prompt version", orNone(answer.PromptVersion))
	printField(out, "request", fmt.Sprintf("model %s, effort %s, max_tokens %d", orNone(facts.RequestedModel), orNone(facts.Effort), facts.MaxTokens))

	printPart(out, "user message", facts.UserMessage)
	printPart(out, "thinking summary", facts.ThinkingSummary)
	printPart(out, "answer", answer.Text)

	fmt.Fprintln(out, "\n== checks ==")
	if outcome.err != nil {
		printField(out, "error", outcome.err.Error())
	} else {
		printScoreChecks(out, outcome.checked)
	}

	fmt.Fprintln(out, "\n== call ==")
	if !outcome.call.isSent {
		fmt.Fprintln(out, "not sent: nothing recorded")
		return
	}
	printField(out, "answered by", orNone(answer.Model))
	printField(out, "stop reason", orNone(facts.StopReason))
	if facts.RefusalCategory != "" {
		printField(out, "refusal", facts.RefusalCategory)
	}
	printField(out, "message id", orNone(facts.MessageID))
	printField(out, "request id", orNone(facts.RequestID))
	printTokens(out, outcome)
	printField(out, "duration", outcome.call.duration.Round(time.Millisecond).String())
}

// printScoreChecks prints what the checks made of an answer that passed
// them: overall, the four scores, the verdicts and the quotes removed.
func printScoreChecks(out io.Writer, checked checkedAnswer) {
	printField(out, "overall", fmt.Sprintf("%.2f", checked.Overall))
	printField(out, "scores", describeScores(checked.Score.Categories))
	printField(out, "location", checked.Score.LocationVerdict)
	printField(out, "employment", checked.Score.EmploymentType)
	printField(out, "red flags", fmt.Sprint(len(checked.Score.RedFlags)))
	printField(out, "quotes removed", fmt.Sprint(checked.QuotesRemoved))
	printField(out, "summary", checked.Score.Summary)
	printField(out, "fits", orNone(checked.Score.Fits))
	printField(out, "gap", orNone(checked.Score.Gap))
}

// printDebugSummary prints one line per job, in the order they were sent,
// and the tokens of all calls together:
//
//	== all jobs ==
//	job 123:        overall 7.40, tech_fit 8, role_fit 7, seniority_fit 6, location_fit 9
//	job 456:        error: score: job 456 not found
//	tokens:         input 1400, cache write 0, cache read 2200, output 1000
func printDebugSummary(out io.Writer, outcomes []scoreOutcome) {
	fmt.Fprintln(out, "\n== all jobs ==")
	for _, outcome := range outcomes {
		result := fmt.Sprintf("overall %.2f, %s", outcome.checked.Overall, describeScores(outcome.checked.Score.Categories))
		if outcome.err != nil {
			result = "error: " + collapseSpaces(outcome.err.Error()) // one line, also for an API error of several lines
		}
		printField(out, fmt.Sprintf("job %d", outcome.job.ID), result)
	}
	printTokens(out, outcomes...)
}

// printTokens prints the tokens of outcomes, added up, as the API counts them.
func printTokens(out io.Writer, outcomes ...scoreOutcome) {
	var input, cacheWrite, cacheRead, output int64
	for _, outcome := range outcomes {
		answer := outcome.call.answer
		input += answer.uncachedInputTokens()
		cacheWrite += answer.Facts.CacheWriteTokens
		cacheRead += answer.CachedTokens
		output += answer.OutputTokens
	}
	printField(out, "tokens", fmt.Sprintf("input %d, cache write %d, cache read %d, output %d", input, cacheWrite, cacheRead, output))
}

// describeScores writes the four scores in one line: "tech_fit 8, role_fit 7, …".
func describeScores(categories ScoreCategories) string {
	return fmt.Sprintf("tech_fit %d, role_fit %d, seniority_fit %d, location_fit %d",
		categories.TechFit.Score, categories.RoleFit.Score, categories.SeniorityFit.Score, categories.LocationFit.Score)
}

// printField prints one "label: value" line, the values lined up:
// "overall:        7.40".
func printField(out io.Writer, label, value string) {
	fmt.Fprintf(out, "%-16s%s\n", label+":", value)
}

// printPart prints a titled block of text: "== answer ==", then text.
func printPart(out io.Writer, title, text string) {
	fmt.Fprintf(out, "\n== %s ==\n%s\n", title, orNone(text))
}

// orNone returns text, or "(none)" when text is "".
func orNone(text string) string {
	if text == "" {
		return "(none)"
	}
	return text
}
