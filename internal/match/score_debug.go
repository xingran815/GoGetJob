package match

// The debug run of the scoring stage (issues #58 and #64): `gogetjob score
// -job N[,N...]` sends jobs to the scorer now, one after another, and
// prints everything about each call. Before each scoring call it runs and
// prints the relevance check, unless it is switched off (#69). The rules
// and their tests are at the top of score_calls_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"gogetjob/internal/util"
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
// what the checks did and the call's facts (printScoreDebug). The relevance
// check comes first, unless it is switched off (debugRelevance). The job is
// scored whatever score it predicts: the debug run shows both answers.
//
// So it makes two calls, or one without the check. Each writes one
// score_calls row with is_debug = 1 and nothing else: no scores row, no
// state change, no alert, nothing for the caps per day.
//
// What went wrong with this job is in outcome.err. stopErr is an error that
// every following job would hit too.
func debugOneJob(ctx context.Context, db *sql.DB, cfg ScoreConfig, jobID int64, now time.Time, out io.Writer) (outcome scoreOutcome, stopErr error) {
	job, err := loadJobToScore(ctx, db, jobID)
	if err != nil {
		return scoreOutcome{job: detailedJob{ID: jobID}, err: err}, nil
	}

	if cfg.Relevance.Checker != nil {
		if err := debugRelevance(ctx, db, cfg, job, now, out); err != nil {
			return scoreOutcome{job: job, err: err}, err
		}
	}
	outcome = scoreOneJob(ctx, job, cfg)
	outcome.call.isDebug = true
	printScoreDebug(out, outcome) // first: a failed save must not hide a paid call
	if err := saveScoreCall(ctx, db, outcome, noScoresRow, now.UTC().Format(time.RFC3339)); err != nil {
		return outcome, err
	}
	if outcome.call.isSent {
		fmt.Fprintln(out, "\nsaved: one score_calls row per call (is_debug = 1); no scores row, no state change, not counted for score.max_per_day")
	}
	if errors.Is(outcome.err, ErrScoreSystemic) {
		return outcome, outcome.err
	}
	return outcome, nil
}

// debugRelevance sends one job to the relevance checker, prints the call
// and writes its score_calls row with is_debug = 1. The predicted score and
// a failed check are only printed. It returns an error that every following
// job would hit too.
func debugRelevance(ctx context.Context, db *sql.DB, cfg ScoreConfig, job detailedJob, now time.Time, out io.Writer) error {
	outcome := checkOneJob(ctx, job, cfg)
	outcome.call.isDebug = true
	printRelevanceDebug(out, outcome, cfg.Relevance.MinScore) // first: a failed save must not hide a paid call
	if err := saveScoreCall(ctx, db, outcome, noScoresRow, now.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	if errors.Is(outcome.err, ErrScoreSystemic) {
		return outcome.err
	}
	return nil
}

// loadJobToScore reads one job by id with what the scorer and the relevance
// checker read about it, whatever its state, listed or not. A NULL location,
// employment type or description reads as "", as in loadDetailedJobs.
func loadJobToScore(ctx context.Context, db *sql.DB, jobID int64) (detailedJob, error) {
	job := detailedJob{ID: jobID}
	var departmentsJSON string
	err := db.QueryRowContext(ctx, `
		SELECT c.name, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''),
		       j.is_listed = 0, COALESCE(j.description, ''), COALESCE(j.departments, '')
		FROM jobs j
		JOIN companies c ON c.id = j.company_id
		WHERE j.id = ?`, jobID).Scan(&job.Input.Company, &job.Input.Title, &job.Input.Location,
		&job.Input.EmploymentType, &job.Input.Hidden, &job.Input.Text, &departmentsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return detailedJob{}, fmt.Errorf("score: job %d not found", jobID)
	}
	if err != nil {
		return detailedJob{}, fmt.Errorf("score: load job %d: %w", jobID, err)
	}
	job.Departments, _ = util.DecodeList(departmentsJSON) // unreadable = missing, as in loadDetailedJobs
	return job, nil
}

// printRelevanceDebug prints one relevance check: the predicted score and
// what poll does with it (or the error), what was asked for, what the model
// read, and the call's facts.
func printRelevanceDebug(out io.Writer, outcome scoreOutcome, minScore float64) {
	fmt.Fprintln(out, "== relevance check ==")
	switch answer := outcome.relevance; {
	case outcome.err != nil:
		printField(out, "error", outcome.err.Error())
	case answer.PredictedScore < minScore:
		printField(out, "predicted", fmt.Sprintf("%.2f, below the cut line %g: poll drops this job (%s)", answer.PredictedScore, minScore, answer.dropReason()))
	default:
		printField(out, "predicted", fmt.Sprintf("%.2f, the cut line is %g: poll scores this job", answer.PredictedScore, minScore))
	}
	printRequest(out, outcome)
	printCallFacts(out, outcome)
	printPart(out, "relevance check: user message", outcome.call.answer.Facts.UserMessage)
	printPart(out, "relevance check: answer", outcome.call.answer.Text)
	fmt.Fprintln(out) // a blank line before the scoring call
}

// printRequest prints what one call asked for: prompt version, model,
// effort and max_tokens.
func printRequest(out io.Writer, outcome scoreOutcome) {
	answer, facts := outcome.call.answer, outcome.call.answer.Facts
	printField(out, "prompt version", orNone(answer.PromptVersion))
	printField(out, "request", fmt.Sprintf("model %s, effort %s, max_tokens %d", orNone(facts.RequestedModel), orNone(facts.Effort), facts.MaxTokens))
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
	printRequest(out, outcome)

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
	printCallFacts(out, outcome)
}

// printCallFacts prints how one sent call went: who answered, why it
// stopped, its ids, tokens and duration.
func printCallFacts(out io.Writer, outcome scoreOutcome) {
	answer, facts := outcome.call.answer, outcome.call.answer.Facts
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
// and the tokens of all scoring calls together:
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
