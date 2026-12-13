package main

// Tests for issue #28, part A: the scoring stage in one poll run.
//
// Until #39 there is no scorer. Rules these tests check:
//   - runPoll calls the scoring stage after the detail stage. Without a
//     scorer the stage logs one line and does nothing: runPoll returns no
//     error, the job stays 'detailed', no scores row is written.
//   - A systemic error of the scorer (e.g. a wrong API key) makes runPoll
//     return an error, so cron sees the run fail.
//
// The stage itself is tested in internal/match/score_test.go. You connect
// this test in callRunPollWithoutScorer below; until then it fails with
// "not implemented". The helpers are those of poll_test.go.
//
// All companies and jobs here are made up. No network.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/poller"
	"gogetjob/internal/source"
)

// callRunPollWithoutScorer runs your runPoll once, with no scorer.
//
// runPoll will need what the scoring stage needs; how it gets that is your
// choice (one more argument, for example). Pass it here with the scorer
// left out: a plain nil. Pass the other arguments on as they are, and
// return runPoll's error.
func callRunPollWithoutScorer(ctx context.Context, db *sql.DB, companyPoller *poller.Poller, prefilterPath string, detailCfg match.DetailConfig) error {
	noScorer := match.ScoreConfig{} // Scorer is a plain nil; the other fields are not read without one
	return runPoll(ctx, db, companyPoller, prefilterPath, detailCfg, noScorer, match.NotifyConfig{})
}

func TestRunPoll_WithoutScorerLogsOneLineAndEndsWithoutError(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	logOutput := captureLog(t)

	err := callRunPollWithoutScorer(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake))
	if err != nil {
		t.Fatalf("runPoll without a scorer: err = %v, want nil", err)
	}

	t.Run("the job waits in detailed", func(t *testing.T) {
		if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateDetailed {
			t.Errorf("state = %q, want %q", row.State, stateDetailed)
		}
	})

	t.Run("no scores row is written", func(t *testing.T) {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM scores`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("%d scores rows, want 0", count)
		}
	})

	t.Run("the log has one line of the scoring stage", func(t *testing.T) {
		const stagePrefix = "match: score"
		out := logOutput.String()
		if n := strings.Count(out, stagePrefix); n != 1 {
			t.Errorf("%d log lines with %q, want 1 (the stage says that there is no scorer)\nlog:\n%s", n, stagePrefix, out)
		}
	})
}

// systemicScorer fails every call with a systemic error, like a wrong API key.
type systemicScorer struct{}

func (systemicScorer) Score(context.Context, match.JobToScore) (match.ScoreAnswer, error) {
	return match.ScoreAnswer{}, fmt.Errorf("%w: test: the API key is wrong (made up)", match.ErrScoreSystemic)
}

// The job becomes 'detailed' in the same run, so the scorer is called only
// if scoring comes after the detail stage.
func TestRunPoll_SystemicScoringErrorFailsThePoll(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	captureLog(t)
	scoreCfg := match.ScoreConfig{
		Scorer: systemicScorer{}, MaxPerRun: 1, MaxPerDay: 1,
		RequestTimeout: time.Second, Workers: 1, Weights: match.DefaultScoreWeights,
	}

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake), scoreCfg, match.NotifyConfig{})

	if !errors.Is(err, match.ErrScoreSystemic) {
		t.Errorf("runPoll: err = %v, want one that wraps match.ErrScoreSystemic", err)
	}
	if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateDetailed {
		t.Errorf("state = %q, want %q: a systemic error changes no row", row.State, stateDetailed)
	}
}

// orderScorer remembers the titles it is asked to score and fails each call
// for that job only: the test needs the order, not a score.
type orderScorer struct{ titles []string } // one worker, so no lock

func (s *orderScorer) Score(_ context.Context, job match.JobToScore) (match.ScoreAnswer, error) {
	s.titles = append(s.titles, job.Title)
	return match.ScoreAnswer{}, errors.New("test: no answer (made up)")
}

// #40: the boost words of the word list file reach the scoring stage, so the
// one call goes to the older job with a boost word, not to the newer one.
func TestRunPoll_BoostWordsSetTheScoringOrder(t *testing.T) {
	db := newTestDB(t)
	addCompany(t, db, "exampleco")
	oldRankedJob := source.Job{ // made up
		SourceJobID: "3", Title: "Zorb Engineer", Location: "Remote",
		URL: "https://example.com/jobs/3", Description: "Build zorbs.",
	}
	fake := newFakeSource()
	fake.setJobs("exampleco", oldRankedJob, keptJob)
	captureLog(t)
	path := writeWordLists(t, wordLists+"boost: [zorb]\n")
	poll := func(scoreCfg match.ScoreConfig) {
		t.Helper()
		if err := runPoll(context.Background(), db, newTestPoller(db, fake), path, testDetailConfig(fake), scoreCfg, match.NotifyConfig{}); err != nil {
			t.Fatalf("runPoll: %v", err)
		}
	}
	poll(match.ScoreConfig{}) // no scorer: both jobs wait in 'detailed'
	if _, err := db.Exec(`UPDATE jobs SET first_seen_at = '2000-01-01T00:00:00Z' WHERE source_job_id = '3'`); err != nil {
		t.Fatal(err)
	}
	scorer := &orderScorer{}

	poll(match.ScoreConfig{
		Scorer: scorer, MaxPerRun: 1, MaxPerDay: 1,
		RequestTimeout: time.Second, Workers: 1, Weights: match.DefaultScoreWeights,
	})

	if want := []string{oldRankedJob.Title}; !slices.Equal(scorer.titles, want) {
		t.Errorf("scored = %q, want %q: the job with a boost word, though it is older", scorer.titles, want)
	}
}
