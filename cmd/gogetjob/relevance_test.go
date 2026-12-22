package main

// Tests for issue #69: poll and the debug run build the relevance checker
// (buildRelevanceChecker, config.go).
//
// Rules these tests check:
//
//   - Switched on when config.yaml says nothing. score.relevance.enabled:
//     false → no checker (a plain nil) and no error.
//   - No ANTHROPIC_API_KEY → no checker and no error: nothing is scored.
//   - It reads the scorer's profile. A missing one is an error that names
//     the file (poll has stopped before: scorer_test.go).
//   - The checker asks score.relevance.model.
//   - One poll run with both real clients: a low predicted score drops the
//     job, and the scorer is not asked.
//   - The same with the binary: main gives poll the checker.
//   - The debug run prints the check before the scoring call.
//
// What the check does with the answers: internal/match/relevance_test.go.
// All data here is made up. No network.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gogetjob/internal/match"
	"gogetjob/internal/store"
)

// checkAnswerPlace is an answer of the fake Haiku that drops the job,
// escaped for a JSON string (fakeClaudeAPI.checkAnswer).
const checkAnswerPlace = `{\"work\":\"polishes zorbs\",\"skills\":5,\"role\":6,\"level\":7,\"place\":1,\"deal_breaker\":\"no\"}`

// noRelevanceCheck writes a config file that switches the check off and
// returns its path.
func noRelevanceCheck(t *testing.T) string {
	t.Helper()
	return writeTestFile(t, "config.yaml", "score:\n  relevance:\n    enabled: false\n")
}

func TestBuildRelevanceChecker(t *testing.T) {
	const noFile = "(no file)"
	tests := []struct {
		name        string
		config      string
		apiKey      string
		profile     string // noFile = the profile file does not exist
		wantChecker bool
		wantErr     bool
	}{
		{name: "no config: switched on", apiKey: "made-up-key", profile: testScoreProfile, wantChecker: true},
		{name: "enabled: true", config: "score:\n  relevance:\n    enabled: true\n", apiKey: "made-up-key", profile: testScoreProfile, wantChecker: true},
		{name: "enabled: false", config: "score:\n  relevance:\n    enabled: false\n", apiKey: "made-up-key", profile: testScoreProfile},
		{name: "no API key", apiKey: "", profile: noFile},
		{name: "no profile file", apiKey: "made-up-key", profile: noFile, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_API_KEY", tt.apiKey)
			profilePath := filepath.Join(t.TempDir(), "score-profile.md")
			if tt.profile != noFile {
				profilePath = writeTestFile(t, "score-profile.md", tt.profile)
			}

			checker, err := buildRelevanceChecker(writeTestFile(t, "config.yaml", tt.config), profilePath)

			if (checker != nil) != tt.wantChecker {
				t.Errorf("checker = %v, want one: %v", checker, tt.wantChecker)
			}
			if (err != nil) != tt.wantErr || (err != nil && !strings.Contains(err.Error(), profilePath)) {
				t.Errorf("err = %v, want one that names %s: %v", err, profilePath, tt.wantErr)
			}
		})
	}
}

func TestBuildRelevanceChecker_ModelComesFromConfig(t *testing.T) {
	api := startFakeClaudeAPI(t)
	configPath := writeTestFile(t, "config.yaml", "score:\n  relevance:\n    model: claude-made-up-9\n")
	checker, err := buildRelevanceChecker(configPath, writeTestFile(t, "score-profile.md", testScoreProfile))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := checker.CheckRelevance(context.Background(), match.JobToCheck{Title: "HPC Engineer"}); err != nil {
		t.Fatalf("CheckRelevance: %v", err)
	}

	if model, _ := api.lastModelAndEffort(t); model != "claude-made-up-9" {
		t.Errorf("model = %q, want the one of config.yaml", model)
	}
}

// A poll run with both real clients against the fake API: the predicted
// score is low, so the job is dropped and no scoring call is made.
func TestRunPoll_AnIrrelevantJobIsDroppedWithoutAScoringCall(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	captureLog(t)
	api := startFakeClaudeAPI(t)
	api.checkAnswer = checkAnswerPlace
	noConfig := filepath.Join(t.TempDir(), "no-config.yaml")
	scoreCfg, err := loadScoreConfig(noConfig)
	if err != nil {
		t.Fatal(err)
	}
	profilePath := writeTestFile(t, "score-profile.md", testScoreProfile)
	if scoreCfg.Scorer, err = buildScorer(noConfig, profilePath); err != nil {
		t.Fatal(err)
	}
	if scoreCfg.Relevance.Checker, err = buildRelevanceChecker(noConfig, profilePath); err != nil {
		t.Fatal(err)
	}

	err = runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake), scoreCfg, match.NotifyConfig{})
	if err != nil {
		t.Fatalf("runPoll: %v", err)
	}

	row := getStage(t, db, exampleCo, keptJob.SourceJobID)
	if row.State != "filtered_out" || row.Reason.String != "check: place" {
		t.Errorf("state %q, reason %q, want filtered_out and \"check: place\"", row.State, row.Reason.String)
	}
	if want := []string{"claude-haiku-5-5"}; !slices.Equal(api.modelsAsked(), want) {
		t.Errorf("models asked: %q, want %q only", api.modelsAsked(), want)
	}
}

func TestRunScoreDebug_PrintsTheRelevanceCheckFirst(t *testing.T) {
	api := startFakeClaudeAPI(t)
	api.checkAnswer = checkAnswerPlace
	db := newTestDB(t)
	jobID := addJobToDebug(t, db)
	var out bytes.Buffer

	err := runScoreDebug(context.Background(), db, "no-config.yaml", writeTestFile(t, "score-profile.md", testScoreProfile), []int64{jobID}, &out)

	if err != nil {
		t.Fatalf("runScoreDebug: %v\noutput:\n%s", err, &out)
	}
	check, score := strings.Index(out.String(), "predicted:      4.05, below the cut line 5"), strings.Index(out.String(), "overall:")
	if check < 0 || score < 0 || check > score {
		t.Errorf("want the predicted score, then the score:\n%s", &out)
	}
}

// main must hand the checker to poll: without it every job would go to the
// scorer, and nothing but the bill would show it.
func TestBinary_PollChecksTheRelevance(t *testing.T) {
	workDir := t.TempDir()
	api := startFakeClaudeAPI(t)
	api.checkAnswer = checkAnswerPlace
	gogetjob := buildGogetjob(t, workDir, startCountingProxy(t).url)
	gogetjob.env = append(slices.Clone(gogetjob.env),
		"ANTHROPIC_API_KEY=made-up-test-key", "ANTHROPIC_BASE_URL="+os.Getenv("ANTHROPIC_BASE_URL")) // set by startFakeClaudeAPI
	dbPath := workDir + "/test.db"
	gogetjob.runWantExitZero(t, "-db", dbPath, "migrate")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	jobID := addJobToDebug(t, db)
	if _, err := db.Exec(`UPDATE applications SET state = 'detailed' WHERE job_id = ?`, jobID); err != nil {
		t.Fatal(err)
	}

	gogetjob.runWantExitZero(t, "-db", dbPath, "-config", workDir+"/no-config.yaml", "-prefilter", workDir+"/no-prefilter.yaml",
		"-score-profile", writeTestFile(t, "score-profile.md", testScoreProfile), "poll", "-stages", "score")

	if want := []string{"claude-haiku-5-5"}; !slices.Equal(api.modelsAsked(), want) {
		t.Errorf("models asked: %q, want %q only", api.modelsAsked(), want)
	}
}
