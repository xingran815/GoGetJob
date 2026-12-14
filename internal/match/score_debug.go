package match

// The debug run of the scoring stage (issue #58): `gogetjob score -job N`
// sends one job to the scorer now and prints everything about the call.
// The rules and their tests are at the top of score_calls_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"
)

// RunScoreDebug sends job jobID to cfg.Scorer now, whatever its state, and
// prints to out what went in, what came back, what the checks did and the
// call's facts (printScoreDebug). It writes one score_calls row with
// is_debug = 1 and nothing else: no scores row, no state change, no alert,
// nothing for the cap per day. It uses cfg.RequestTimeout and cfg.Weights.
//
// An unknown job id is an error, and so is a call or a check that failed:
// that error is returned after it was printed and recorded. now is written
// to score_calls.called_at.
func RunScoreDebug(ctx context.Context, db *sql.DB, cfg ScoreConfig, jobID int64, now time.Time, out io.Writer) error {
	if cfg.Scorer == nil {
		return errors.New("score: no scorer configured")
	}
	job, err := loadJobToScore(ctx, db, jobID)
	if err != nil {
		return err
	}

	outcome := scoreOneJob(ctx, job, cfg)
	outcome.call.isDebug = true
	printScoreDebug(out, outcome) // first: a failed save must not hide a paid call
	if err := saveScoreCall(ctx, db, outcome, noScoresRow, now.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	if outcome.call.isSent {
		fmt.Fprintln(out, "\nsaved: one score_calls row (is_debug = 1); no scores row, no state change, not counted for score.max_per_day")
	}
	return outcome.err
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
	printField(out, "tokens", fmt.Sprintf("input %d, cache write %d, cache read %d, output %d",
		answer.uncachedInputTokens(), facts.CacheWriteTokens, answer.CachedTokens, answer.OutputTokens))
	printField(out, "duration", outcome.call.duration.Round(time.Millisecond).String())
}

// printScoreChecks prints what the checks made of an answer that passed
// them: overall, the four scores, the verdicts and the quotes removed.
func printScoreChecks(out io.Writer, checked checkedAnswer) {
	categories := checked.Score.Categories
	printField(out, "overall", fmt.Sprintf("%.2f", checked.Overall))
	printField(out, "scores", fmt.Sprintf("tech_fit %d, role_fit %d, seniority_fit %d, location_fit %d",
		categories.TechFit.Score, categories.RoleFit.Score, categories.SeniorityFit.Score, categories.LocationFit.Score))
	printField(out, "location", checked.Score.LocationVerdict)
	printField(out, "employment", checked.Score.EmploymentType)
	printField(out, "red flags", fmt.Sprint(len(checked.Score.RedFlags)))
	printField(out, "quotes removed", fmt.Sprint(checked.QuotesRemoved))
	printField(out, "summary", checked.Score.Summary)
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
