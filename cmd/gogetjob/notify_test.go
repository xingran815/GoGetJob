package main

// Tests for issue #59: `gogetjob notify -job N` (notify.go).
//
// Rules these tests check:
//
//   - -job N is required, N a job id above 0; no other argument.
//   - It prints the message Telegram would get (telegram.DescribeAlert),
//     built with notify.top_overall and notify.base_url, and the scores row
//     id, and changes no table. It sends no request, even with the Telegram
//     variables set (smoke_notify_test.go).
//   - A job without a scores row is an error.
//
// What the debug run prints in detail: internal/match/alert_sends_test.go.
// All data here is made up. No network.

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseNotifyFlags(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    int64
		wantErr bool
	}{
		{name: "-job 12", args: []string{"-job", "12"}, want: 12},

		// --- a mistake is an error, before the database is opened ---
		{name: "no -job", args: nil, wantErr: true},
		{name: "-job 0", args: []string{"-job", "0"}, wantErr: true},
		{name: "the id without -job", args: []string{"12"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseNotifyFlags(tt.args)
			if tt.wantErr {
				if err == nil {
					t.Errorf("parseNotifyFlags(%q) = %d, %v, want an error", tt.args, got, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("parseNotifyFlags(%q) = %d, %v, want %d, nil", tt.args, got, err, tt.want)
			}
		})
	}
}

func TestRunNotifyDebug_PrintsTheTextAndChangesNoTable(t *testing.T) {
	db := newTestDB(t)
	jobID := addJobToDebug(t, db)
	scoresID := addScoresRowToDebug(t, db, jobID)
	before := countAllRows(t, db)
	var out bytes.Buffer

	err := runNotifyDebug(context.Background(), db, "no-config.yaml", jobID, &out)

	if err != nil {
		t.Fatalf("runNotifyDebug: %v", err)
	}
	for _, want := range []string{"🟢 TOP FIT 8.5\n", "HPC Engineer", "Made-up summary.", "[ Open posting ] ", "(rings, ", fmt.Sprintf("scores row:     %d", scoresID)} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output lacks %q:\n%s", want, &out)
		}
	}
	if after := countAllRows(t, db); after != before {
		t.Errorf("row counts changed: before %s, after %s", before, after)
	}
}

// 8.5 is a top fit with the default limit, but not with this config.
func TestRunNotifyDebug_UsesTheConfig(t *testing.T) {
	db := newTestDB(t)
	jobID := addJobToDebug(t, db)
	addScoresRowToDebug(t, db, jobID)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := "notify:\n  top_overall: 9\n  base_url: http://gogetjob.example.test:8080\n" // made up
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer

	if err := runNotifyDebug(context.Background(), db, configPath, jobID, &out); err != nil {
		t.Fatalf("runNotifyDebug: %v", err)
	}

	for _, want := range []string{"8.5  HPC Engineer\n", "(silent, ", fmt.Sprintf("[ Details ] http://gogetjob.example.test:8080/jobs/%d\n", jobID)} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output lacks %q:\n%s", want, &out)
		}
	}
}

func TestRunNotifyDebug_JobWithoutScoresRowIsAnError(t *testing.T) {
	db := newTestDB(t)
	jobID := addJobToDebug(t, db)

	err := runNotifyDebug(context.Background(), db, "no-config.yaml", jobID, &bytes.Buffer{})

	if err == nil || !strings.Contains(err.Error(), "no scores row") {
		t.Errorf("err = %v, want one that says the job has no scores row", err)
	}
}

// addScoresRowToDebug adds one scores row (overall 8.5) for the job and
// returns its id.
func addScoresRowToDebug(t *testing.T, db *sql.DB, jobID int64) int64 {
	t.Helper()
	const categories = `{"tech_fit": {"score": 9}, "role_fit": {"score": 8}, "seniority_fit": {"score": 8}, "location_fit": {"score": 9}}`
	result, err := db.Exec(`
		INSERT INTO scores (job_id, overall, categories, reasoning, model, prompt_version, created_at, result_json)
		VALUES (?, 8.5, ?, 'Made-up summary.', 'test-model', 'score-test-00000000', '2026-12-02T00:00:00Z', '{}')`,
		jobID, categories)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	return id
}

// countAllRows returns "table=count" for every table, in name order.
func countAllRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	var counts []string
	for _, table := range tables {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		counts = append(counts, fmt.Sprintf("%s=%d", table, count))
	}
	return strings.Join(counts, " ")
}
