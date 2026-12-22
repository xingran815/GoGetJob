package main

// Tests for issue #69: poll and the debug run build the relevance checker
// (buildRelevanceChecker, config.go).
//
// Rules these tests check:
//
//   - Switched on when config.yaml says nothing. score.relevance.enabled:
//     false → no checker (a plain nil) and no error, whatever files exist.
//   - No ANTHROPIC_API_KEY → no checker and no error: nothing is scored.
//   - Switched on with a key, but the profile missing, empty or broken → an error
//     that names the file and the key that switches the check off. The
//     binary stops before any fetch.
//   - The checker asks score.relevance.model.
//   - The checker comes with the country lists of the profile.
//   - One poll run with both real clients: a "no" drops the job, and the
//     scorer is not asked.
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

// testRelevanceProfile is the private part of the check's prompt: the
// country lists, then the questions. Made up.
const testRelevanceProfile = "---\nplaces_fine: [XA]\n---\n" +
	"- hands_on: Does the job polish zorbs?\n- wanted_area: Does it touch zorbs?\n- other_profession: Is it about blorbs?\n" +
	"- other_it: Is it about flarbs?\n- internship: Is it an internship?"

// Answers of the fake Haiku, escaped for a JSON string (checkVerdict).
const (
	checkAnswerAnotherProfession = `{\"hands_on\":\"yes\",\"wanted_area\":\"no\",\"other_profession\":\"yes\",\"other_it\":\"no\",` +
		`\"internship\":\"no\",\"countries\":[\"XA\"],\"remote\":\"no\"}`
	checkAnswerPlace = `{\"hands_on\":\"yes\",\"wanted_area\":\"yes\",\"other_profession\":\"no\",\"other_it\":\"no\",` +
		`\"internship\":\"no\",\"countries\":[\"XB\"],\"remote\":\"no\"}`
)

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
		{name: "no config: switched on", apiKey: "made-up-key", profile: testRelevanceProfile, wantChecker: true},
		{name: "enabled: true", config: "score:\n  relevance:\n    enabled: true\n", apiKey: "made-up-key", profile: testRelevanceProfile, wantChecker: true},
		{name: "enabled: false", config: "score:\n  relevance:\n    enabled: false\n", apiKey: "made-up-key", profile: testRelevanceProfile},
		{name: "enabled: false needs no profile", config: "score:\n  relevance:\n    enabled: false\n", apiKey: "made-up-key", profile: noFile},
		{name: "no API key", apiKey: "", profile: noFile},

		// --- the owner meant to check: poll must not go on without it ---
		{name: "no profile file", apiKey: "made-up-key", profile: noFile, wantErr: true},
		{name: "an empty profile file", apiKey: "made-up-key", profile: " \n", wantErr: true},
		{name: "a profile without country lists", apiKey: "made-up-key", profile: "Wants backend work in Freedonia.", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_API_KEY", tt.apiKey)
			profilePath := filepath.Join(t.TempDir(), "relevance-profile.md")
			if tt.profile != noFile {
				profilePath = writeTestFile(t, "relevance-profile.md", tt.profile)
			}

			checker, places, err := buildRelevanceChecker(writeTestFile(t, "config.yaml", tt.config), profilePath)

			if (checker != nil) != tt.wantChecker {
				t.Errorf("checker = %v, want one: %v", checker, tt.wantChecker)
			}
			if hasPlaces := len(places.Fine) > 0; hasPlaces != tt.wantChecker {
				t.Errorf("places = %+v, want the profile's lists: %v", places, tt.wantChecker)
			}
			if !tt.wantErr {
				if err != nil {
					t.Errorf("err = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), profilePath) || !strings.Contains(err.Error(), "score.relevance.enabled") {
				t.Errorf("err = %v, want one that names %s and score.relevance.enabled", err, profilePath)
			}
		})
	}
}

func TestBuildRelevanceChecker_ModelComesFromConfig(t *testing.T) {
	api := startFakeClaudeAPI(t)
	configPath := writeTestFile(t, "config.yaml", "score:\n  relevance:\n    model: claude-made-up-9\n")
	checker, _, err := buildRelevanceChecker(configPath, writeTestFile(t, "relevance-profile.md", testRelevanceProfile))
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

// A poll run with both real clients against the fake API: the check says
// "no", so the job is dropped and no scoring call is made.
func TestRunPoll_AnIrrelevantJobIsDroppedWithoutAScoringCall(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	captureLog(t)
	api := startFakeClaudeAPI(t)
	api.checkVerdict = checkAnswerAnotherProfession
	noConfig := filepath.Join(t.TempDir(), "no-config.yaml")
	scoreCfg, err := loadScoreConfig(noConfig)
	if err != nil {
		t.Fatal(err)
	}
	if scoreCfg.Scorer, err = buildScorer(noConfig, writeTestFile(t, "score-profile.md", testScoreProfile)); err != nil {
		t.Fatal(err)
	}
	if scoreCfg.Relevance.Checker, scoreCfg.Relevance.Places, err = buildRelevanceChecker(noConfig, writeTestFile(t, "relevance-profile.md", testRelevanceProfile)); err != nil {
		t.Fatal(err)
	}

	err = runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake), scoreCfg, match.NotifyConfig{})
	if err != nil {
		t.Fatalf("runPoll: %v", err)
	}

	row := getStage(t, db, exampleCo, keptJob.SourceJobID)
	if row.State != "filtered_out" || row.Reason.String != "check: another profession" {
		t.Errorf("state %q, reason %q, want filtered_out and \"check: another profession\"", row.State, row.Reason.String)
	}
	if want := []string{"claude-haiku-5-5"}; !slices.Equal(api.modelsAsked(), want) {
		t.Errorf("models asked: %q, want %q only", api.modelsAsked(), want)
	}
}

func TestRunScoreDebug_PrintsTheRelevanceCheckFirst(t *testing.T) {
	api := startFakeClaudeAPI(t)
	api.checkVerdict = checkAnswerPlace
	db := newTestDB(t)
	jobID := addJobToDebug(t, db)
	var out bytes.Buffer

	err := runScoreDebug(context.Background(), db, "no-config.yaml", writeTestFile(t, "score-profile.md", testScoreProfile),
		writeTestFile(t, "relevance-profile.md", testRelevanceProfile), []int64{jobID}, &out)

	if err != nil {
		t.Fatalf("runScoreDebug: %v\noutput:\n%s", err, &out)
	}
	check, score := strings.Index(out.String(), "verdict:        no (place)"), strings.Index(out.String(), "overall:")
	if check < 0 || score < 0 || check > score {
		t.Errorf("want the verdict, then the score:\n%s", &out)
	}
}

// main must hand the checker to poll: without it every job would go to the
// scorer, and nothing but the bill would show it.
func TestBinary_PollChecksTheRelevance(t *testing.T) {
	workDir := t.TempDir()
	api := startFakeClaudeAPI(t)
	api.checkVerdict = checkAnswerPlace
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
		"-score-profile", writeTestFile(t, "score-profile.md", testScoreProfile),
		"-relevance-profile", writeTestFile(t, "relevance-profile.md", testRelevanceProfile), "poll", "-stages", "score")

	if want := []string{"claude-haiku-5-5"}; !slices.Equal(api.modelsAsked(), want) {
		t.Errorf("models asked: %q, want %q only", api.modelsAsked(), want)
	}
}

func TestBinary_PollWithoutRelevanceProfileStopsBeforeAnyFetch(t *testing.T) {
	workDir := t.TempDir() // has no profile/relevance-profile.md
	proxy := startCountingProxy(t)
	gogetjob := buildGogetjob(t, workDir, proxy.url)
	dbArgs := []string{"-db", workDir + "/test.db"}
	gogetjob.runWantExitZero(t, append(dbArgs, "migrate")...)
	gogetjob.runWantExitZero(t, append(dbArgs, "company", "add", "greenhouse", "example-co", "Example Co")...) // made up
	withKey := gogetjob
	withKey.env = append(slices.Clone(gogetjob.env), "ANTHROPIC_API_KEY=made-up-test-key", "ANTHROPIC_BASE_URL="+proxy.url)

	output, err := withKey.run(t, append(dbArgs, "-config", workDir+"/no-config.yaml", "-prefilter", workDir+"/no-prefilter.yaml",
		"-score-profile", writeTestFile(t, "score-profile.md", testScoreProfile), "poll")...)

	if err == nil || !strings.Contains(string(output), "relevance-profile.md") {
		t.Errorf("err = %v, want exit 1 and the missing file relevance-profile.md in the output:\n%s", err, output)
	}
	if requests := proxy.requests.Load(); requests != 0 {
		t.Errorf("poll sent %d requests, want none: it must stop before the first fetch", requests)
	}
}
