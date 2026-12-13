package match

// The scoring stage (issue #28): each job in state 'detailed' goes to a
// Scorer once; the stage checks the answer and saves it in scores. The
// rules and their tests are at the top of score_test.go.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// A category score must be in this range. The schema cannot say so
// (structured outputs ignore minimum and maximum), so decodeJobScore checks.
const (
	minCategoryScore = 0
	maxCategoryScore = 10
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
