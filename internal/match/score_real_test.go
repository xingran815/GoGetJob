package match

// Tests for issue #39: the real scorer (the Anthropic client of score.go)
// used as the stage's Scorer. Each test sends a job through Score to a
// fake Anthropic API (httptest, see newFakeAnthropicAPI) and checks what
// went out (the request) and what came back (the ScoreAnswer or the
// error). newRealScorer (adapter_test.go) builds the client.
//
//	test ──Score(job)──▶ client ──request──▶ fake API (records it)
//	     ◀─ScoreAnswer── client ◀──answer─── fake API (made up)
//
// Rules these tests check (#39, and the owner's decisions of 2026-12-13):
//
//   - Score gives back the answer text as the model sent it. Only the
//     stage decodes and checks it (checkAnswer): text that is not JSON is
//     still a ScoreAnswer from Score, not an error.
//   - Model = the model that answered (the answer's "model" field); after a
//     refusal fallback it is not score.model. PromptVersion =
//     promptVersion(profile). InputTokens = every input token: not cached
//     + written to the cache + read from the cache. CachedTokens = read
//     from the cache.
//   - The stop reason first: refusal, max_tokens, any reason but end_turn,
//     or no text block → an error for this job, never systemic.
//   - HTTP 400, 401, 402, 403, 404, 429, 529 → systemic (wraps
//     ErrScoreSystemic); 500 → this job only. Both keep the API's error
//     and its status. 402 and 403 also say what to check (#55).
//     Every 400 stays systemic: the stage keeps a too-long job text away
//     from the API (score_text_limit_test.go).
//   - Score keeps to ctx: a call past its deadline is an error for this
//     job, never systemic. But no answer the job could cause is systemic:
//     the deadline while the SDK waits to retry a 429 or 529, or no
//     connection at all (network, DNS).
//   - The request: one system block = scorePrompt + profile with the cache
//     mark, the same bytes for every job. The user message carries the
//     company, title, location, employment type, hidden flag and job text;
//     none of them is in the system prompt. model and effort from the
//     config (left out: claude-sonnet-5-5, low), the answer format
//     scoreSchema, whose last field has a fixed list of values (#64),
//     whose categories ask for the score first (#70) and whose red flags
//     need deal_breaker (#63), fallbacks "default" and the
//     beta server-side-fallback-2026-07-01.
//
// What these tests leave open: how the user message is laid out
// (formatJobMessage) and max_tokens.
//
// Run them with: go test ./internal/match/ -run RealScorer
// All companies, jobs, profiles and answers here are made up. No network.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// ---------------------------------------------------------------------------
// 1. A recorded answer (testdata/score_answer.json) becomes a ScoreAnswer:
//    the text as it came, the model, the prompt version, the tokens
// ---------------------------------------------------------------------------

func TestRealScorer_RecordedAnswerBecomesAScoreAnswer(t *testing.T) {
	recorded, err := os.ReadFile("testdata/score_answer.json")
	if err != nil {
		t.Fatal(err)
	}
	newFakeAnthropicAPI(t, http.StatusOK, recorded)
	cfg := realScorerConfig()
	cfg.Model = "claude-sonnet-5-5" // the model of the recording

	answer, err := scoreOnce(t, cfg, realScorerJob)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}

	want := ScoreAnswer{
		Text:          recordedAnswerText(t, recorded), // the text block; the thinking block before it is skipped
		Model:         "claude-sonnet-5-5",
		PromptVersion: promptVersion(cfg.Profile),
		InputTokens:   1842, // 729 not cached + 0 written to the cache + 1113 read from it
		CachedTokens:  1113,
		OutputTokens:  543,
	}
	answer.Facts = ScoreCallFacts{} // the call's facts: score_calls_test.go
	if answer != want {
		t.Errorf("answer =\n  %+v\nwant\n  %+v", answer, want)
	}
}

// recordedAnswerText is the text of the first text block of a recorded answer.
func recordedAnswerText(t *testing.T, recorded []byte) string {
	t.Helper()
	var message struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(recorded, &message); err != nil {
		t.Fatal(err)
	}
	for _, block := range message.Content {
		if block.Type == "text" {
			return block.Text
		}
	}
	t.Fatal("the recording has no text block")
	return ""
}

// ---------------------------------------------------------------------------
// 2. Token counts: InputTokens counts every input token, CachedTokens the
//    ones read from the cache
// ---------------------------------------------------------------------------

func TestRealScorer_TokenCounts(t *testing.T) {
	tests := []struct {
		name                    string
		notCached, written, hit int64 // usage: input_tokens, cache_creation_input_tokens, cache_read_input_tokens
		output                  int64 // usage: output_tokens

		wantInput, wantCached, wantOutput int64
	}{
		{name: "the prompt read from the cache", notCached: 700, written: 0, hit: 1100, output: 500,
			wantInput: 1800, wantCached: 1100, wantOutput: 500},
		{name: "first call: the prompt written to the cache", notCached: 700, written: 1100, hit: 0, output: 500,
			wantInput: 1800, wantCached: 0, wantOutput: 500},
		{name: "no cache at all", notCached: 1800, written: 0, hit: 0, output: 450,
			wantInput: 1800, wantCached: 0, wantOutput: 450},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(answer map[string]any) {
				answer["usage"] = map[string]any{
					"input_tokens":                tt.notCached,
					"cache_creation_input_tokens": tt.written,
					"cache_read_input_tokens":     tt.hit,
					"output_tokens":               tt.output,
				}
			}))

			answer, err := scoreOnce(t, realScorerConfig(), realScorerJob)
			if err != nil {
				t.Fatalf("Score: %v", err)
			}
			got := [3]int64{answer.InputTokens, answer.CachedTokens, answer.OutputTokens}
			want := [3]int64{tt.wantInput, tt.wantCached, tt.wantOutput}
			if got != want {
				t.Errorf("input, cached, output tokens = %v, want %v", got, want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. Score does not decode: the text goes on as it came, even when it is
//    not JSON or has a score out of range. The stage checks it (TestScore_
//    BadAnswerIsAJobError), so every check is in one place.
// ---------------------------------------------------------------------------

func TestRealScorer_AnswerTextGoesOnAsItCame(t *testing.T) {
	tests := []struct {
		name string
		text string
	}{
		{name: "text that is not JSON", text: "Score: 8 out of 10"},
		{name: "tech_fit score 11", text: answerTextWith(t, func(s *JobScore) { s.Categories.TechFit.Score = 11 })},
		{name: "an empty object", text: "{}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(answer map[string]any) {
				answer["content"] = []any{textBlock(tt.text)}
			}))

			answer, err := scoreOnce(t, realScorerConfig(), realScorerJob)
			if err != nil {
				t.Fatalf("Score: err = %v, want none: the stage checks the text, not Score", err)
			}
			if answer.Text != tt.text {
				t.Errorf("Text = %q, want %q (as the model sent it)", answer.Text, tt.text)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. Refusal fallback: another model answered in the same call. Model is
//    the one that answered, the text is the one after the fallback block.
// ---------------------------------------------------------------------------

func TestRealScorer_FallbackModelAnswered(t *testing.T) {
	text := answerTextWith(t, func(*JobScore) {})
	newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(answer map[string]any) {
		answer["model"] = "claude-opus-4-8" // the fallback model, not score.model
		answer["content"] = []any{fallbackBlock("claude-opus-5-5", "claude-opus-4-8"), textBlock(text)}
	}))
	cfg := realScorerConfig()
	cfg.Model = "claude-opus-5-5"

	answer, err := scoreOnce(t, cfg, realScorerJob)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	if answer.Model != "claude-opus-4-8" {
		t.Errorf("Model = %q, want %q: the model that answered goes into scores.model", answer.Model, "claude-opus-4-8")
	}
	if answer.Text != text {
		t.Errorf("Text = %q, want the text block after the fallback block %q", answer.Text, text)
	}
}

// ---------------------------------------------------------------------------
// 5. Bad stop: a refusal, a cut-off answer, any other stop reason or no
//    text block is an error for this job, never systemic
// ---------------------------------------------------------------------------

func TestRealScorer_BadStopIsAnErrorForThisJob(t *testing.T) {
	goodText := answerTextWith(t, func(*JobScore) {})
	tests := []struct {
		name   string
		change func(answer map[string]any)
	}{
		{name: "refusal", change: func(answer map[string]any) {
			answer["stop_reason"] = "refusal"
			answer["stop_details"] = map[string]any{"type": "refusal", "category": "cyber", "explanation": "made up"}
			answer["content"] = []any{}
		}},
		{name: "the fallback model refused too", change: func(answer map[string]any) {
			answer["stop_reason"] = "refusal"
			answer["model"] = "claude-opus-4-8"
			answer["content"] = []any{fallbackBlock("claude-opus-5-5", "claude-opus-4-8")}
		}},
		{name: "cut off at max_tokens", change: func(answer map[string]any) {
			answer["stop_reason"] = "max_tokens"
			answer["content"] = []any{textBlock(`{"categories":{"tech_fit":{"sco`)}
		}},
		{name: "a stop reason other than end_turn", change: func(answer map[string]any) {
			answer["stop_reason"] = "pause_turn"
			answer["content"] = []any{textBlock(goodText)}
		}},
		{name: "end_turn, but only a thinking block", change: func(answer map[string]any) {
			answer["content"] = []any{map[string]any{"type": "thinking", "thinking": "", "signature": "made-up"}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, tt.change))

			_, err := scoreOnce(t, realScorerConfig(), realScorerJob)
			if err == nil {
				t.Fatal("Score: err = nil, want an error for this job")
			}
			if errors.Is(err, ErrScoreSystemic) {
				t.Errorf("err = %v is systemic; a bad answer is an error for this job only", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 6. HTTP errors: 400, 401, 402, 403, 404, 429 and 529 would hit every
//    job, so they stop the run; another status is an error for this job.
//    Both keep the API's error and its status.
// ---------------------------------------------------------------------------

func TestRealScorer_HTTPErrorGoesOnTheRightPile(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		wantSystemic  bool
		wantInMessage string // what to check; "" = not checked
	}{
		// --- every job would fail the same way: stop the run ---
		{name: "400 wrong request", status: http.StatusBadRequest, wantSystemic: true},
		{name: "401 wrong key", status: http.StatusUnauthorized, wantSystemic: true},
		{name: "402 billing problem", status: http.StatusPaymentRequired, wantSystemic: true,
			wantInMessage: "(402), check the credit balance"},
		{name: "403 key may not use the model", status: http.StatusForbidden, wantSystemic: true,
			wantInMessage: "(403), check the key's workspace and score.model"},
		{name: "404 wrong model name", status: http.StatusNotFound, wantSystemic: true},
		{name: "429 rate limit", status: http.StatusTooManyRequests, wantSystemic: true},
		{name: "529 API overloaded", status: 529, wantSystemic: true},

		// --- this job only ---
		{name: "500 server error", status: http.StatusInternalServerError, wantSystemic: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newFakeAnthropicAPI(t, tt.status, []byte(`{"type":"error","error":{"type":"made_up_error","message":"made up"}}`))

			_, err := scoreOnce(t, realScorerConfig(), realScorerJob)
			if err == nil {
				t.Fatal("Score: err = nil, want an error")
			}
			if got := errors.Is(err, ErrScoreSystemic); got != tt.wantSystemic {
				t.Errorf("errors.Is(err, ErrScoreSystemic) = %v, want %v; err = %v", got, tt.wantSystemic, err)
			}
			var apiErr *anthropic.Error
			if !errors.As(err, &apiErr) || apiErr.StatusCode != tt.status {
				t.Errorf("err does not keep the API error with status %d: %v", tt.status, err)
			}
			if !strings.Contains(err.Error(), tt.wantInMessage) {
				t.Errorf("err = %v, want it to say %q", err, tt.wantInMessage)
			}
		})
	}
}

// An account error (402 billing, 403 permission) stops the whole stage
// after its first call, and no job loses an attempt (#55).
func TestRealScorer_AccountErrorStopsTheStage(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "402 billing problem", status: http.StatusPaymentRequired},
		{name: "403 key may not use the model", status: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			startFakeAnthropicAPI(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				w.Write([]byte(`{"type":"error","error":{"type":"made_up_error","message":"made up"}}`))
			})
			db := newTestDB(t)
			ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
			captureLog(t)
			before := getScoreStateRows(t, db, ids)

			err := RunScore(context.Background(), db, realScorerStageConfig(), scoreNow)

			if !errors.Is(err, ErrScoreSystemic) {
				t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("%d calls, want 1: the first %d stops the run", n, tt.status)
			}
			for i, id := range ids {
				wantScoreState(t, fmt.Sprintf("job %d", i+1), getScoreStateRow(t, db, id), before[i])
			}
		})
	}
}

// realScorerStageConfig runs the scoring stage with the real scorer and one
// worker, so calls come one after the other.
func realScorerStageConfig() ScoreConfig {
	return ScoreConfig{
		Scorer:         newRealScorer(realScorerConfig()),
		MaxPerRun:      25,
		MaxPerDay:      150,
		RequestTimeout: 5 * time.Second,
		Workers:        1,
	}
}

// ---------------------------------------------------------------------------
// 7. Score keeps to ctx: the stage gives each call a deadline. A call that
//    runs past it ends with an error for this job, not systemic.
// ---------------------------------------------------------------------------

func TestRealScorer_KeepsToTheDeadline(t *testing.T) {
	// This fake API does not answer in time: it waits until the test ends,
	// or 5 s, so a Score that ignores ctx fails here instead of hanging.
	testEnded := make(chan struct{})
	startFakeAnthropicAPI(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-testEnded:
		case <-time.After(5 * time.Second):
			w.WriteHeader(http.StatusServiceUnavailable) // an answer, but far too late
		}
	})
	t.Cleanup(func() { close(testEnded) }) // runs before the server closes: cleanups run last first
	scorer := newRealScorer(realScorerConfig())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := scorer.Score(ctx, realScorerJob)

	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("Score took %v with a deadline of 100ms: it does not pass ctx on", took.Round(time.Millisecond))
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want one that wraps context.DeadlineExceeded", err)
	}
	if errors.Is(err, ErrScoreSystemic) {
		t.Errorf("err = %v is systemic; a call past its deadline is an error for this job", err)
	}
}

// ---------------------------------------------------------------------------
// 8. No answer the job could cause: the deadline came while the SDK waited
// to retry a 429 or 529 (it waits as long as retry-after says), or there
// is no connection at all. Every job would fail the same way, so the run
// stops; charged to the job, an hour without network would leave every job
// it hit stuck.
func TestRealScorer_NoAnswerFromTheAPIIsSystemic(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, 529} {
		t.Run(fmt.Sprintf("deadline while waiting after %d", status), func(t *testing.T) {
			startFakeAnthropicAPI(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("x-should-retry", "true")
				w.Header().Set("retry-after", "60") // far past the deadline below
				w.WriteHeader(status)
				fmt.Fprint(w, `{"type":"error","error":{"type":"made_up_error","message":"made up"}}`)
			})
			scorer := newRealScorer(realScorerConfig())
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()

			_, err := scorer.Score(ctx, realScorerJob)

			if !errors.Is(err, ErrScoreSystemic) {
				t.Errorf("err = %v, want systemic: the API is the reason, not the job", err)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("err = %v, want one that wraps context.DeadlineExceeded", err)
			}
		})
	}

	t.Run("no connection", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close() // nothing listens on its address any more
		t.Setenv("ANTHROPIC_BASE_URL", server.URL)
		t.Setenv("ANTHROPIC_API_KEY", "made-up-test-key")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "")

		_, err := scoreOnce(t, realScorerConfig(), realScorerJob) // the SDK tries 3 times, about 1.5 s

		if !errors.Is(err, ErrScoreSystemic) {
			t.Errorf("err = %v, want systemic: without a connection every job fails", err)
		}
	})
}

// 9. The request: the cached part first (prompt and profile, the same bytes
//    for every job), then everything about the job; model and effort from
//    the config; the answer must follow scoreSchema; refusal fallback on
// ---------------------------------------------------------------------------

func TestRealScorer_Request(t *testing.T) {
	cfg := realScorerConfig()
	otherJob := JobToScore{ // made up; every field differs from realScorerJob
		Company:        "Sample Systems",
		Title:          "HPC Cluster Engineer",
		Location:       "Sylvania City, Freedonia",
		EmploymentType: "Contract",
		Hidden:         true,
		Text:           "Keep our InfiniBand fabric fast.\nOn-site three days a week.",
	}

	// sendJob sends one job with cfg and returns the request the fake API got.
	sendJob := func(t *testing.T, cfg testRealScorerConfig, job JobToScore) sentRequest {
		t.Helper()
		fake := newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(map[string]any) {}))
		if _, err := scoreOnce(t, cfg, job); err != nil {
			t.Fatalf("Score: %v", err)
		}
		return fake.lastSentRequest(t)
	}

	t.Run("system: scorePrompt, then the profile, with the cache mark", func(t *testing.T) {
		request := sendJob(t, cfg, realScorerJob)
		if len(request.System) != 1 {
			t.Fatalf("system has %d blocks, want 1", len(request.System))
		}
		system := request.System[0]
		if !strings.HasPrefix(system.Text, scorePrompt) || !strings.HasSuffix(system.Text, cfg.Profile) {
			t.Errorf("system text = %q..., want scorePrompt, then the profile", system.Text[:min(80, len(system.Text))])
		}
		if system.CacheControl.Type != "ephemeral" {
			t.Errorf("system cache_control.type = %q, want %q", system.CacheControl.Type, "ephemeral")
		}
	})

	t.Run("the system prompt is the same bytes for every job", func(t *testing.T) {
		first := sendJob(t, cfg, realScorerJob)
		second := sendJob(t, cfg, otherJob)
		if !reflect.DeepEqual(first.System, second.System) {
			t.Errorf("the system prompt changed between two jobs: the cache can never serve it\nfirst:  %.200q\nsecond: %.200q",
				first.systemText(), second.systemText())
		}
	})

	t.Run("no part of the job is in the system prompt", func(t *testing.T) {
		request := sendJob(t, cfg, otherJob)
		for _, field := range jobFields(otherJob) {
			if strings.Contains(request.systemText(), field.value) {
				t.Errorf("the job's %s %q is in the system prompt; everything about the job goes after it", field.name, field.value)
			}
		}
	})

	t.Run("the user message carries every part of the job", func(t *testing.T) {
		for _, job := range []JobToScore{realScorerJob, otherJob} {
			request := sendJob(t, cfg, job)
			if len(request.Messages) != 1 || request.Messages[0].Role != "user" {
				t.Fatalf("messages = %+v, want one user message", request.Messages)
			}
			for _, field := range jobFields(job) {
				if !strings.Contains(request.userText(), field.value) {
					t.Errorf("the user message lacks the %s %q:\n%s", field.name, field.value, request.userText())
				}
			}
		}
	})

	t.Run("the hidden flag reaches the model", func(t *testing.T) {
		shown, hidden := realScorerJob, realScorerJob
		hidden.Hidden = true
		if sendJob(t, cfg, shown).userText() == sendJob(t, cfg, hidden).userText() {
			t.Errorf("a hidden job and a shown job send the same user message; the model cannot tell them apart")
		}
	})

	t.Run("model and effort come from the config", func(t *testing.T) {
		for _, cfg := range []testRealScorerConfig{
			{Model: "claude-opus-5-5", Effort: "low", Profile: realScorerProfile},
			{Model: "claude-sonnet-5-5", Effort: "medium", Profile: realScorerProfile},
		} {
			request := sendJob(t, cfg, realScorerJob)
			if request.Model != cfg.Model || request.OutputConfig.Effort != cfg.Effort {
				t.Errorf("model, effort = %q, %q, want %q, %q", request.Model, request.OutputConfig.Effort, cfg.Model, cfg.Effort)
			}
		}
	})

	t.Run("without model and effort in the config: claude-sonnet-5-5, low", func(t *testing.T) {
		// The owner's choice of 2026-12-13: written out here, so a change of
		// defaultAnthropicModel or defaultAnthropicEffort fails this test.
		request := sendJob(t, testRealScorerConfig{Profile: realScorerProfile}, realScorerJob)
		if request.Model != "claude-sonnet-5-5" || request.OutputConfig.Effort != "low" {
			t.Errorf("model, effort = %q, %q, want %q, %q", request.Model, request.OutputConfig.Effort, "claude-sonnet-5-5", "low")
		}
	})

	t.Run("the answer must follow scoreSchema", func(t *testing.T) {
		request := sendJob(t, cfg, realScorerJob)
		if request.OutputConfig.Format.Type != "json_schema" {
			t.Errorf("format.type = %q, want %q", request.OutputConfig.Format.Type, "json_schema")
		}
		wantSchema, err := json.Marshal(scoreSchema)
		if err != nil {
			t.Fatal(err)
		}
		if got := request.OutputConfig.Format.Schema; !bytes.Equal(got, wantSchema) {
			t.Errorf("format.schema =\n  %s\nwant scoreSchema, in the same order\n  %s", got, wantSchema)
		}
	})

	// The model writes the fields in the order of the schema. Free text at
	// the end of the answer gets junk behind it (#64, scoreProperties).
	t.Run("the last field of the schema has a fixed list of values", func(t *testing.T) {
		request := sendJob(t, cfg, realScorerJob)
		name, property := lastProperty(t, request.OutputConfig.Format.Schema)
		if _, hasFixedValues := property["enum"]; !hasFixedValues {
			t.Errorf("the last field is %q: %v, want a field with an enum", name, property)
		}
	})

	// With the score last, the model sometimes wrote good reasons and then 0
	// in every category (#70, criterionProperties).
	t.Run("every category asks for the score first", func(t *testing.T) {
		request := sendJob(t, cfg, realScorerJob)
		var schema struct {
			Properties struct {
				Categories struct {
					Properties map[string]struct {
						Properties json.RawMessage `json:"properties"`
					} `json:"properties"`
				} `json:"categories"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(request.OutputConfig.Format.Schema, &schema); err != nil {
			t.Fatal(err)
		}
		categories := schema.Properties.Categories.Properties
		if len(categories) != 4 {
			t.Fatalf("the schema has %d categories, want 4", len(categories))
		}
		want := []string{"score", "evidence", "reason"}
		for name, category := range categories {
			if got := propertyNames(t, category.Properties); !slices.Equal(got, want) {
				t.Errorf("category %s asks for %q, want %q", name, got, want)
			}
		}
	})

	// Without the key, a deal-breaker would decode as a guess and not cap (#63).
	t.Run("every red flag must say whether it is a deal-breaker", func(t *testing.T) {
		request := sendJob(t, cfg, realScorerJob)
		var schema struct {
			Properties struct {
				RedFlags struct {
					Items struct {
						Required []string `json:"required"`
					} `json:"items"`
				} `json:"red_flags"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(request.OutputConfig.Format.Schema, &schema); err != nil {
			t.Fatal(err)
		}
		if required := schema.Properties.RedFlags.Items.Required; !slices.Contains(required, "deal_breaker") {
			t.Errorf("required fields of a red flag = %q, want deal_breaker among them", required)
		}
	})

	t.Run("refusal fallback: fallbacks default and its beta header", func(t *testing.T) {
		fake := newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(map[string]any) {}))
		if _, err := scoreOnce(t, cfg, realScorerJob); err != nil {
			t.Fatalf("Score: %v", err)
		}
		request := fake.lastSentRequest(t)
		if string(request.Fallbacks) != `"default"` {
			t.Errorf("fallbacks = %s, want %q", request.Fallbacks, "default")
		}
		const beta = "server-side-fallback-2026-07-01"
		if betas := strings.Join(fake.lastHeader().Values("anthropic-beta"), ","); !strings.Contains(betas, beta) {
			t.Errorf("anthropic-beta header = %q, want it to name %q", betas, beta)
		}
	})
}

// lastProperty returns the name and the schema of the last entry of an
// object schema's "properties", in the order of the JSON text.
func lastProperty(t *testing.T, schema json.RawMessage) (name string, property map[string]any) {
	t.Helper()
	var object struct {
		Properties json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(schema, &object); err != nil {
		t.Fatal(err)
	}
	// A map would lose the order: read one key and its value after the other.
	decoder := json.NewDecoder(bytes.NewReader(object.Properties))
	if _, err := decoder.Token(); err != nil { // the opening brace
		t.Fatal(err)
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			t.Fatal(err)
		}
		name, property = key.(string), nil
		if err := decoder.Decode(&property); err != nil {
			t.Fatal(err)
		}
	}
	return name, property
}

// propertyNames returns the keys of a schema's "properties" object in the
// order they stand, e.g. ["score" "evidence" "reason"].
func propertyNames(t *testing.T, properties json.RawMessage) []string {
	t.Helper()
	// A map would lose the order: read one key and its value after the other.
	decoder := json.NewDecoder(bytes.NewReader(properties))
	if _, err := decoder.Token(); err != nil { // the opening brace
		t.Fatal(err)
	}
	var names []string
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			t.Fatal(err)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		names = append(names, key.(string))
	}
	return names
}

// jobField is one part of a job that the model must read, for messages.
type jobField struct {
	name, value string
}

// jobFields are the parts of job that the user message must carry. The
// hidden flag is a bool: TestRealScorer_Request checks it on its own.
func jobFields(job JobToScore) []jobField {
	return []jobField{
		{"company", job.Company},
		{"title", job.Title},
		{"location", job.Location},
		{"employment type", job.EmploymentType},
		{"job text", job.Text},
	}
}

// ---------------------------------------------------------------------------
// Test data
// ---------------------------------------------------------------------------

// realScorerProfile is the profile most tests score against.
const realScorerProfile = "Backend engineer, wants remote work in Freedonia." // made up

// realScorerJob is the job most tests send.
var realScorerJob = JobToScore{ // made up
	Company:        "Examplo Compute",
	Title:          "GPU Inference Engineer",
	Location:       "Remote (Freedonia)",
	EmploymentType: "Full-time",
	Hidden:         false,
	Text:           "Write and tune CUDA kernels for LLM inference.\nRemote within Freedonia.",
}

// realScorerConfig is the config of most tests: the model and effort the
// owner picked for #39.
func realScorerConfig() testRealScorerConfig {
	return testRealScorerConfig{Model: "claude-opus-5-5", Effort: "low", Profile: realScorerProfile}
}

// scoreOnce builds the real scorer with cfg and sends job once, with a
// deadline of 5 s.
func scoreOnce(t *testing.T, cfg testRealScorerConfig, job JobToScore) (ScoreAnswer, error) {
	t.Helper()
	scorer := newRealScorer(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return scorer.Score(ctx, job)
}

// ---------------------------------------------------------------------------
// The fake Anthropic API
// ---------------------------------------------------------------------------

// fakeAnthropicAPI is what newFakeAnthropicAPI started. It keeps the last
// request it got. Safe for concurrent use.
type fakeAnthropicAPI struct {
	mu          sync.Mutex
	lastRequest []byte      // body of the last request, JSON
	lastHeaders http.Header // headers of the last request
}

// newFakeAnthropicAPI starts a fake Anthropic API that answers every
// request with status and body, and keeps the last request.
func newFakeAnthropicAPI(t *testing.T, status int, body []byte) *fakeAnthropicAPI {
	t.Helper()
	fake := &fakeAnthropicAPI{}
	startFakeAnthropicAPI(t, func(w http.ResponseWriter, r *http.Request) {
		request, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("fake API: read request: %v", err)
		}
		fake.mu.Lock()
		fake.lastRequest, fake.lastHeaders = request, r.Header.Clone()
		fake.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(body)
	})
	return fake
}

// startFakeAnthropicAPI starts handler as the Anthropic API for this test:
// the SDK reads ANTHROPIC_BASE_URL and ANTHROPIC_API_KEY (a made-up key)
// from the environment. "x-should-retry: false" turns off the SDK's own
// retries, so a 429 comes back at once. Every answer carries the header
// request-id: fakeRequestID.
func startFakeAnthropicAPI(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-should-retry", "false")
		w.Header().Set("request-id", fakeRequestID)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	t.Setenv("ANTHROPIC_API_KEY", "made-up-test-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "") // set in the shell, it would only add a warning
}

// fakeRequestID is the request-id header of every answer of the fake API.
const fakeRequestID = "req_made_up"

// lastHeader returns the headers of the last request.
func (f *fakeAnthropicAPI) lastHeader() http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastHeaders
}

// lastSentRequest decodes the last request's body.
func (f *fakeAnthropicAPI) lastSentRequest(t *testing.T) sentRequest {
	t.Helper()
	f.mu.Lock()
	body := f.lastRequest
	f.mu.Unlock()
	if body == nil {
		t.Fatal("the fake API got no request")
	}
	var request sentRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("request is not JSON in the API's shape: %v\n%s", err, body)
	}
	return request
}

// sentRequest is the part of a request body these tests read.
type sentRequest struct {
	Model  string `json:"model"`
	System []struct {
		Text         string `json:"text"`
		CacheControl struct {
			Type string `json:"type"`
		} `json:"cache_control"`
	} `json:"system"`
	Messages []struct {
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"messages"`
	OutputConfig struct {
		Effort string `json:"effort"`
		Format struct {
			Type   string          `json:"type"`
			Schema json.RawMessage `json:"schema"` // as sent: the order counts
		} `json:"format"`
	} `json:"output_config"`
	Fallbacks json.RawMessage `json:"fallbacks"` // "default", or a list
	Thinking  json.RawMessage `json:"thinking"`  // nil = not sent
}

// systemText is the text of every system block, joined.
func (r sentRequest) systemText() string {
	var texts []string
	for _, block := range r.System {
		texts = append(texts, block.Text)
	}
	return strings.Join(texts, "\n")
}

// userText is the text of every block of every user message, joined.
func (r sentRequest) userText() string {
	var texts []string
	for _, message := range r.Messages {
		if message.Role != "user" {
			continue
		}
		for _, block := range message.Content {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// fakeAnswerWith is a good answer of the API as JSON: model
// claude-opus-5-5, stop reason end_turn, one text block that fits
// scoreSchema, the prompt read from the cache. change edits it first, as
// a map: e.g. set "stop_reason" or replace "content".
func fakeAnswerWith(t *testing.T, change func(answer map[string]any)) []byte {
	t.Helper()
	answer := map[string]any{
		"id":            "msg_made_up",
		"type":          "message",
		"role":          "assistant",
		"model":         "claude-opus-5-5",
		"content":       []any{textBlock(answerTextWith(t, func(*JobScore) {}))},
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":                700,
			"cache_creation_input_tokens": 0,
			"cache_read_input_tokens":     1100,
			"output_tokens":               500,
		},
	}
	change(answer)
	body, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// textBlock is one text block of an answer's content.
func textBlock(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

// fallbackBlock is the block the API puts where model from declined and
// model to took over (refusal fallback).
func fallbackBlock(from, to string) map[string]any {
	return map[string]any{
		"type":    "fallback",
		"from":    map[string]any{"model": from},
		"to":      map[string]any{"model": to},
		"trigger": map[string]any{"type": "refusal", "category": "cyber"},
	}
}

// answerTextWith is a valid answer in scoreSchema's shape, as JSON text,
// after change has edited it. Every score starts at 8.
func answerTextWith(t *testing.T, change func(*JobScore)) string {
	t.Helper()
	const reason = "Made-up reason, long enough."
	score := JobScore{
		Categories: ScoreCategories{
			TechFit:      CriterionScore{Score: 8, Reason: reason},
			RoleFit:      CriterionScore{Score: 8, Reason: reason},
			SeniorityFit: CriterionScore{Score: 8, Reason: reason},
			LocationFit:  CriterionScore{Score: 8, Reason: reason},
		},
		LocationVerdict: "eligible",
		EmploymentType:  "full_time",
		Salary:          Salary{Source: "none"},
		Summary:         "Made-up job, made-up answer.",
	}
	change(&score)
	text, err := json.Marshal(score)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}
