package main

// Failing test for issue #28, part A: one poll run without a scorer.
//
// Until part B there is no scorer. Rule this test checks:
//   - runPoll calls the scoring stage after the detail stage. Without a
//     scorer the stage logs one line and does nothing: runPoll returns no
//     error, the job stays 'detailed', no scores row is written.
//
// The stage itself is tested in internal/match/score_test.go. You connect
// this test in callRunPollWithoutScorer below; until then it fails with
// "not implemented". The helpers are those of poll_test.go.
//
// All companies and jobs here are made up. No network.

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"gogetjob/internal/match"
	"gogetjob/internal/poller"
)

// callRunPollWithoutScorer runs your runPoll once, with no scorer.
//
// runPoll will need what the scoring stage needs; how it gets that is your
// choice (one more argument, for example). Pass it here with the scorer
// left out: a plain nil. Pass the other arguments on as they are, and
// return runPoll's error.
func callRunPollWithoutScorer(ctx context.Context, db *sql.DB, companyPoller *poller.Poller, prefilterPath string, detailCfg match.DetailConfig) error {
	noScorer := match.ScoreConfig{} // Scorer is a plain nil; the other fields are not read without one
	return runPoll(ctx, db, companyPoller, prefilterPath, detailCfg, noScorer)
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
