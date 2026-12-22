package match

// The real relevance checker (issue #69): what it sends about a job, and
// how its answer is read. The model predicts the four scores that the scorer
// would give, and Go computes the overall score from them. The step of the
// scoring stage that decides with it is in relevance_stage.go. The rules and
// their tests are in relevance_test.go.

import (
	"context"
	_ "embed" // for //go:embed below
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// The request of one check. The model can be set in config.yaml
// (score.relevance.model).
const (
	defaultRelevanceModel = anthropic.ModelClaudeHaiku5_5
	relevanceEffort       = anthropic.OutputConfigEffortMedium // at low the model often skips thinking, and then scores good jobs too low
	relevanceMaxTokens    = 2000                               // the answer has about 60 tokens; the rest is room for thinking
)

// maxCheckTextLength is how many characters of a job text the checker reads.
// About 6 % of the job texts are longer; in the test none of the good ones
// among them was dropped.
const maxCheckTextLength = 8000

// relevancePrompt holds the public instructions of the check. The private
// profile is added at start. The code must match what the text promises: the
// four scores are added up (ScoreWeights), and level or place 0 to 2, or a
// deal-breaker, marks the job as ruled out (ruledOutBy).
//
//go:embed relevance_v5.md
var relevancePrompt string

// relevancePromptPrefix starts every prompt_version of a check; the hash of
// the profile follows. "v5" is the version of relevance_v5.md and
// checkSchema. Raise it by hand when you edit one of them.
const relevancePromptPrefix = "relevance-v5-"

// relevanceAnswer is the model's answer about one job, in checkSchema, and
// the score that Go computes from it. The four scores predict those of the
// scorer (ScoreCategories), 0 to 10 each.
type relevanceAnswer struct {
	Work        string `json:"work"`         // what the person does all day
	Skills      int    `json:"skills"`       // predicts tech_fit
	Role        int    `json:"role"`         // predicts role_fit
	Level       int    `json:"level"`        // predicts seniority_fit
	Place       int    `json:"place"`        // predicts location_fit
	DealBreaker string `json:"deal_breaker"` // dealBreakerYes or dealBreakerNo

	PredictedScore float64 `json:"-"` // the predicted overall (computePredictedScore)
}

// Values of relevanceAnswer.DealBreaker.
const (
	dealBreakerYes = "yes" // the text states a deal-breaker of the profile
	dealBreakerNo  = "no"
)

// ruledOutMaxPlace: a place score this low means that the profile rules out
// every place of the job, like ruledOutMaxSeniorityFit for the level.
const ruledOutMaxPlace = 2

// ruledOutPenalty is what a job that is ruled out loses of its predicted
// score. Not the cap of computeOverall: the cheap model's mark is sometimes
// wrong, and with the cap one wrong mark would drop a very good job at any
// useful cut line. So a promising job still reaches the scorer, which
// applies the real cap; a weak one is dropped.
const ruledOutPenalty = 1.0

// checkProperties are the fields of checkSchema, in the order the model
// writes them (a map would sort them).
type checkProperties struct {
	Work        any `json:"work"`
	Skills      any `json:"skills"`
	Role        any `json:"role"`
	Level       any `json:"level"`
	Place       any `json:"place"`
	DealBreaker any `json:"deal_breaker"`
}

// checkSchema is the answer the API must send (relevanceAnswer). The API
// does not enforce "0 to 10", so decodeRelevance checks.
var checkSchema = map[string]any{
	"type": "object",
	"properties": checkProperties{
		Work:        map[string]any{"type": "string"},
		Skills:      map[string]any{"type": "integer", "description": "0 to 10"},
		Role:        map[string]any{"type": "integer", "description": "0 to 10"},
		Level:       map[string]any{"type": "integer", "description": "0 to 10"},
		Place:       map[string]any{"type": "integer", "description": "0 to 10"},
		DealBreaker: map[string]any{"type": "string", "enum": []string{dealBreakerYes, dealBreakerNo}},
	},
	"required":             []string{"work", "skills", "role", "level", "place", "deal_breaker"},
	"additionalProperties": false,
}

// anthropicChecker is the real RelevanceChecker: one Claude API call per job.
type anthropicChecker struct {
	client *anthropicClient
}

// NewAnthropicRelevanceChecker is the real checker for poll. It reads the
// private profile at profilePath (an error when it is missing or empty):
// the scorer's own, as the check predicts the scorer's answer. It asks model
// about each job; "" means defaultRelevanceModel. The SDK reads the key from
// ANTHROPIC_API_KEY.
func NewAnthropicRelevanceChecker(model, profilePath string) (RelevanceChecker, error) {
	profile, err := readScoreProfile(profilePath)
	if err != nil {
		return nil, err
	}
	if model == "" {
		model = defaultRelevanceModel
	}
	client := anthropic.NewClient()
	return anthropicChecker{&anthropicClient{
		client:        &client,
		config:        newAnthropicConfig(relevanceMaxTokens, model, relevanceEffort),
		systemPrompt:  relevancePrompt + "\n<profile>\n" + profile + "\n</profile>\n",
		promptVersion: relevancePromptPrefix + profileHash(profile),
		schema:        checkSchema,
	}}, nil
}

// CheckRelevance sends one job to the model and returns its answer text as
// it came: the stage decodes it (decodeRelevance). Errors and facts are
// those of anthropicClient.Score.
func (c anthropicChecker) CheckRelevance(ctx context.Context, job JobToCheck) (ScoreAnswer, error) {
	return c.client.ask(ctx, formatCheckMessage(job))
}

// decodeRelevance reads the model's answer text and computes the predicted
// score. An answer that does not parse, a missing field or a value that is
// not allowed is an error: a broken answer must never drop a job.
func decodeRelevance(text string, weights ScoreWeights) (relevanceAnswer, error) {
	// A missing score would read 0, the worst one, so each starts with a
	// score that is not allowed.
	const missing = minCategoryScore - 1
	answer := relevanceAnswer{Skills: missing, Role: missing, Level: missing, Place: missing}
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		return relevanceAnswer{}, fmt.Errorf("decode the answer: %w", err)
	}

	if strings.TrimSpace(answer.Work) == "" {
		return relevanceAnswer{}, errors.New("broken answer: work is missing")
	}
	scores := []struct {
		name  string
		score int
	}{
		{"skills", answer.Skills},
		{"role", answer.Role},
		{"level", answer.Level},
		{"place", answer.Place},
	}
	for _, field := range scores {
		if field.score < minCategoryScore || field.score > maxCategoryScore {
			return relevanceAnswer{}, fmt.Errorf("broken answer: %s is missing or not in %d to %d", field.name, minCategoryScore, maxCategoryScore)
		}
	}
	answer.DealBreaker = strings.ToLower(answer.DealBreaker) // "No" is a clear answer too
	if answer.DealBreaker != dealBreakerYes && answer.DealBreaker != dealBreakerNo {
		return relevanceAnswer{}, fmt.Errorf("broken answer: deal_breaker is %q, want %q or %q", answer.DealBreaker, dealBreakerYes, dealBreakerNo)
	}
	answer.PredictedScore = computePredictedScore(answer, weights)
	return answer, nil
}

// computePredictedScore is computeOverall for a check: the same weights, but
// a job that is ruled out loses ruledOutPenalty instead of being capped.
//
//	skills 9, role 9, level 7, place 6 → 8.15
//	the same with place 1              → 7.4 − 1 = 6.4
func computePredictedScore(answer relevanceAnswer, weights ScoreWeights) float64 {
	score := weights.weightedSum(answer.Skills, answer.Role, answer.Level, answer.Place)
	if answer.ruledOutBy() != "" {
		score = max(0, score-ruledOutPenalty) // never below 0: a cut line of 0 drops nothing
	}
	// Only the noise of float64 goes: scores 2, 6, 4, 6 are 4 on paper, but
	// add up to 3.9999999999999996, which is below a cut line of 4.
	return math.Round(score*1e9) / 1e9
}

// ruledOutBy names what rules the job out by the model's answer: "place",
// "level" or "deal-breaker", the first that fits; "" = nothing.
func (answer relevanceAnswer) ruledOutBy() string {
	switch {
	case answer.Place <= ruledOutMaxPlace:
		return "place"
	case answer.Level <= ruledOutMaxSeniorityFit:
		return "level"
	case answer.DealBreaker == dealBreakerYes:
		return "deal-breaker"
	default:
		return ""
	}
}

// formatCheckMessage writes the user message of a check. A missing field
// reads "unknown". The job text is one line, cut after maxCheckTextLength:
//
//	Title: GPU Inference Engineer
//	Company: Examplo Compute
//	Location: Remote (Freedonia)
//	Employment type: Full-time
//	Departments: Inference, Platform
//
//	Job text:
//	Write and tune CUDA kernels …
func formatCheckMessage(job JobToCheck) string {
	lines := []string{
		"Title: " + job.Title,
		"Company: " + job.Company,
		"Location: " + orUnknown(job.Location),
		"Employment type: " + orUnknown(job.EmploymentType),
		"Departments: " + orUnknown(strings.Join(job.Departments, ", ")),
		"",
		"Job text:",
		firstCharacters(collapseSpaces(job.Text), maxCheckTextLength),
	}
	return strings.Join(lines, "\n")
}

// firstCharacters returns the first count characters of text (not bytes:
// "ü" is one character).
func firstCharacters(text string, count int) string {
	characters := []rune(text)
	return string(characters[:min(count, len(characters))])
}
