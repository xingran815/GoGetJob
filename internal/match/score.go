package match

import (
	"context"
	"crypto/sha256"
	_ "embed" // for //go:embed below
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const defaultAnthropicModel = anthropic.ModelClaudeSonnet5_5
const defaultAnthropicMaxTokens = 16000
const defaultAnthropicEffort = anthropic.OutputConfigEffortLow

// scorePrompt holds the scoring instructions (prompt score_v1). They are
// public and compiled into the binary; the private profile is added at start.
//
//go:embed score_v1.md
var scorePrompt string

// scorePromptPrefix starts every prompt_version. "v5" is the version of what
// every call asks: score_v1.md and scoreSchema. Raise it by hand when you
// edit one of them.
//
//	v1  score_v1.md, summary as the last field
//	v2  the same text, employment_type as the last field (#64)
//	v3  deal_breaker in each red flag, rules for it and for seniority_fit 0 to 2 (#63)
//	v4  not used here: #70 (PR #77) has made calls with it
//	v5  fits and gap, two short texts for the alert (#71)
const scorePromptPrefix = "score-v5-"

var (
	// ErrScoreSystemic means every job would fail the same way: stop the run.
	ErrScoreSystemic = errors.New("system failure, stop the run")
)

type anthropicConfig struct {
	maxTokens       int64
	model           string
	effort          anthropic.OutputConfigEffort
	isThinkingShown bool // ask for the summary of the model's thinking: the debug run only (#58)
}

// anthropicClient is the real Scorer: one Claude API call per job. The
// relevance check (relevance.go) uses it too, with its own prompt and schema.
type anthropicClient struct {
	client        *anthropic.Client
	config        anthropicConfig
	systemPrompt  string         // instructions + profile, joined once at the start
	promptVersion string         // version of the instructions + hash of the profile, in every ScoreAnswer
	schema        map[string]any // the answer the API must send, e.g. scoreSchema
	hasFallback   bool           // after a refusal the API asks another model; Haiku has no such model
}

// JobScore is the model's answer for one job, in the schema of
// docs/phase2-plan.html, section 8 (scoreSchema below). The model sends no
// overall score: Go computes it from the categories and the weights.
type JobScore struct {
	Categories      ScoreCategories `json:"categories"`
	RedFlags        []RedFlag       `json:"red_flags"`
	LocationVerdict string          `json:"location_verdict"` // "eligible", "unclear" or "not_eligible"
	EmploymentType  string          `json:"employment_type"`  // "full_time", "contract", "intern", "part_time" or "unknown"
	Salary          Salary          `json:"salary"`
	Summary         string          `json:"summary"` // 1 or 2 lines for the job page
	Fits            string          `json:"fits"`    // what speaks for the job, a few words for the alert; "" = nothing
	Gap             string          `json:"gap"`     // what speaks against it, a few words for the alert; "" = nothing
}

// ScoreCategories are the four questions the model answers about a job.
type ScoreCategories struct {
	TechFit      CriterionScore `json:"tech_fit"`      // do his skills match?
	RoleFit      CriterionScore `json:"role_fit"`      // is it the kind of work he wants?
	SeniorityFit CriterionScore `json:"seniority_fit"` // is the level right?
	LocationFit  CriterionScore `json:"location_fit"`  // can he work there?
}

// CriterionScore is the answer for one category.
type CriterionScore struct {
	Score    int      `json:"score"`    // 0 to 10, checked in decodeJobScore
	Evidence []string `json:"evidence"` // exact quotes from the job text
	Reason   string   `json:"reason"`
}

// RedFlag is one warning sign in the job text, e.g. "unpaid overtime expected".
type RedFlag struct {
	Flag          string `json:"flag"`
	Evidence      string `json:"evidence"`     // a quote from the job text
	IsDealBreaker bool   `json:"deal_breaker"` // the quote states a deal-breaker of the profile; false = a guess, or another warning sign
}

// Salary is what the job text says about pay.
type Salary struct {
	Text   *string `json:"text"`   // nil = the job text names no salary
	Source string  `json:"source"` // "job_text" or "none"
}

func newAnthropicConfig(maxTokens int64, model string, effort anthropic.OutputConfigEffort) anthropicConfig {
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}
	if model == "" {
		model = defaultAnthropicModel
	}
	if effort == "" {
		effort = defaultAnthropicEffort
	}
	return anthropicConfig{
		maxTokens: maxTokens,
		model:     model,
		effort:    effort,
	}
}

// newAnthropicClient joins scorePrompt and profile here, once, so every call
// sends the same system prompt and the cache can serve it.
func newAnthropicClient(config anthropicConfig, profile string) *anthropicClient {
	client := anthropic.NewClient()
	return &anthropicClient{
		client:        &client,
		config:        config,
		systemPrompt:  scorePrompt + "\nThe user's profile:\n" + profile,
		promptVersion: promptVersion(profile),
		schema:        scoreSchema,
		hasFallback:   true,
	}
}

// NewAnthropicScorer is the real scorer for poll. It reads the profile at
// profilePath (an error when it is missing or empty) and asks model, at
// effort, about each job; "" means the default (defaultAnthropicModel,
// defaultAnthropicEffort). The SDK reads the key from ANTHROPIC_API_KEY.
func NewAnthropicScorer(model string, effort anthropic.OutputConfigEffort, profilePath string) (Scorer, error) {
	profile, err := readScoreProfile(profilePath)
	if err != nil {
		return nil, err
	}
	return newAnthropicClient(newAnthropicConfig(0, model, effort), profile), nil
}

// NewAnthropicDebugScorer is NewAnthropicScorer for the debug run
// (`gogetjob score -job N`, #58): it also asks for the summary of the
// model's thinking (thinking: adaptive, display "summarized"). The scorer
// of poll sends no thinking field; the current models (Sonnet 5.5, Opus
// 5.5) then think adaptively too, so only what is shown differs.
func NewAnthropicDebugScorer(model string, effort anthropic.OutputConfigEffort, profilePath string) (Scorer, error) {
	profile, err := readScoreProfile(profilePath)
	if err != nil {
		return nil, err
	}
	config := newAnthropicConfig(0, model, effort)
	config.isThinkingShown = true
	return newAnthropicClient(config, profile), nil
}

// readScoreProfile reads the private profile (profile/score-profile.md,
// git-ignored) that every job is scored against. A missing or empty file
// is an error: it must stop the start, not fail every job one by one.
func readScoreProfile(path string) (string, error) {
	profile, err := readTextFile(path)
	if err != nil {
		return "", fmt.Errorf("read score profile: %w", err)
	}
	if profile == "" {
		return "", fmt.Errorf("score profile %s is empty: write your experience, skills and wishes into it", path)
	}
	return profile, nil
}

// readTextFile returns the text of a file without the white space around it.
func readTextFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	return strings.TrimSpace(string(data)), err
}

// promptVersion is the value for scores.prompt_version, e.g.
// "score-v5-3fa2c9e1": scorePromptPrefix + the first 8 hex digits of the
// profile's SHA-256. Editing the profile changes it by itself.
func promptVersion(profile string) string {
	return scorePromptPrefix + profileHash(profile)
}

// profileHash is the first 8 hex digits of the profile's SHA-256.
func profileHash(profile string) string {
	sum := sha256.Sum256([]byte(profile))
	return hex.EncodeToString(sum[:])[:8]
}

// Score sends one job to the model and returns its answer text as it came:
// the stage decodes and checks it (checkAnswer). With an error too, the
// answer holds what came back, for score_calls (#58): the request's facts
// always; text, model, tokens and ids when an answer came (a refusal, a
// cut-off answer). The rules and their tests are at the top of
// score_real_test.go and score_calls_test.go.
func (c *anthropicClient) Score(ctx context.Context, job JobToScore) (ScoreAnswer, error) {
	return c.ask(ctx, formatJobMessage(job))
}

// ask sends one user message and returns the answer and the call's facts,
// as Score describes.
func (c *anthropicClient) ask(ctx context.Context, userMessage string) (ScoreAnswer, error) {
	answer := ScoreAnswer{
		PromptVersion: c.promptVersion,
		Facts: ScoreCallFacts{
			SystemPrompt:   c.systemPrompt,
			UserMessage:    userMessage,
			RequestedModel: c.config.model,
			Effort:         string(c.config.effort),
			MaxTokens:      c.config.maxTokens,
		},
	}
	message, requestID, err := c.sendMessage(ctx, userMessage)
	answer.Facts.RequestID = requestID
	if err != nil {
		return answer, err
	}
	addMessageFacts(&answer, message)
	return answer, checkStopReason(message)
}

// addMessageFacts copies what the API's answer says into answer: text,
// model, tokens, stop reason, refusal category, message id and the
// thinking summary.
func addMessageFacts(answer *ScoreAnswer, message *anthropic.BetaMessage) {
	// After a refusal fallback, usage counts only the model that answered:
	// the attempt that declined is billed, but not counted here (rare; its
	// tokens are in usage.iterations).
	usage := message.Usage
	answer.Text, answer.Facts.ThinkingSummary = readContentTexts(message)
	answer.Model = message.Model // after a refusal fallback: the model that took over
	answer.InputTokens = usage.InputTokens + usage.CacheCreationInputTokens + usage.CacheReadInputTokens
	answer.CachedTokens = usage.CacheReadInputTokens
	answer.OutputTokens = usage.OutputTokens
	answer.Facts.CacheWriteTokens = usage.CacheCreationInputTokens
	answer.Facts.StopReason = string(message.StopReason)
	answer.Facts.RefusalCategory = string(message.StopDetails.Category)
	answer.Facts.MessageID = message.ID
}

// sendMessage sends one job's user message: the system prompt with the
// cache mark first, then everything about the job, so the cache can serve
// the start of every call. fallbacks "default" (only with hasFallback): when
// the model declines for a safety reason, the API asks another model in the
// same call (a beta, hence Beta.Messages). requestID is the request-id header of the API's
// last answer, also with an error; "" when none came.
func (c *anthropicClient) sendMessage(ctx context.Context, userMessage string) (message *anthropic.BetaMessage, requestID string, err error) {
	messageParams := anthropic.BetaMessageNewParams{
		Model:     c.config.model,
		MaxTokens: c.config.maxTokens,
		Messages: []anthropic.BetaMessageParam{
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(userMessage)),
		},
		System: []anthropic.BetaTextBlockParam{{
			Text:         c.systemPrompt,                                // the same bytes on every call
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(), // the mark
		}},
		OutputConfig: anthropic.BetaOutputConfigParam{
			Effort: anthropic.BetaOutputConfigEffort(c.config.effort),
			Format: anthropic.BetaJSONOutputFormatParam{
				Schema: c.schema,
			},
		},
	}
	if c.hasFallback {
		messageParams.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		messageParams.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
	}
	if c.config.isThinkingShown {
		// The debug run only: the request of poll stays as it was.
		messageParams.Thinking = anthropic.BetaThinkingConfigParamUnion{
			OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{
				Display: anthropic.BetaThinkingConfigAdaptiveDisplaySummarized,
			},
		}
	}
	// The SDK retries a failed attempt twice; the middleware keeps the HTTP
	// status of the last answer, for sortAPIError, and its request-id.
	lastStatus := 0
	recordAnswer := option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		requestID = "" // an attempt without an answer must not keep the id of the one before
		res, err := next(req)
		if res != nil {
			lastStatus = res.StatusCode
			requestID = res.Header.Get("request-id")
		}
		return res, err
	})
	message, err = c.client.Beta.Messages.New(ctx, messageParams, recordAnswer)
	if err != nil {
		return nil, requestID, sortAPIError(err, lastStatus)
	}
	return message, requestID, nil
}

// formatJobMessage writes the user message: what the model reads about one
// job. An unknown location or employment type reads "unknown":
//
//	Company: Examplo Compute
//	Title: GPU Inference Engineer
//	Location: Remote (Freedonia)
//	Employment type: Full-time
//	On the public job board: yes
//
//	Job text:
//	Write and tune CUDA kernels …
func formatJobMessage(job JobToScore) string {
	onPublicBoard := "yes"
	if job.Hidden {
		onPublicBoard = "no, the company hid it"
	}
	lines := []string{
		"Company: " + job.Company,
		"Title: " + job.Title,
		"Location: " + orUnknown(job.Location),
		"Employment type: " + orUnknown(job.EmploymentType),
		"On the public job board: " + onPublicBoard,
		"",
		"Job text:",
		job.Text,
	}
	return strings.Join(lines, "\n")
}

// orUnknown returns value, or "unknown" when value is "".
func orUnknown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

// sortAPIError puts an error from the score call on one of two piles.
// lastStatus is the HTTP status of the last answer the API sent (0: none):
//
//	400, 401, 402, 403, 404, 429, 529     → systemic (wraps ErrScoreSystemic): stop the run
//	deadline, while waiting after 429/529 → systemic
//	no connection (network, DNS)          → systemic
//	anything else, e.g. 500 or deadline   → this job only (attempts + 1)
//
// 402 (billing) and 403 (no permission) are about the account, not the
// job (#55): every following call would fail the same way.
//
// 404 (wrong model name) and 529 (API overloaded) are not named in #28:
// every job would hit them, so they are systemic too. Every 400 is
// systemic (#39): one job's text cannot cause one, because the stage
// never sends a text over maxScoreTextLength.
//
// A systemic error leaves the job untouched, so it is tried again in the
// next run. Counted against the job instead, an hour without network would
// use up the three attempts of every job it hit, and they would be stuck.
func sortAPIError(err error, lastStatus int) error {
	if err == nil {
		return nil
	}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusBadRequest:
			return fmt.Errorf("the API rejected the request (400): %w: %w", ErrScoreSystemic, err)
		case http.StatusUnauthorized:
			return fmt.Errorf("wrong Anthropic API key (401): %w: %w", ErrScoreSystemic, err)
		case http.StatusPaymentRequired:
			return fmt.Errorf("billing problem at Anthropic (402), check the credit balance: %w: %w", ErrScoreSystemic, err)
		case http.StatusForbidden:
			return fmt.Errorf("the API key may not use this model (403), check the key's workspace and score.model (relevance check: score.relevance.model): %w: %w", ErrScoreSystemic, err)
		case http.StatusTooManyRequests:
			return fmt.Errorf("rate limited by the API (429): %w: %w", ErrScoreSystemic, err)
		case http.StatusNotFound:
			return fmt.Errorf("model cannot be reached (404): %w: %w", ErrScoreSystemic, err)
		case statusOverloaded:
			return fmt.Errorf("API is overloaded (529): %w: %w", ErrScoreSystemic, err)
		}
	}

	// The deadline came while the SDK waited to retry a 429 or 529: it waits
	// as long as the API's retry-after header says, with no upper limit.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		if lastStatus == http.StatusTooManyRequests || lastStatus == statusOverloaded {
			return fmt.Errorf("API answered %d and the call ran out of time waiting to retry: %w: %w", lastStatus, ErrScoreSystemic, err)
		}
		return fmt.Errorf("score call: %w", err)
	}

	// No answer at all, after the SDK's retries: the network or DNS is down.
	var netErr net.Error
	if errors.As(err, &netErr) {
		return fmt.Errorf("no connection to the Anthropic API, check the network: %w: %w", ErrScoreSystemic, err)
	}
	return fmt.Errorf("score call: %w", err)
}

// statusOverloaded is the HTTP status the API sends when it is overloaded.
// net/http has no name for it.
const statusOverloaded = 529

// readContentTexts returns the text of the answer's first text block, and
// the thinking blocks' text joined, if the API sent any (the debug run
// asks for the summary: isThinkingShown). "" = no such block or text.
func readContentTexts(message *anthropic.BetaMessage) (answerText, thinkingSummary string) {
	var thinkingTexts []string
	hasAnswerText := false
	for _, block := range message.Content {
		switch block := block.AsAny().(type) {
		case anthropic.BetaTextBlock:
			if !hasAnswerText {
				answerText, hasAnswerText = block.Text, true
			}
		case anthropic.BetaThinkingBlock:
			if block.Thinking != "" {
				thinkingTexts = append(thinkingTexts, block.Thinking)
			}
		}
	}
	return answerText, strings.Join(thinkingTexts, "\n\n")
}

// checkStopReason reads why the model stopped. Only end_turn with a text
// block is a finished answer. A refusal, a cut-off answer or another stop
// reason is an error for this job, never systemic. A refusal comes back
// when the fallback model declined too, or could not run (rate limited or
// overloaded: then the API may name another model).
func checkStopReason(message *anthropic.BetaMessage) error {
	switch message.StopReason {
	case anthropic.BetaStopReasonMaxTokens:
		return errors.New("answer cut off at max_tokens: raise defaultAnthropicMaxTokens (score.go) or lower score.effort; for a relevance check raise relevanceMaxTokens (relevance.go)")
	case anthropic.BetaStopReasonRefusal:
		details := message.StopDetails
		err := fmt.Errorf("model %s refused (category %q), and no fallback model answered", message.Model, details.Category)
		if details.RecommendedModel != "" {
			err = fmt.Errorf("%w; the API recommends %s", err, details.RecommendedModel)
		}
		return err
	case anthropic.BetaStopReasonEndTurn:
		for _, block := range message.Content {
			if _, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
				return nil
			}
		}
		return errors.New("answer has no text block")
	default:
		return fmt.Errorf("unexpected stop reason: %s", message.StopReason)
	}
}

// criterionSchema is one category in scoreSchema (CriterionScore).
// minimum/maximum are not supported here, so decodeJobScore checks 0 to 10.
var criterionSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"score": map[string]any{"type": "integer", "description": "0 to 10"},
		"evidence": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": "exact quotes from the job text",
		},
		"reason": map[string]any{"type": "string"},
	},
	"required":             []string{"score", "evidence", "reason"},
	"additionalProperties": false,
}

// scoreProperties are the fields of the answer, in the order the model
// writes them: JSON keeps the order of a struct's fields, but sorts the
// keys of a map.
//
// The last field must have a fixed list of values (enum): with the summary
// last, 8 % of the summaries ended in junk like "}</br>" (#64). It is not
// location_verdict: after the summary, that came out stricter.
type scoreProperties struct {
	Categories      any `json:"categories"`
	LocationVerdict any `json:"location_verdict"`
	RedFlags        any `json:"red_flags"`
	Salary          any `json:"salary"`
	Summary         any `json:"summary"`
	Fits            any `json:"fits"`
	Gap             any `json:"gap"`
	EmploymentType  any `json:"employment_type"`
}

// redFlagProperties are the fields of one red flag, in the order the model
// writes them: it judges deal_breaker after it has written the quote.
type redFlagProperties struct {
	Evidence    any `json:"evidence"`
	Flag        any `json:"flag"`
	DealBreaker any `json:"deal_breaker"`
}

// scoreSchema is the answer the API must send (JobScore), as in
// docs/phase2-plan.html, section 8. Every object needs
// additionalProperties: false.
var scoreSchema = map[string]any{
	"type": "object",
	"properties": scoreProperties{
		Categories: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tech_fit":      criterionSchema,
				"role_fit":      criterionSchema,
				"seniority_fit": criterionSchema,
				"location_fit":  criterionSchema,
			},
			"required":             []string{"tech_fit", "role_fit", "seniority_fit", "location_fit"},
			"additionalProperties": false,
		},
		LocationVerdict: map[string]any{"type": "string", "enum": []string{"eligible", "unclear", "not_eligible"}},
		RedFlags: map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": redFlagProperties{
					Evidence:    map[string]any{"type": "string"},
					Flag:        map[string]any{"type": "string"},
					DealBreaker: map[string]any{"type": "boolean"},
				},
				"required":             []string{"evidence", "flag", "deal_breaker"},
				"additionalProperties": false,
			},
		},
		Salary: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text":   map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}},
				"source": map[string]any{"type": "string", "enum": []string{"job_text", "none"}},
			},
			"required":             []string{"text", "source"},
			"additionalProperties": false,
		},
		Summary:        map[string]any{"type": "string", "description": "1 or 2 lines about the job"},
		Fits:           map[string]any{"type": "string", "description": "what speaks for the job, at most 60 characters"},
		Gap:            map[string]any{"type": "string", "description": "what speaks against the job, at most 60 characters"},
		EmploymentType: map[string]any{"type": "string", "enum": []string{"full_time", "contract", "intern", "part_time", "unknown"}},
	},
	"required":             []string{"categories", "location_verdict", "red_flags", "salary", "summary", "fits", "gap", "employment_type"},
	"additionalProperties": false,
}
