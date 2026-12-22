package main

// Tests for issues #58 and #64: `gogetjob score -job N[,N...]` (score.go).
//
// Rules these tests check:
//
//   - -job is required: one job id above 0, or a comma-separated list of
//     them (#64), in the typed order, an id typed twice twice; no other
//     argument. One bad entry is an error for the whole list: no call.
//   - Without ANTHROPIC_API_KEY the debug run is an error: it exists to
//     call the API.
//   - With the key, it sends the job to the fake API and prints the call;
//     the job's state is unchanged and one score_calls row has is_debug = 1.
//   - An unknown job id is an error.
//   - These tests switch the relevance check off; relevance_test.go has the
//     debug run with it.
//
// What the debug run prints and changes in detail:
// internal/match/score_calls_test.go. All data here is made up.

import (
	"bytes"
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

func TestParseScoreFlags(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    []int64
		wantErr bool
	}{
		{name: "-job 12", args: []string{"-job", "12"}, want: []int64{12}},
		{name: "-job=7", args: []string{"-job=7"}, want: []int64{7}},
		{name: "a list keeps its order", args: []string{"-job", "12,7,30"}, want: []int64{12, 7, 30}},
		{name: "spaces around an id do not count", args: []string{"-job", "12, 7"}, want: []int64{12, 7}},
		{name: "an id typed twice stays twice", args: []string{"-job", "12,12"}, want: []int64{12, 12}},

		// --- a mistake is an error, before the database is opened ---
		{name: "no -job", args: nil, wantErr: true},
		{name: "-job 0", args: []string{"-job", "0"}, wantErr: true},
		{name: "-job that is not a number", args: []string{"-job", "abc"}, wantErr: true},
		{name: "the id without -job", args: []string{"12"}, wantErr: true},
		{name: "an argument after the flag", args: []string{"-job", "12", "extra"}, wantErr: true},
		{name: "a space splits the list in two arguments", args: []string{"-job", "12,", "7"}, wantErr: true},
		{name: "a list with a word", args: []string{"-job", "12,abc"}, wantErr: true},
		{name: "a list with a 0", args: []string{"-job", "12,0"}, wantErr: true},
		{name: "a list with an empty entry", args: []string{"-job", "12,,7"}, wantErr: true},
		{name: "a comma at the end", args: []string{"-job", "12,"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseScoreFlags(tt.args)
			if tt.wantErr {
				if err == nil {
					t.Errorf("parseScoreFlags(%q) = %v, want an error", tt.args, got)
				}
				return
			}
			if err != nil || !slices.Equal(got, tt.want) {
				t.Errorf("parseScoreFlags(%q) = %v, %v, want %v, nil", tt.args, got, err, tt.want)
			}
		})
	}
}

func TestRunScoreDebug_WithoutAPIKeyIsAnError(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	db := newTestDB(t)

	err := runScoreDebug(context.Background(), db, noRelevanceCheck(t), writeTestFile(t, "score-profile.md", testScoreProfile), "no-relevance-profile.md", []int64{1}, &bytes.Buffer{})

	if err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Errorf("err = %v, want one that names ANTHROPIC_API_KEY", err)
	}
}

func TestRunScoreDebug_SendsTheJobAndRecordsOneDebugCall(t *testing.T) {
	startFakeClaudeAPI(t)
	db := newTestDB(t)
	jobID := addJobToDebug(t, db)
	profilePath := writeTestFile(t, "score-profile.md", testScoreProfile)
	var out bytes.Buffer

	err := runScoreDebug(context.Background(), db, noRelevanceCheck(t), profilePath, "no-relevance-profile.md", []int64{jobID}, &out)

	if err != nil {
		t.Fatalf("runScoreDebug: %v\noutput:\n%s", err, &out)
	}
	for _, want := range []string{"Title: HPC Engineer", "Build GPU clusters.", "overall:", "msg_made_up"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output lacks %q:\n%s", want, &out)
		}
	}
	var state string
	var debugCalls int
	if err := db.QueryRow(`SELECT state FROM applications WHERE job_id = ?`, jobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM score_calls WHERE job_id = ? AND is_debug = 1`, jobID).Scan(&debugCalls); err != nil {
		t.Fatal(err)
	}
	if state != "notified" || debugCalls != 1 {
		t.Errorf("state %q, debug calls %d, want notified (unchanged) and 1", state, debugCalls)
	}
}

func TestRunScoreDebug_UnknownJobIsAnError(t *testing.T) {
	startFakeClaudeAPI(t)
	db := newTestDB(t)

	err := runScoreDebug(context.Background(), db, noRelevanceCheck(t), writeTestFile(t, "score-profile.md", testScoreProfile), "no-relevance-profile.md", []int64{42}, &bytes.Buffer{})

	if err == nil || !strings.Contains(err.Error(), "job 42 not found") {
		t.Errorf("err = %v, want \"job 42 not found\"", err)
	}
}

// addJobToDebug inserts one job (testJobToScore's title and text) in state
// 'notified', where no stage would score it again, and returns jobs.id.
func addJobToDebug(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	companyID := addCompany(t, db, "exampleco")
	result, err := db.Exec(`
		INSERT INTO jobs (company_id, source_job_id, title, url, description, content_hash, first_seen_at, last_seen_at)
		VALUES (?, 'debug-1', ?, 'https://jobs.example.test/debug-1', ?, 'hash', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z')`,
		companyID, testJobToScore.Title, testJobToScore.Text)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := result.LastInsertId()
	if _, err := db.Exec(`INSERT INTO applications (job_id, state, state_changed_at) VALUES (?, 'notified', '2026-12-02T00:00:00Z')`, jobID); err != nil {
		t.Fatal(err)
	}
	return jobID
}
