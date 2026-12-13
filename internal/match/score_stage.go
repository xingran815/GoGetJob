package match

// The scoring stage (issue #28): each job in state 'detailed' goes to a
// Scorer once; the stage checks the answer and saves it in scores. The
// rules and their tests are at the top of score_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// maxScoreAttempts is how many failed calls a job gets. After that the
// stage leaves it 'detailed' and counts it as stuck, until its content
// changes (the upsert then sets attempts back to 0).
const maxScoreAttempts = 3

// scoreDay is the window of the cap per day: it counts the scores rows
// made in the last 24 hours, so no 24 hours ever hold more than the cap,
// also across midnight.
const scoreDay = 24 * time.Hour

// A category score must be in this range. The schema cannot say so
// (structured outputs ignore minimum and maximum), so decodeJobScore checks.
const (
	minCategoryScore = 0
	maxCategoryScore = 10
)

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
	InputTokens   int64  // every input token, cached ones included (not TokenUsage.InputTokens) → input_tokens
	CachedTokens  int64  // input tokens read from the prompt cache → cached_tokens
	OutputTokens  int64  // tokens the model wrote, thinking included → output_tokens
}

// ScoreConfig is what the scoring stage needs for one run (config.yaml:
// score.*). The two caps guard the money: a bug that sends the same jobs
// again and again still makes only so many calls.
type ScoreConfig struct {
	MaxPerRun      int           // most scoring calls in one run; 0 = none
	MaxPerDay      int           // most scores rows made in scoreDay; failed calls do not count
	RequestTimeout time.Duration // deadline of one call; must be > 0
	Workers        int           // most calls running at the same time; the loop makes one at a time for now
	Weights        ScoreWeights  // how much each category counts in overall
}

// ScoreWeights says how much each category counts in overall
// (config.yaml: score.weights). When the four add up to 1, overall stays
// in 0 to 10. Changing a weight needs no new call: overall is computed in Go.
type ScoreWeights struct {
	TechFit      float64 // weight of tech_fit, e.g. 0.40
	RoleFit      float64 // weight of role_fit, e.g. 0.25
	SeniorityFit float64 // weight of seniority_fit, e.g. 0.20
	LocationFit  float64 // weight of location_fit, e.g. 0.15
}

// detailedJob is one job waiting in state 'detailed', with what the
// scorer reads about it.
type detailedJob struct {
	ID       int64      // jobs.id
	Attempts int        // failed calls so far; always < maxScoreAttempts
	Input    JobToScore // what the scorer is given
}

// scoreJobs sends the jobs to the scorer one at a time, in the order given.
func scoreJobs(ctx context.Context, scorer Scorer, jobs []detailedJob, cfg ScoreConfig) error {
	for _, job := range jobs {
		// Not saved yet: the next steps save the answer or the error.
		_, _ = callScorer(ctx, scorer, job.Input, cfg.RequestTimeout)
	}
	return nil
}

// allowedCalls is how many scoring calls this run may make: the smaller of
// the cap per run and what is left of the cap per day, never below 0.
//
//	140 rows in the last 24 h · caps 25 and 150 → min(25, 150 − 140) = 10
//	140 rows · the cap per day lowered to 100   → min(25, −40) → 0
//
// Never below 0: SQLite reads a negative LIMIT as "no limit".
func allowedCalls(ctx context.Context, db *sql.DB, cfg ScoreConfig, now time.Time) (int, error) {
	// Both times are UTC RFC 3339 text, so they compare correctly as strings.
	since := now.Add(-scoreDay).UTC().Format(time.RFC3339)
	var madeToday int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM scores
		WHERE created_at > ?`, since).Scan(&madeToday); err != nil {
		return 0, fmt.Errorf("score: count the scores of the last 24 h: %w", err)
	}
	return max(0, min(cfg.MaxPerRun, cfg.MaxPerDay-madeToday)), nil
}

// loadDetailedJobs returns at most limit listed jobs in state 'detailed'
// that are not stuck, newest first (the job seen first comes last). A
// delisted job is left alone: nobody can apply to it. A hidden job
// (is_listed = 0) is loaded like any other.
func loadDetailedJobs(ctx context.Context, db *sql.DB, limit int) ([]detailedJob, error) {
	// COALESCE: a NULL location, employment type or description is
	// missing data, read as "".
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, a.attempts, c.name, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''),
		       j.is_listed = 0, COALESCE(j.description, '')
		FROM applications a
		JOIN jobs j      ON j.id = a.job_id
		JOIN companies c ON c.id = j.company_id
		WHERE a.state = ?
		  AND j.delisted_at IS NULL
		  AND a.attempts < ?
		ORDER BY j.first_seen_at DESC, j.id DESC
		LIMIT ?`, stateDetailed, maxScoreAttempts, limit)
	if err != nil {
		return nil, fmt.Errorf("score: load detailed jobs: %w", err)
	}
	defer rows.Close()

	var jobs []detailedJob
	for rows.Next() {
		var job detailedJob
		if err := rows.Scan(&job.ID, &job.Attempts, &job.Input.Company, &job.Input.Title, &job.Input.Location,
			&job.Input.EmploymentType, &job.Input.Hidden, &job.Input.Text); err != nil {
			return nil, fmt.Errorf("score: load detailed jobs: scan: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("score: load detailed jobs: %w", err)
	}
	return jobs, nil
}

// callScorer makes one call with its own deadline. It is a function of its
// own so that defer cancel() runs after each call, not at the end of the run.
func callScorer(ctx context.Context, scorer Scorer, job JobToScore, timeout time.Duration) (ScoreAnswer, error) {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return scorer.Score(callCtx, job)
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
