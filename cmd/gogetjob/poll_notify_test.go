package main

// Tests for issue #41: the notify stage in one poll run.
//
// Until #43 there is no sender. Rules these tests check:
//   - runPoll calls the notify stage after the scoring stage, so a job
//     scored in a run is alerted in the same run.
//   - Without a sender the stage logs one line and does nothing: runPoll
//     returns no error.
//   - A systemic send error (e.g. a wrong bot token) makes runPoll return
//     an error, so cron sees the run fail; the job stays 'scored'.
//
// The stage itself is tested in internal/match/notify_test.go. The helpers
// are those of poll_test.go.
//
// All companies and jobs here are made up. No network.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/match"
)

// goodAnswer is a scorer's answer that passes every check: score 9 in
// every category, no quotes, so overall is 9 whatever the weights.
const goodAnswer = `{"categories": {` +
	`"tech_fit": {"score": 9, "evidence": [], "reason": "Made-up reason, long enough."}, ` +
	`"role_fit": {"score": 9, "evidence": [], "reason": "Made-up reason, long enough."}, ` +
	`"seniority_fit": {"score": 9, "evidence": [], "reason": "Made-up reason, long enough."}, ` +
	`"location_fit": {"score": 9, "evidence": [], "reason": "Made-up reason, long enough."}}, ` +
	`"red_flags": [], "location_verdict": "eligible", "employment_type": "full_time", ` +
	`"salary": {"text": null, "source": "none"}, "summary": "Made-up summary of the job.", ` +
	`"fits": "made-up fits", "gap": "made-up gap"}`

// goodScorer gives every job goodAnswer.
type goodScorer struct{}

func (goodScorer) Score(context.Context, match.JobToScore) (match.ScoreAnswer, error) {
	return match.ScoreAnswer{Text: goodAnswer, Model: "test-model", PromptVersion: "score-test-00000000"}, nil
}

// testScoreConfig is a scoring config with goodScorer: one call, one worker.
func testScoreConfig() match.ScoreConfig {
	return match.ScoreConfig{
		Scorer: goodScorer{}, MaxPerRun: 1, MaxPerDay: 1,
		RequestTimeout: time.Second, Workers: 1, Weights: match.DefaultScoreWeights,
	}
}

// recordingSender remembers every alert; with isSystemic set, every send
// fails with a systemic error, like a wrong bot token.
type recordingSender struct {
	alerts     []match.Alert // one stage run, one send at a time, so no lock
	isSystemic bool
}

func (s *recordingSender) Send(_ context.Context, alert match.Alert) (match.AlertSendFacts, error) {
	s.alerts = append(s.alerts, alert)
	if s.isSystemic {
		return match.AlertSendFacts{MessageText: "made up", HTTPStatus: 401},
			fmt.Errorf("%w: test: the bot token is wrong (made up)", match.ErrNotifySystemic)
	}
	return match.AlertSendFacts{MessageText: "made up", HTTPStatus: 200, TelegramMessageID: 1}, nil
}

// testNotifyConfig is the notify config of #41 with sender.
func testNotifyConfig(sender match.Sender) match.NotifyConfig {
	return match.NotifyConfig{Sender: sender, MinOverall: match.DefaultNotifyMinOverall,
		TopOverall: match.DefaultNotifyTopOverall, MaxPerRun: match.DefaultNotifyMaxPerRun}
}

// The job is kept, detailed and scored in the same run, so it is alerted
// only if the notify stage comes after the scoring stage.
func TestRunPoll_ScoredJobIsAlertedInTheSameRun(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	sender := &recordingSender{}
	captureLog(t)

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake),
		testScoreConfig(), testNotifyConfig(sender))

	if err != nil {
		t.Fatalf("runPoll: %v", err)
	}
	if len(sender.alerts) != 1 || sender.alerts[0].Title != keptJob.Title {
		t.Fatalf("alerts = %+v, want one for %q", sender.alerts, keptJob.Title)
	}
	if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateNotified {
		t.Errorf("state = %q, want %q", row.State, stateNotified)
	}
}

func TestRunPoll_WithoutSenderLogsOneLineAndEndsWithoutError(t *testing.T) {
	db := newTestDB(t)
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	addCompany(t, db, "exampleco")
	logOutput := captureLog(t)

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake),
		testScoreConfig(), match.NotifyConfig{}) // Sender is a plain nil

	if err != nil {
		t.Fatalf("runPoll without a sender: err = %v, want nil", err)
	}
	const stagePrefix = "match: notify"
	if n := strings.Count(logOutput.String(), stagePrefix); n != 1 {
		t.Errorf("%d log lines with %q, want 1 (the stage says that there is no sender)\nlog:\n%s", n, stagePrefix, logOutput)
	}
}

func TestRunPoll_SystemicSendErrorFailsThePoll(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	captureLog(t)

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake),
		testScoreConfig(), testNotifyConfig(&recordingSender{isSystemic: true}))

	if !errors.Is(err, match.ErrNotifySystemic) {
		t.Errorf("runPoll: err = %v, want one that wraps match.ErrNotifySystemic", err)
	}
	if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateScored {
		t.Errorf("state = %q, want %q: a systemic error changes no row", row.State, stateScored)
	}
}
