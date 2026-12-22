package main

// Tests for issue #39: poll builds the real scorer (buildScorer, config.go).
//
// Rules these tests check:
//
//   - ANTHROPIC_API_KEY set and the profile file there → a scorer. Its
//     calls carry score.model and score.effort of config.yaml, read when
//     poll starts: a changed config needs no rebuild.
//   - ANTHROPIC_API_KEY not set or empty → no scorer (a plain nil) and no
//     error, with or without a profile file. The scoring stage then logs
//     "no scorer" and the poll ends without an error, as before #39.
//   - ANTHROPIC_API_KEY set, but the profile file missing or empty → an
//     error that names the file. poll stops at the start, before any fetch
//     (smoke_scorer_test.go checks that in the binary): the owner meant to
//     score, so a quiet "no scorer" would hide the mistake.
//   - One poll run with the real scorer scores a job end to end.
//
// The fake Anthropic API is an httptest server; the helpers of
// poll_test.go do the rest.
// All companies, jobs, profiles and answers here are made up. No network.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gogetjob/internal/match"
)

func TestBuildScorer_ModelAndEffortComeFromConfig(t *testing.T) {
	api := startFakeClaudeAPI(t)
	profilePath := writeTestFile(t, "score-profile.md", testScoreProfile)
	configPath := filepath.Join(t.TempDir(), "config.yaml")

	for _, want := range []struct{ model, effort string }{
		{"claude-sonnet-5-5", "medium"},
		{"claude-opus-5-5", "high"}, // the same binary, the file changed
	} {
		config := "score:\n  model: " + want.model + "\n  effort: " + want.effort + "\n"
		if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}

		scorer, err := buildScorer(configPath, profilePath)
		if err != nil || scorer == nil {
			t.Fatalf("build scorer: scorer %v, err %v; want a scorer", scorer, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err = scorer.Score(ctx, testJobToScore)
		cancel()
		if err != nil {
			t.Fatalf("Score: %v", err)
		}

		model, effort := api.lastModelAndEffort(t)
		if model != want.model || effort != want.effort {
			t.Errorf("request model, effort = %q, %q, want %q, %q (from config.yaml)", model, effort, want.model, want.effort)
		}
	}
}

func TestBuildScorer_WithoutAPIKeyThereIsNoScorer(t *testing.T) {
	tests := []struct {
		name        string
		key         *string // nil = ANTHROPIC_API_KEY not set at all
		withProfile bool
	}{
		{name: "no key, profile there", key: nil, withProfile: true},
		{name: "no key, no profile file (a dev machine)", key: nil, withProfile: false},
		{name: "empty key", key: new(""), withProfile: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startFakeClaudeAPI(t) // sets a key: changed below
			t.Setenv("ANTHROPIC_API_KEY", "")
			if tt.key == nil {
				os.Unsetenv("ANTHROPIC_API_KEY") // t.Setenv above puts it back after the test
			}
			profilePath := filepath.Join(t.TempDir(), "score-profile.md") // not written
			if tt.withProfile {
				profilePath = writeTestFile(t, "score-profile.md", testScoreProfile)
			}

			scorer, err := buildScorer(filepath.Join(t.TempDir(), "no-config.yaml"), profilePath)
			if err != nil {
				t.Errorf("err = %v, want nil: without a key poll runs without a scorer", err)
			}
			if scorer != nil {
				t.Errorf("scorer = %#v, want a plain nil", scorer)
			}
		})
	}
}

func TestBuildScorer_APIKeyWithoutProfileIsAnError(t *testing.T) {
	tests := []struct {
		name    string
		content *string // nil = no file
	}{
		{name: "no profile file", content: nil},
		{name: "empty profile file", content: new(" \n")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startFakeClaudeAPI(t) // sets a made-up key
			profilePath := filepath.Join(t.TempDir(), "score-profile.md")
			if tt.content != nil {
				profilePath = writeTestFile(t, "score-profile.md", *tt.content)
			}

			scorer, err := buildScorer(filepath.Join(t.TempDir(), "no-config.yaml"), profilePath)
			if err == nil {
				t.Fatalf("err = nil, scorer %v; want an error: the key says \"score\", the profile is missing", scorer)
			}
			if !strings.Contains(err.Error(), profilePath) {
				t.Errorf("err = %q, want it to name the file %s", err, profilePath)
			}
		})
	}
}

// A poll run with the real scorer: the job is fetched, kept, detailed and
// scored in the same run, against the fake API.
func TestRunPoll_RealScorerScoresAJob(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	captureLog(t)
	startFakeClaudeAPI(t)
	noConfig := filepath.Join(t.TempDir(), "no-config.yaml")
	scorer, err := buildScorer(noConfig, writeTestFile(t, "score-profile.md", testScoreProfile))
	if err != nil || scorer == nil {
		t.Fatalf("build scorer: scorer %v, err %v; want a scorer", scorer, err)
	}
	scoreCfg, err := loadScoreConfig(noConfig)
	if err != nil {
		t.Fatal(err)
	}
	scoreCfg.Scorer = scorer

	err = runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake), scoreCfg, match.NotifyConfig{})
	if err != nil {
		t.Fatalf("runPoll: %v", err)
	}

	if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateScored {
		t.Errorf("state = %q, want %q", row.State, stateScored)
	}
	var model, promptVersion string
	var inputTokens, cachedTokens, outputTokens int
	if err := db.QueryRow(`SELECT model, prompt_version, input_tokens, cached_tokens, output_tokens FROM scores`).
		Scan(&model, &promptVersion, &inputTokens, &cachedTokens, &outputTokens); err != nil {
		t.Fatalf("the scores row: %v", err)
	}
	if model != claudeAnswerModel || !strings.HasPrefix(promptVersion, "score-v5-") {
		t.Errorf("model, prompt_version = %q, %q, want %q, \"score-v5-...\"", model, promptVersion, claudeAnswerModel)
	}
	if got := [3]int{inputTokens, cachedTokens, outputTokens}; got != [3]int{1800, 1100, 500} {
		t.Errorf("input, cached, output tokens = %v, want [1800 1100 500]", got)
	}
}

// ---------------------------------------------------------------------------
// Test data and the fake Anthropic API
// ---------------------------------------------------------------------------

// testScoreProfile is the profile the tests score against.
const testScoreProfile = "Backend engineer, wants remote work in Freedonia." // made up

// testJobToScore is the job TestBuildScorer_ModelAndEffortComeFromConfig sends.
var testJobToScore = match.JobToScore{ // made up
	Company:        "Exampleco",
	Title:          "HPC Engineer",
	Location:       "Remote",
	EmploymentType: "Full-time",
	Text:           "Build GPU clusters.",
}

// claudeAnswerModel is the model the fake API says answered.
const claudeAnswerModel = "claude-opus-5-5"

// claudeAnswer is the fake API's answer to every request: a score that
// passes the stage's checks, its one quote taken from keptJob.
var claudeAnswer = claudeAnswerWithText(claudeAnswerText)

// claudeAnswerWithText is an answer of the API whose text block is
// textJSON, a JSON string with its quotes.
func claudeAnswerWithText(textJSON string) string {
	return `{
  "id": "msg_made_up", "type": "message", "role": "assistant", "model": "` + claudeAnswerModel + `",
  "content": [{"type": "text", "text": ` + textJSON + `}],
  "stop_reason": "end_turn", "stop_sequence": null,
  "usage": {"input_tokens": 700, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 1100, "output_tokens": 500}
}`
}

// claudeAnswerText is the model's answer, as a JSON string inside claudeAnswer.
const claudeAnswerText = `"{\"categories\":{` +
	`\"tech_fit\":{\"score\":8,\"evidence\":[\"Build GPU clusters.\"],\"reason\":\"Made-up reason, long enough.\"},` +
	`\"role_fit\":{\"score\":7,\"evidence\":[],\"reason\":\"Made-up reason, long enough.\"},` +
	`\"seniority_fit\":{\"score\":6,\"evidence\":[],\"reason\":\"Made-up reason, long enough.\"},` +
	`\"location_fit\":{\"score\":9,\"evidence\":[],\"reason\":\"Made-up reason, long enough.\"}},` +
	`\"red_flags\":[],\"location_verdict\":\"eligible\",\"employment_type\":\"full_time\",` +
	`\"salary\":{\"text\":null,\"source\":\"none\"},\"summary\":\"Made-up summary of the job.\"}"`

// fakeClaudeAPI is what startFakeClaudeAPI started: it keeps the requests.
// Safe for concurrent use.
type fakeClaudeAPI struct {
	mu          sync.Mutex
	lastRequest []byte   // body of the last request, JSON
	models      []string // the model of every request, in order

	// checkVerdict is the answer to a relevance check (a request to a Haiku
	// model), as the inside of a JSON string. "" = claudeAnswer, as for every
	// other request. Set it before the first request.
	checkVerdict string
}

// startFakeClaudeAPI starts a fake Anthropic API that answers every
// request with claudeAnswer (but see checkVerdict), and points the SDK at
// it: ANTHROPIC_BASE_URL and a made-up ANTHROPIC_API_KEY. "x-should-retry:
// false" turns off the SDK's own retries.
func startFakeClaudeAPI(t *testing.T) *fakeClaudeAPI {
	t.Helper()
	api := &fakeClaudeAPI{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("fake API: read request: %v", err)
		}
		var request struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("fake API: request is not JSON: %v", err)
		}
		api.mu.Lock()
		api.lastRequest = body
		api.models = append(api.models, request.Model)
		api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-should-retry", "false")
		if api.checkVerdict != "" && strings.Contains(request.Model, "haiku") {
			io.WriteString(w, claudeAnswerWithText(`"`+api.checkVerdict+`"`))
			return
		}
		io.WriteString(w, claudeAnswer)
	}))
	t.Cleanup(server.Close)
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	t.Setenv("ANTHROPIC_API_KEY", "made-up-test-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "") // set in the shell, it would only add a warning
	return api
}

// modelsAsked returns the model of every request so far, in order.
func (api *fakeClaudeAPI) modelsAsked() []string {
	api.mu.Lock()
	defer api.mu.Unlock()
	return append([]string(nil), api.models...)
}

// lastModelAndEffort reads model and output_config.effort of the last request.
func (api *fakeClaudeAPI) lastModelAndEffort(t *testing.T) (model, effort string) {
	t.Helper()
	api.mu.Lock()
	body := api.lastRequest
	api.mu.Unlock()
	var request struct {
		Model        string `json:"model"`
		OutputConfig struct {
			Effort string `json:"effort"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("the last request is not JSON: %v\n%s", err, body)
	}
	return request.Model, request.OutputConfig.Effort
}

// writeTestFile writes content to a file called name in a temp folder and
// returns its path.
func writeTestFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
