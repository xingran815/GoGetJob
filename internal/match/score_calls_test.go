package match

// Tests for issue #58: the record of every scoring call, and the debug run.
//
// Rules these tests check:
//
//   - Every call that was sent leaves one score_calls row, failed ones
//     included: the exact user message, the answer text as it came (NULL
//     when none came), stop reason, refusal category, the requested and
//     the answering model, effort, max_tokens, message id and request id,
//     the four token counts (input = not cached, as the API counts it),
//     duration, error, quotes removed, the scores row it made, is_debug.
//   - A job text over the length limit is never sent: no call, no row.
//   - score_prompts keeps the whole system prompt once per prompt_version;
//     a changed profile is a new version, so a second row. An edit of
//     score_v1.md or scoreSchema needs a new scorePromptPrefix (pinned
//     hashes check it).
//   - A call cut off by the stop gets its row too, also in a cancelled run.
//   - score.keep_calls_days: the stage deletes older score_calls rows at
//     its start; 0 deletes nothing. scores and score_prompts rows stay.
//     (A negative value stops the start: cmd/gogetjob/config_test.go.)
//   - unscored_calls and the cap per day stay as they were: a systemic
//     error writes a score_calls row, but no unscored_calls row.
//   - The stage's log lines name ids only: no job text, no profile text.
//   - The debug run (RunScoreDebug, `gogetjob score -job N`) sends one job
//     now, whatever its state, and prints the prompt version, the user
//     message, the thinking summary, the answer, the checks and the call
//     facts. It writes one score_calls row with is_debug = 1 and nothing
//     else (and one for the relevance check before it: relevance_test.go).
//     An unknown job id is an error. Only its request asks for the
//     thinking summary; the request of poll stays as it was.
//   - The debug run with several ids (#64): one call per id, one after
//     another, an id typed twice is sent twice. A failed job does not stop
//     the others; a systemic error or a failed save does. At the end one
//     line per job and the tokens of all calls. A failed job is an error.
//
// The fake scorer (score_fake_test.go) plays the model in most tests; the
// real scorer with the fake Anthropic API (score_real_test.go) where the
// facts come from the API's answer. All data here is made up. No network.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// storedCall is one score_calls row.
type storedCall struct {
	JobID                                                        int64
	CalledAt, PromptVersion, UserMessage, RequestedModel, Effort string
	MaxTokens                                                    int64
	AnswerText, StopReason, RefusalCategory, Model               sql.NullString
	MessageID, RequestID                                         sql.NullString
	InputTokens, CacheWriteTokens, CacheReadTokens, OutputTokens int64 // input = not cached, as the API counts it
	DurationMS                                                   int64
	Error                                                        sql.NullString
	QuotesRemoved                                                int
	ScoresID                                                     sql.NullInt64
	IsDebug                                                      bool
}

// getScoreCalls returns the score_calls rows of one job, oldest first.
func getScoreCalls(t *testing.T, db *sql.DB, jobID int64) []storedCall {
	t.Helper()
	rows, err := db.Query(`
		SELECT job_id, called_at, prompt_version, user_message, requested_model, effort, max_tokens,
		       answer_text, stop_reason, refusal_category, model, message_id, request_id,
		       input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, duration_ms,
		       error, quotes_removed, scores_id, is_debug
		FROM score_calls
		WHERE job_id = ?
		ORDER BY id`, jobID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var calls []storedCall
	for rows.Next() {
		var c storedCall
		if err := rows.Scan(&c.JobID, &c.CalledAt, &c.PromptVersion, &c.UserMessage, &c.RequestedModel, &c.Effort, &c.MaxTokens,
			&c.AnswerText, &c.StopReason, &c.RefusalCategory, &c.Model, &c.MessageID, &c.RequestID,
			&c.InputTokens, &c.CacheWriteTokens, &c.CacheReadTokens, &c.OutputTokens, &c.DurationMS,
			&c.Error, &c.QuotesRemoved, &c.ScoresID, &c.IsDebug); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return calls
}

// getOnlyScoreCall returns the one score_calls row of a job, and stops the
// test when the job has none or more than one.
func getOnlyScoreCall(t *testing.T, db *sql.DB, jobID int64) storedCall {
	t.Helper()
	calls := getScoreCalls(t, db, jobID)
	if len(calls) != 1 {
		t.Fatalf("job %d has %d score_calls rows, want 1", jobID, len(calls))
	}
	return calls[0]
}

// countRows returns the number of rows in table.
func countRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// scoreJobInput is what the scorer is given about test job number n with
// the defaults of addScoreJob.
func scoreJobInput(n int) JobToScore {
	return JobToScore{
		Company:        scoreCompanyName,
		Title:          scoreTitleOf(n),
		Location:       scoreJobLocation,
		EmploymentType: scoreJobEmploymentType,
		Text:           scoreJobText,
	}
}

// realScorerStageConfigWithProfile is realScorerStageConfig with the
// real scorer reading profile.
func realScorerStageConfigWithProfile(profile string) ScoreConfig {
	cfg := realScorerStageConfig()
	scorerCfg := realScorerConfig()
	scorerCfg.Profile = profile
	cfg.Scorer = newRealScorer(scorerCfg)
	return cfg
}

// wantNull checks that a nullable column is NULL.
func wantNull(t *testing.T, column string, value sql.NullString) {
	t.Helper()
	if value.Valid {
		t.Errorf("%s = %q, want NULL", column, value.String)
	}
}

// wantText checks that a nullable column holds want.
func wantText(t *testing.T, column string, value sql.NullString, want string) {
	t.Helper()
	if !value.Valid || value.String != want {
		t.Errorf("%s = %v, want %q", column, value, want)
	}
}

// wantErrorContaining checks that the error column holds a text with part in it.
func wantErrorContaining(t *testing.T, value sql.NullString, part string) {
	t.Helper()
	if !value.Valid || !strings.Contains(value.String, part) {
		t.Errorf("error = %v, want a text with %q", value, part)
	}
}

// ---------------------------------------------------------------------------
// 1. A call that scores: one full row, which points at its scores row
// ---------------------------------------------------------------------------

func TestScoreCalls_ScoredCallLeavesOneFullRow(t *testing.T) {
	var mu sync.Mutex
	var sentBody []byte
	answer := fakeAnswerWith(t, func(answer map[string]any) {
		answer["id"] = "msg_scored_made_up"
		answer["usage"] = map[string]any{
			"input_tokens": 700, "cache_creation_input_tokens": 40, "cache_read_input_tokens": 1100, "output_tokens": 500,
		}
	})
	startFakeAnthropicAPI(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sentBody = body
		mu.Unlock()
		time.Sleep(30 * time.Millisecond) // so the call takes a duration that can be checked
		w.Header().Set("Content-Type", "application/json")
		w.Write(answer)
	})
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	captureLog(t)

	if err := RunScore(context.Background(), db, realScorerStageConfig(), scoreNow); err != nil {
		t.Fatalf("RunScore: %v", err)
	}

	call := getOnlyScoreCall(t, db, id)
	var request sentRequest
	if err := json.Unmarshal(sentBody, &request); err != nil {
		t.Fatalf("the request is not JSON: %v", err)
	}
	t.Run("the exact user message that was sent", func(t *testing.T) {
		if call.UserMessage != request.userText() {
			t.Errorf("user_message =\n%s\nwant the text that was sent:\n%s", call.UserMessage, request.userText())
		}
	})
	t.Run("the answer text as it came, and why the model stopped", func(t *testing.T) {
		wantText(t, "answer_text", call.AnswerText, answerTextWith(t, func(*JobScore) {}))
		wantText(t, "stop_reason", call.StopReason, "end_turn")
		wantNull(t, "refusal_category", call.RefusalCategory)
		wantNull(t, "error", call.Error)
	})
	t.Run("what was asked for and who answered", func(t *testing.T) {
		if call.RequestedModel != "claude-opus-5-5" || call.Effort != "low" || call.MaxTokens != defaultAnthropicMaxTokens {
			t.Errorf("requested_model, effort, max_tokens = %q, %q, %d, want claude-opus-5-5, low, %d",
				call.RequestedModel, call.Effort, call.MaxTokens, defaultAnthropicMaxTokens)
		}
		wantText(t, "model", call.Model, "claude-opus-5-5")
	})
	t.Run("both ids", func(t *testing.T) {
		wantText(t, "message_id", call.MessageID, "msg_scored_made_up")
		wantText(t, "request_id", call.RequestID, fakeRequestID)
	})
	t.Run("the four token counts as the API counts them", func(t *testing.T) {
		got := [4]int64{call.InputTokens, call.CacheWriteTokens, call.CacheReadTokens, call.OutputTokens}
		if want := [4]int64{700, 40, 1100, 500}; got != want {
			t.Errorf("input (not cached), cache write, cache read, output = %v, want %v", got, want)
		}
	})
	t.Run("the duration of the call", func(t *testing.T) {
		if call.DurationMS < 30 {
			t.Errorf("duration_ms = %d, want at least 30 (the fake API waits 30 ms)", call.DurationMS)
		}
	})
	t.Run("the scores row it made, the prompt version, the run's clock", func(t *testing.T) {
		var scoresID int64
		if err := db.QueryRow(`SELECT id FROM scores WHERE job_id = ?`, id).Scan(&scoresID); err != nil {
			t.Fatal(err)
		}
		if !call.ScoresID.Valid || call.ScoresID.Int64 != scoresID {
			t.Errorf("scores_id = %v, want %d", call.ScoresID, scoresID)
		}
		if call.PromptVersion != promptVersion(realScorerProfile) || call.CalledAt != scoreNowText || call.IsDebug {
			t.Errorf("prompt_version, called_at, is_debug = %q, %q, %v, want %q, %q, false",
				call.PromptVersion, call.CalledAt, call.IsDebug, promptVersion(realScorerProfile), scoreNowText)
		}
	})
}

// The quotes the checks removed are in the row of the call.
func TestScoreCalls_RowCountsTheQuotesRemoved(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	scorer := newFakeScorer()
	result := goodScoreResult()
	result.Categories.TechFit.Evidence = []string{quoteTech, quoteInvented}
	scorer.answerWith(1, result)
	captureLog(t)

	runScoreStage(t, db, scorer, oneWorkerConfig(), scoreNow)

	call := getOnlyScoreCall(t, db, id)
	if call.QuotesRemoved != 1 {
		t.Errorf("quotes_removed = %d, want 1", call.QuotesRemoved)
	}
	if call.UserMessage != formatJobMessage(scoreJobInput(1)) {
		t.Errorf("user_message =\n%s\nwant\n%s", call.UserMessage, formatJobMessage(scoreJobInput(1)))
	}
}

// ---------------------------------------------------------------------------
// 2. An answer that fails a check: the answer text and the error
// ---------------------------------------------------------------------------

func TestScoreCalls_FailedCheckKeepsAnswerAndError(t *testing.T) {
	tests := []struct {
		name      string
		text      string
		wantError string
	}{
		{name: "not JSON", text: "Score: 8 out of 10", wantError: "decode the answer"},
		{name: "a score outside 0 to 10", text: answerJSON(scoreResultWithScores(11, 8, 6, 4)), wantError: "tech_fit: score 11"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			scorer := newFakeScorer()
			scorer.answerWithText(1, tt.text)
			captureLog(t)

			runScoreStage(t, db, scorer, oneWorkerConfig(), scoreNow)

			call := getOnlyScoreCall(t, db, id)
			wantText(t, "answer_text", call.AnswerText, tt.text)
			wantErrorContaining(t, call.Error, tt.wantError)
			if call.ScoresID.Valid {
				t.Errorf("scores_id = %d, want NULL: no scores row was made", call.ScoresID.Int64)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. A refusal and an answer cut off at max_tokens: stop reason and the
//    text that came
// ---------------------------------------------------------------------------

func TestScoreCalls_RefusalOrCutOffKeepsStopReasonAndText(t *testing.T) {
	const partial = `{"categories":{"tech_fit":{"sco`
	tests := []struct {
		name         string
		change       func(answer map[string]any)
		wantStop     string
		wantCategory string // "" = NULL
		wantModel    string
	}{
		{name: "refusal, after the fallback refused too", change: func(answer map[string]any) {
			answer["stop_reason"] = "refusal"
			answer["stop_details"] = map[string]any{"type": "refusal", "category": "cyber", "explanation": "made up"}
			answer["model"] = "claude-opus-4-8"
			answer["content"] = []any{fallbackBlock("claude-opus-5-5", "claude-opus-4-8"), textBlock(partial)}
		}, wantStop: "refusal", wantCategory: "cyber", wantModel: "claude-opus-4-8"},
		{name: "cut off at max_tokens", change: func(answer map[string]any) {
			answer["stop_reason"] = "max_tokens"
			answer["content"] = []any{textBlock(partial)}
		}, wantStop: "max_tokens", wantModel: "claude-opus-5-5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, tt.change))
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			captureLog(t)

			if err := RunScore(context.Background(), db, realScorerStageConfig(), scoreNow); err != nil {
				t.Fatalf("RunScore: %v", err)
			}

			call := getOnlyScoreCall(t, db, id)
			wantText(t, "stop_reason", call.StopReason, tt.wantStop)
			wantText(t, "answer_text", call.AnswerText, partial)
			wantText(t, "model", call.Model, tt.wantModel)
			if tt.wantCategory == "" {
				wantNull(t, "refusal_category", call.RefusalCategory)
			} else {
				wantText(t, "refusal_category", call.RefusalCategory, tt.wantCategory)
			}
			if !call.Error.Valid {
				t.Error("error = NULL, want why the answer is no good")
			}
			if call.OutputTokens != 500 {
				t.Errorf("output_tokens = %d, want 500: the answer that came is paid for", call.OutputTokens)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. A call with no answer: the error, answer_text NULL
// ---------------------------------------------------------------------------

func TestScoreCalls_CallWithoutAnswerKeepsErrorAndNullAnswer(t *testing.T) {
	t.Run("500 from the API", func(t *testing.T) {
		newFakeAnthropicAPI(t, http.StatusInternalServerError, []byte(`{"type":"error","error":{"type":"api_error","message":"made up"}}`))
		db := newTestDB(t)
		id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
		captureLog(t)

		if err := RunScore(context.Background(), db, realScorerStageConfig(), scoreNow); err != nil {
			t.Fatalf("RunScore: %v", err)
		}

		call := getOnlyScoreCall(t, db, id)
		wantErrorContaining(t, call.Error, "500")
		wantNull(t, "answer_text", call.AnswerText)
		wantNull(t, "stop_reason", call.StopReason)
		wantNull(t, "message_id", call.MessageID)
		wantText(t, "request_id", call.RequestID, fakeRequestID) // the API's answer had one, even with no message
		if call.UserMessage == "" || call.RequestedModel == "" {
			t.Errorf("user_message %q, requested_model %q: want what was sent, also without an answer", call.UserMessage, call.RequestedModel)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		db := newTestDB(t)
		id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
		scorer := newFakeScorer()
		scorer.waitForDeadline(1)
		cfg := oneWorkerConfig()
		cfg.RequestTimeout = 50 * time.Millisecond
		captureLog(t)

		runScoreStage(t, db, scorer, cfg, scoreNow)

		call := getOnlyScoreCall(t, db, id)
		wantErrorContaining(t, call.Error, "deadline exceeded")
		wantNull(t, "answer_text", call.AnswerText)
	})

	t.Run("systemic error: a row, but nothing more for the cap per day", func(t *testing.T) {
		db := newTestDB(t)
		id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
		scorer := newFakeScorer()
		scorer.failSystemic(1)
		captureLog(t)

		runScoreStageMayFail(t, context.Background(), db, scorer, oneWorkerConfig(), scoreNow)

		call := getOnlyScoreCall(t, db, id)
		wantErrorContaining(t, call.Error, "system failure")
		wantNull(t, "answer_text", call.AnswerText)
		if n := countRows(t, db, "unscored_calls"); n != 0 {
			t.Errorf("%d unscored_calls rows, want 0: a systemic error still does not count for the cap", n)
		}
	})
}

// ---------------------------------------------------------------------------
// 5. A job text over the limit: no call, no row
// ---------------------------------------------------------------------------

func TestScoreCalls_JobTextOverTheLimitMakesNoRow(t *testing.T) {
	db := newTestDB(t)
	addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{text: str(strings.Repeat("x", maxScoreTextLength+1))})
	scorer := newFakeScorer()
	captureLog(t)

	runScoreStage(t, db, scorer, oneWorkerConfig(), scoreNow)

	if n := scorer.callCount(); n != 0 {
		t.Errorf("%d calls, want 0", n)
	}
	if n := countRows(t, db, "score_calls"); n != 0 {
		t.Errorf("%d score_calls rows, want 0: nothing was sent", n)
	}
}

// A call cut off by the stop was sent and is paid for: it gets its row,
// also when the run was cancelled. Its job still loses no attempt and the
// cap per day does not count it. Whether such an outcome reaches the
// writer is up to the goroutines, so this test calls saveOutcome directly.
func TestSaveOutcome_CutOffCallLeavesARowEvenInACancelledRun(t *testing.T) {
	for _, isRunCancelled := range []bool{false, true} {
		t.Run(fmt.Sprintf("run cancelled: %v", isRunCancelled), func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			before := getScoreStateRow(t, db, id)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if isRunCancelled {
				cancel()
			}
			outcome := scoreOutcome{
				job: detailedJob{ID: id},
				call: callRecord{isSent: true, answer: ScoreAnswer{
					PromptVersion: testScorePromptVersion,
					Facts:         ScoreCallFacts{UserMessage: formatJobMessage(scoreJobInput(1))},
				}},
				err:    context.Canceled,
				cutOff: true,
			}

			if err := saveOutcome(ctx, db, outcome, &scoreCounts{}, scoreNowText); err != nil {
				t.Errorf("err = %v, want nil", err)
			}

			call := getOnlyScoreCall(t, db, id)
			wantErrorContaining(t, call.Error, "context canceled")
			wantScoreState(t, "job with a cut-off call", getScoreStateRow(t, db, id), before)
			if n := countRows(t, db, "unscored_calls"); n != 0 {
				t.Errorf("%d unscored_calls rows, want 0: a cut-off call does not count for the cap", n)
			}
		})
	}
}

// An answer that passed the checks, for a job that left 'detailed' during
// the call: a row with the answer, no error and no scores row; the call
// still counts for the cap per day.
func TestScoreCalls_JobThatLeftDetailedDuringTheCallLeavesARowWithoutScoresRow(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	scorer := newFakeScorer()
	scorer.duringCall = func(context.Context, testScoreJob) { setBackToNew(t, db, id) }
	captureLog(t)

	runScoreStage(t, db, scorer, oneWorkerConfig(), scoreNow)

	call := getOnlyScoreCall(t, db, id)
	wantText(t, "answer_text", call.AnswerText, answerJSON(goodScoreResult()))
	wantNull(t, "error", call.Error)
	if call.ScoresID.Valid {
		t.Errorf("scores_id = %d, want NULL", call.ScoresID.Int64)
	}
	if countScores(t, db) != 0 || countRows(t, db, "unscored_calls") != 1 {
		t.Errorf("scores rows %d, unscored_calls rows %d, want 0 and 1", countScores(t, db), countRows(t, db, "unscored_calls"))
	}
}

// The score_calls row is written last: when its insert fails, the rows
// the cap per day and the attempts need are saved already, and a systemic
// error still says why the run stopped.
func TestScoreCalls_FailedRecordKeepsTheRowsTheCapAndAttemptsNeed(t *testing.T) {
	tests := []struct {
		name   string
		script func(scorer *fakeScorer, db *sql.DB, id int64)
		check  func(t *testing.T, db *sql.DB, id int64, err error)
	}{
		{name: "scored: state and scores row stay", script: func(*fakeScorer, *sql.DB, int64) {},
			check: func(t *testing.T, db *sql.DB, id int64, _ error) {
				wantScoreState(t, "job 1", getScoreStateRow(t, db, id), scoredRow(scoreNow))
				if n := countScores(t, db); n != 1 {
					t.Errorf("%d scores rows, want 1", n)
				}
			}},
		{name: "failed check: attempt and unscored_calls row stay",
			script: func(scorer *fakeScorer, _ *sql.DB, _ int64) { scorer.answerWithText(1, "not JSON") },
			check: func(t *testing.T, db *sql.DB, id int64, _ error) {
				if got := getScoreStateRow(t, db, id); got.Attempts != 1 {
					t.Errorf("attempts = %d, want 1", got.Attempts)
				}
				if n := countRows(t, db, "unscored_calls"); n != 1 {
					t.Errorf("%d unscored_calls rows, want 1", n)
				}
			}},
		{name: "job left detailed: unscored_calls row stays",
			script: func(scorer *fakeScorer, db *sql.DB, id int64) {
				scorer.duringCall = func(context.Context, testScoreJob) { setBackToNew(t, db, id) }
			},
			check: func(t *testing.T, db *sql.DB, _ int64, _ error) {
				if n := countRows(t, db, "unscored_calls"); n != 1 {
					t.Errorf("%d unscored_calls rows, want 1", n)
				}
			}},
		{name: "systemic error: the reason is still returned",
			script: func(scorer *fakeScorer, _ *sql.DB, _ int64) { scorer.failSystemic(1) },
			check: func(t *testing.T, _ *sql.DB, _ int64, err error) {
				if !errors.Is(err, ErrScoreSystemic) || !strings.Contains(err.Error(), "save call") {
					t.Errorf("err = %v, want the systemic error and the failed record", err)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			if _, err := db.Exec(`
				CREATE TRIGGER refuse_score_call BEFORE INSERT ON score_calls
				BEGIN SELECT RAISE(ABORT, 'test: insert refused'); END`); err != nil {
				t.Fatal(err)
			}
			scorer := newFakeScorer()
			tt.script(scorer, db, id)
			captureLog(t)

			err := callScoreStage(context.Background(), db, scorer, oneWorkerConfig(), scoreNow)

			if err == nil {
				t.Error("err = nil, want the failed record: a database error stops the run")
			}
			tt.check(t, db, id, err)
		})
	}
}

// ---------------------------------------------------------------------------
// 6. The system prompt: once per prompt_version
// ---------------------------------------------------------------------------

func TestScoreCalls_SystemPromptIsStoredOncePerVersion(t *testing.T) {
	api := newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(map[string]any) {}))
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	captureLog(t)
	const otherProfile = "Network engineer, wants on-site work in Sylvania." // made up

	// runWithProfile scores job n with the real scorer reading profile.
	runWithProfile := func(t *testing.T, n int, profile string, now time.Time) {
		t.Helper()
		addScoreJob(t, db, company, n, scoreJob{})
		if err := RunScore(context.Background(), db, realScorerStageConfigWithProfile(profile), now); err != nil {
			t.Fatalf("RunScore: %v", err)
		}
	}
	// storedPrompt returns the text stored for version, "" for none.
	storedPrompt := func(t *testing.T, version string) string {
		t.Helper()
		var text string
		err := db.QueryRow(`SELECT system_prompt FROM score_prompts WHERE prompt_version = ?`, version).Scan(&text)
		if err != nil && err != sql.ErrNoRows {
			t.Fatal(err)
		}
		return text
	}

	runWithProfile(t, 1, realScorerProfile, scoreNow)
	firstSystemText := api.lastSentRequest(t).systemText()
	runWithProfile(t, 2, realScorerProfile, scoreLaterRun)

	t.Run("one row for two calls with the same profile, the text as sent", func(t *testing.T) {
		if n := countRows(t, db, "score_prompts"); n != 1 {
			t.Errorf("%d score_prompts rows, want 1", n)
		}
		if got := storedPrompt(t, promptVersion(realScorerProfile)); got != firstSystemText {
			t.Errorf("stored system prompt = %.80q..., want the text that was sent: %.80q...", got, firstSystemText)
		}
	})

	runWithProfile(t, 3, otherProfile, scoreThirdRun)

	t.Run("a changed profile adds a second row", func(t *testing.T) {
		if n := countRows(t, db, "score_prompts"); n != 2 {
			t.Errorf("%d score_prompts rows, want 2", n)
		}
		if got := storedPrompt(t, promptVersion(otherProfile)); got != api.lastSentRequest(t).systemText() {
			t.Errorf("stored system prompt of the new version = %.80q..., want the text that was sent", got)
		}
		if call := getOnlyScoreCall(t, db, 3); call.PromptVersion != promptVersion(otherProfile) {
			t.Errorf("prompt_version of the call = %q, want %q", call.PromptVersion, promptVersion(otherProfile))
		}
	})
}

// scoreRequestHash pins what one scorePromptPrefix stands for: the SHA-256
// of score_v1.md and of scoreSchema as JSON.
type scoreRequestHash struct{ prompt, schema string }

// scoreRequestHashes has one line per scorePromptPrefix. promptVersion
// hashes only the profile, so an edit of score_v1.md or scoreSchema makes a
// new version only when the prefix is raised by hand. Edited one? Raise the
// prefix (score-v2- → score-v3-) and add a line here; never change a line.
var scoreRequestHashes = map[string]scoreRequestHash{
	"score-v1-": {prompt: "d9e9a057f183f1f2898bcbaa70af937a13ba52f4ec01c1e1be40f82176b60092"}, // the schema was not pinned
	"score-v2-": {prompt: "d9e9a057f183f1f2898bcbaa70af937a13ba52f4ec01c1e1be40f82176b60092",
		schema: "3a9ceedca90bf90f6ed715f547733061aa78606c294e32dcfb05be773063dde5"},
	"score-v3-": {prompt: "2b596db1a1d537a971afe5cca9f8d4162dba0bdb20ebc132502c1484c353597a",
		schema: "eaf8acfc801b838fefc01530fed07a9d1c4c2049ef3a1025deeb3eb2d186f018"},
	"score-v5-": {prompt: "7dde41729c08c02dea92ba822999367cffdd4fe6c768a262cf6cbc6b6a1e5250",
		schema: "9be60f505943c6a7f07bb66ac0b202f995fb6f587bdbf93b9cf9d64355de6ebb"},
}

// An edit without a new scorePromptPrefix would store the new text under
// the old version, and score_prompts keeps the old text.
func TestScoreRequest_EditNeedsANewPromptVersion(t *testing.T) {
	schemaJSON, err := json.Marshal(scoreSchema)
	if err != nil {
		t.Fatal(err)
	}
	hashOf := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	got := scoreRequestHash{prompt: hashOf([]byte(scorePrompt)), schema: hashOf(schemaJSON)}
	if want := scoreRequestHashes[scorePromptPrefix]; got != want {
		t.Errorf("score_v1.md and scoreSchema have the hashes\n  %+v\nbut %q is pinned to\n  %+v\nraise scorePromptPrefix in score.go and add the new prefix and hashes to scoreRequestHashes", got, scorePromptPrefix, want)
	}
}

// ---------------------------------------------------------------------------
// 7. score.keep_calls_days: older rows go at the stage's start
// ---------------------------------------------------------------------------

func TestScoreCalls_RowsOlderThanKeepCallsDaysAreDeleted(t *testing.T) {
	ages := map[string]time.Duration{ // made up rows, by how long ago they were made
		"31 days":          31 * 24 * time.Hour,
		"40 days, debug":   40 * 24 * time.Hour,
		"29 days":          29 * 24 * time.Hour,
		"an hour":          time.Hour,
		"30 days less 1 s": 30*24*time.Hour - time.Second,
	}
	tests := []struct {
		name     string
		keepDays int
		wantLeft []string
	}{
		{name: "30 deletes the rows older than 30 days", keepDays: 30,
			wantLeft: []string{"29 days", "30 days less 1 s", "an hour"}},
		{name: "0 deletes nothing", keepDays: 0,
			wantLeft: []string{"29 days", "30 days less 1 s", "31 days", "40 days, debug", "an hour"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{state: "scored"})
			addOldScore(t, db, id, scoreNow.Add(-60*24*time.Hour))
			if _, err := db.Exec(`INSERT INTO score_prompts (prompt_version, system_prompt, first_used_at)
				VALUES ('score-v1-00000000', 'made up', '2026-01-01T00:00:00Z')`); err != nil {
				t.Fatal(err)
			}
			for name, age := range ages {
				if _, err := db.Exec(`
					INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model,
					                         effort, max_tokens, duration_ms, error, is_debug)
					VALUES (?, ?, 'score-v1-00000000', 'made up', 'fake-model', 'low', 16000, 1, ?, ?)`,
					id, scoreNow.Add(-age).Format(time.RFC3339), name, strings.Contains(name, "debug")); err != nil {
					t.Fatal(err)
				}
			}
			cfg := oneWorkerConfig()
			cfg.KeepCallsDays = tt.keepDays
			captureLog(t)

			runScoreStage(t, db, newFakeScorer(), cfg, scoreNow) // no job to score: only the clean-up

			var left []string
			for _, call := range getScoreCalls(t, db, id) {
				left = append(left, call.Error.String)
			}
			slices.Sort(left)
			if !slices.Equal(left, tt.wantLeft) {
				t.Errorf("rows left: %q, want %q", left, tt.wantLeft)
			}
			if countRows(t, db, "scores") != 1 || countRows(t, db, "score_prompts") != 1 {
				t.Error("a scores or score_prompts row was deleted, want both kept forever")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 8. The stage's log lines name ids only
// ---------------------------------------------------------------------------

func TestScoreCalls_LogLinesNameIDsOnly(t *testing.T) {
	const (
		jobTextMarker = "JOBTEXT-MARKER-91c2" // made up
		profileMarker = "PROFILE-MARKER-7f3a" // made up
		answerMarker  = "ANSWER-MARKER-2d4e"  // made up
		companyMarker = scoreCompanyName      // the company name is job text too
		jobText       = "Tune GPU clusters. " + jobTextMarker
		profile       = "Made-up profile. " + profileMarker
	)
	answers := map[string][]byte{
		"good answer": fakeAnswerWith(t, func(answer map[string]any) {
			answer["content"] = []any{textBlock(answerTextWith(t, func(s *JobScore) { s.Summary = answerMarker }))}
		}),
		"answer that fails a check": fakeAnswerWith(t, func(answer map[string]any) {
			answer["content"] = []any{textBlock("Not JSON. " + answerMarker)}
		}),
		"refusal": fakeAnswerWith(t, func(answer map[string]any) {
			answer["stop_reason"] = "refusal"
			answer["content"] = []any{textBlock(answerMarker)}
		}),
	}
	logOutput := captureLog(t)
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			newFakeAnthropicAPI(t, http.StatusOK, answer)
			db := newTestDB(t)
			addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{text: str(jobText)})
			cfg := realScorerStageConfigWithProfile(profile)
			cfg.KeepCallsDays = 30

			if err := RunScore(context.Background(), db, cfg, scoreNow); err != nil {
				t.Fatalf("RunScore: %v", err)
			}
		})
	}

	for _, marker := range []string{jobTextMarker, profileMarker, answerMarker, companyMarker, scoreTitleOf(1)} {
		if strings.Contains(logOutput.String(), marker) {
			t.Errorf("the log holds %q; log lines name ids only:\n%s", marker, logOutput)
		}
	}
}

// ---------------------------------------------------------------------------
// 9. The debug run: `gogetjob score -job N`
// ---------------------------------------------------------------------------

func TestScoreDebug_PrintsEverythingAndChangesNothingElse(t *testing.T) {
	const thinking = "The job asks for GPU clusters; the profile has them." // made up
	api := newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(answer map[string]any) {
		answer["id"] = "msg_debug_made_up"
		answer["content"] = []any{
			map[string]any{"type": "thinking", "thinking": thinking, "signature": "made-up"},
			textBlock(answerTextWith(t, func(s *JobScore) {
				s.Categories.TechFit.Evidence = []string{quoteTech, quoteInvented}
			})),
		}
	}))
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	id := addScoreJob(t, db, company, 1, scoreJob{state: "scored"}) // whatever its state
	addOldScore(t, db, id, earlierToday)
	addScoreJob(t, db, company, 2, scoreJob{}) // a job the cap per day is asked for
	// MaxPerRun above MaxPerDay: allowedCalls is then 150 − the calls of the
	// last 24 h, so one more counted call shows.
	stageCfg := ScoreConfig{Scorer: newRealScorer(realScorerConfig()), MaxPerRun: 1000, MaxPerDay: 150, RequestTimeout: 5 * time.Second}
	allowedBefore, err := allowedCalls(context.Background(), db, stageCfg, scoreNow)
	if err != nil {
		t.Fatal(err)
	}
	stateBefore := getScoreStateRow(t, db, id)
	scoresBefore := getStoredScores(t, db, id)
	logOutput := captureLog(t)
	var out bytes.Buffer

	err = RunScoreDebug(context.Background(), db, debugScoreConfig(t), []int64{id}, scoreNow, &out)

	if err != nil {
		t.Fatalf("RunScoreDebug: %v\noutput:\n%s", err, &out)
	}
	printed := out.String()
	t.Run("it prints input, thinking, answer, checks and call facts", func(t *testing.T) {
		for _, want := range []string{
			promptVersion(realScorerProfile),   // prompt version
			formatJobMessage(scoreJobInput(1)), // the user message
			thinking,                           // the thinking summary
			quoteInvented,                      // the answer as it came
			"quotes removed: 1",                // what the checks did
			"overall:        8.00",
			"fits:           made-up fits", "gap:            made-up gap",
			"end_turn", "msg_debug_made_up", fakeRequestID, // call facts
			"input 700", "cache write 0", "cache read 1100", "output 500",
			"duration:",
		} {
			if !strings.Contains(printed, want) {
				t.Errorf("the output lacks %q:\n%s", want, printed)
			}
		}
		if strings.Contains(printed, "== all jobs ==") {
			t.Errorf("the output of one job has the summary of a list:\n%s", printed)
		}
	})
	t.Run("one score_calls row with is_debug = 1, no scores row", func(t *testing.T) {
		call := getOnlyScoreCall(t, db, id)
		if !call.IsDebug || call.ScoresID.Valid || call.QuotesRemoved != 1 {
			t.Errorf("is_debug %v, scores_id %v, quotes_removed %d, want true, NULL, 1", call.IsDebug, call.ScoresID, call.QuotesRemoved)
		}
	})
	t.Run("state, scores rows and the cap per day are unchanged", func(t *testing.T) {
		wantScoreState(t, "job 1", getScoreStateRow(t, db, id), stateBefore)
		if got := getStoredScores(t, db, id); len(got) != len(scoresBefore) {
			t.Errorf("%d scores rows, want %d", len(got), len(scoresBefore))
		}
		allowedAfter, err := allowedCalls(context.Background(), db, stageCfg, scoreNow)
		if err != nil {
			t.Fatal(err)
		}
		if allowedAfter != allowedBefore {
			t.Errorf("allowed calls = %d after the debug run, want %d: it does not count for the cap per day", allowedAfter, allowedBefore)
		}
	})
	t.Run("its request asks for the thinking summary", func(t *testing.T) {
		var thinkingConfig struct{ Type, Display string }
		if err := json.Unmarshal(api.lastSentRequest(t).Thinking, &thinkingConfig); err != nil ||
			thinkingConfig.Type != "adaptive" || thinkingConfig.Display != "summarized" {
			t.Errorf("thinking = %s, want {\"type\":\"adaptive\",\"display\":\"summarized\"}", api.lastSentRequest(t).Thinking)
		}
	})
	t.Run("the job text stays out of the log", func(t *testing.T) {
		if strings.Contains(logOutput.String(), quoteTech) {
			t.Errorf("the log holds job text:\n%s", logOutput)
		}
	})
}

// A failed call is printed and recorded too, and is the run's error.
func TestScoreDebug_FailedCheckIsPrintedRecordedAndReturned(t *testing.T) {
	newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(answer map[string]any) {
		answer["content"] = []any{textBlock("Score: 8 out of 10")}
	}))
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	stateBefore := getScoreStateRow(t, db, id)
	captureLog(t)
	var out bytes.Buffer

	err := RunScoreDebug(context.Background(), db, debugScoreConfig(t), []int64{id}, scoreNow, &out)

	if err == nil || !strings.Contains(err.Error(), "decode the answer") {
		t.Errorf("err = %v, want the check's error", err)
	}
	if !strings.Contains(out.String(), "Score: 8 out of 10") || !strings.Contains(out.String(), "decode the answer") {
		t.Errorf("the output lacks the answer or the error:\n%s", &out)
	}
	call := getOnlyScoreCall(t, db, id)
	wantErrorContaining(t, call.Error, "decode the answer")
	wantScoreState(t, "job 1", getScoreStateRow(t, db, id), stateBefore) // no attempt counted
}

func TestScoreDebug_UnknownJobIsAnError(t *testing.T) {
	newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(map[string]any) {}))
	db := newTestDB(t)
	captureLog(t)
	var out bytes.Buffer

	err := RunScoreDebug(context.Background(), db, debugScoreConfig(t), []int64{99}, scoreNow, &out)

	if err == nil || !strings.Contains(err.Error(), "99") {
		t.Errorf("err = %v, want an error that names job 99", err)
	}
	if n := countRows(t, db, "score_calls"); n != 0 {
		t.Errorf("%d score_calls rows, want 0", n)
	}
}

// debugJobsWithFake runs RunScoreDebug on jobIDs with the fake scorer.
func debugJobsWithFake(db *sql.DB, scorer *fakeScorer, jobIDs []int64) (printed string, err error) {
	var out bytes.Buffer
	cfg := ScoreConfig{Scorer: fakeScorerAdapter{scorer}, RequestTimeout: 5 * time.Second, Weights: DefaultScoreWeights}
	err = RunScoreDebug(context.Background(), db, cfg, jobIDs, scoreNow, &out)
	return out.String(), err
}

func TestScoreDebug_SeveralJobsOneAfterAnother(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
	statesBefore := getScoreStateRows(t, db, ids)
	scorer := newFakeScorer()
	scorer.answerWith(2, scoreResultWithScores(2, 2, 2, 2))
	captureLog(t)

	printed, err := debugJobsWithFake(db, scorer, []int64{ids[2], ids[1], ids[2]}) // job 3 twice

	if err != nil {
		t.Fatalf("RunScoreDebug: %v\noutput:\n%s", err, printed)
	}
	t.Run("one call per id in the typed order, never two at once", func(t *testing.T) {
		wantCallsInOrder(t, scorer, 3, 2, 3)
		if n := scorer.mostRunningAtOnce(); n != 1 {
			t.Errorf("%d calls at the same time, want 1", n)
		}
	})
	t.Run("one debug row per call, nothing else changed", func(t *testing.T) {
		for i, wantRows := range []int{0, 1, 2} {
			calls := getScoreCalls(t, db, ids[i])
			if len(calls) != wantRows {
				t.Errorf("job %d has %d score_calls rows, want %d", ids[i], len(calls), wantRows)
			}
			for _, call := range calls {
				if !call.IsDebug || call.ScoresID.Valid {
					t.Errorf("job %d: is_debug %v, scores_id %v, want true, NULL", ids[i], call.IsDebug, call.ScoresID)
				}
			}
			wantScoreState(t, fmt.Sprintf("job %d", ids[i]), getScoreStateRow(t, db, ids[i]), statesBefore[i])
		}
		if countScores(t, db) != 0 || countRows(t, db, "unscored_calls") != 0 {
			t.Error("a scores or unscored_calls row was written, want none")
		}
	})
	t.Run("the full output of each call, then one line per call and all tokens", func(t *testing.T) {
		if n := strings.Count(printed, "== user message =="); n != 3 {
			t.Errorf("%d calls printed in full, want 3:\n%s", n, printed)
		}
		_, summary, _ := strings.Cut(printed, "== all jobs ==\n")
		const scoresOfJob3 = "overall 7.80, tech_fit 10, role_fit 8, seniority_fit 6, location_fit 4\n"
		want := "job 3:          " + scoresOfJob3 +
			"job 2:          overall 2.00, tech_fit 2, role_fit 2, seniority_fit 2, location_fit 2\n" +
			"job 3:          " + scoresOfJob3 +
			"tokens:         input 1500, cache write 0, cache read 7500, output 4500\n" // 3 × the fake's 500, 2500, 1500
		if summary != want {
			t.Errorf("summary =\n%s\nwant\n%s", summary, want)
		}
	})
}

func TestScoreDebug_FailedJobDoesNotStopTheOthers(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
	scorer := newFakeScorer()
	scorer.answerWithText(1, "not JSON")
	scorer.failWith(2, errors.New("made-up error\nof two lines"))
	captureLog(t)

	printed, err := debugJobsWithFake(db, scorer, []int64{99, ids[0], ids[1], ids[2]}) // 99 does not exist

	if err == nil || !strings.Contains(err.Error(), "3 of 4 jobs failed") {
		t.Errorf("err = %v, want \"3 of 4 jobs failed\"", err)
	}
	wantCallsInOrder(t, scorer, 1, 2, 3)
	_, summary, _ := strings.Cut(printed, "== all jobs ==\n")
	for _, want := range []string{
		"job 99:         error: score: job 99 not found\n",
		"job 1:          error: decode the answer",
		"job 2:          error: made-up error of two lines\n", // one line per job
		"job 3:          overall 7.80",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("the summary lacks %q:\n%s", want, summary)
		}
	}
	if n := countRows(t, db, "score_calls"); n != 3 {
		t.Errorf("%d score_calls rows, want 3: a failed call and a rejected answer are recorded too", n)
	}
}

func TestScoreDebug_ErrorOfEveryJobStopsTheList(t *testing.T) {
	tests := []struct {
		name       string
		breakCalls func(t *testing.T, scorer *fakeScorer, db *sql.DB)
		wantError  string
	}{
		{name: "systemic error", breakCalls: func(_ *testing.T, scorer *fakeScorer, _ *sql.DB) { scorer.failSystemic(1) },
			wantError: "system failure"},
		{name: "a paid call that cannot be recorded", breakCalls: func(t *testing.T, _ *fakeScorer, db *sql.DB) {
			if _, err := db.Exec(`
				CREATE TRIGGER refuse_score_call BEFORE INSERT ON score_calls
				BEGIN SELECT RAISE(ABORT, 'test: insert refused'); END`); err != nil {
				t.Fatal(err)
			}
		}, wantError: "insert refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
			scorer := newFakeScorer()
			tt.breakCalls(t, scorer, db)
			captureLog(t)

			printed, err := debugJobsWithFake(db, scorer, ids)

			if n := scorer.callCount(); n != 1 {
				t.Errorf("%d calls, want 1: every following job would fail the same way", n)
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) || !strings.Contains(err.Error(), "stopped after 1 of 3 jobs") {
				t.Errorf("err = %v, want %q and \"stopped after 1 of 3 jobs\"", err, tt.wantError)
			}
			if !strings.Contains(printed, "== all jobs ==\njob 1:") {
				t.Errorf("the output lacks the summary of the call that was made:\n%s", printed)
			}
		})
	}
}

// The request of poll does not ask for the thinking summary: only the
// debug run does.
func TestRealScorer_PollRequestAsksForNoThinkingSummary(t *testing.T) {
	api := newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(map[string]any) {}))

	if _, err := scoreOnce(t, realScorerConfig(), realScorerJob); err != nil {
		t.Fatalf("Score: %v", err)
	}

	if thinking := api.lastSentRequest(t).Thinking; thinking != nil {
		t.Errorf("thinking = %s, want none in the request of poll", thinking)
	}
}

// The request id belongs to the last attempt: when the SDK's retry gets no
// answer at all, the id of the attempt before (a 500) is not kept.
func TestRealScorer_RequestIDIsTheLastAttempts(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("request-id", "req_first_attempt_made_up")
			w.Header().Set("x-should-retry", "true")
			w.Header().Set("retry-after-ms", "1")
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"made up"}}`)
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack() // no answer: close the connection
		if err == nil {
			conn.Close()
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	t.Setenv("ANTHROPIC_API_KEY", "made-up-test-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")

	answer, err := scoreOnce(t, realScorerConfig(), realScorerJob) // 3 attempts, about 1.5 s

	if err == nil {
		t.Fatal("Score: err = nil, want an error: no attempt got an answer")
	}
	if attempts.Load() < 2 {
		t.Fatalf("%d attempts, want the SDK to retry after the 500", attempts.Load())
	}
	if answer.Facts.RequestID != "" {
		t.Errorf("RequestID = %q, want \"\": the last attempt got no answer", answer.Facts.RequestID)
	}
}

// debugScoreConfig is the config of a debug run: the real scorer that asks
// for the thinking summary, built as `gogetjob score` builds it.
func debugScoreConfig(t *testing.T) ScoreConfig {
	t.Helper()
	cfg := realScorerConfig()
	profilePath := filepath.Join(t.TempDir(), "score-profile.md")
	if err := os.WriteFile(profilePath, []byte(cfg.Profile), 0o600); err != nil {
		t.Fatal(err)
	}
	scorer, err := NewAnthropicDebugScorer(cfg.Model, anthropic.OutputConfigEffort(cfg.Effort), profilePath)
	if err != nil {
		t.Fatal(err)
	}
	return ScoreConfig{
		Scorer:         scorer,
		RequestTimeout: 5 * time.Second,
		Weights:        DefaultScoreWeights,
	}
}
