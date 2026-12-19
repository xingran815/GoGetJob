package main

// Tests for `gogetjob company deactivate` and `activate`, and for what
// `company list` and the hints say about a failing board (issue #25).
// Rules:
//
//   - Both commands name the company they switched; deactivate prints how
//     many jobs it delisted. A second time changes nothing and says so.
//   - An unknown id, or an id that is not a number, is an error.
//   - After deactivate, the detail, scoring and notify stages load none of
//     the company's jobs.
//   - Only a run with the fetch stage names the failing boards.
//
// What the switch does in the database is tested in
// internal/store/company_switch_test.go. All companies and jobs are made up.

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"gogetjob/internal/match"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// company runs `gogetjob company <args>` and returns what it printed.
func company(t *testing.T, db *sql.DB, args ...string) string {
	t.Helper()
	var printed bytes.Buffer
	if err := runCompany(context.Background(), db, nil, args, &printed); err != nil {
		t.Fatalf("company %s: %v", strings.Join(args, " "), err)
	}
	return printed.String()
}

func TestRunCompany_DeactivateAndActivateSayWhatTheyChanged(t *testing.T) {
	test := newStageTest(t, waitingJob{waitingKeptJob, stateKept}, waitingJob{waitingDetailedJob, stateDetailed})
	fetchesBefore := test.fake.fetches()

	steps := []struct{ command, want string }{
		{"deactivate", "deactivated company 1: exampleco (greenhouse/exampleco), jobs delisted: 2\n"},
		{"deactivate", "company 1: exampleco (greenhouse/exampleco) is already off, jobs delisted: 0\n"},
		{"activate", "activated company 1: exampleco (greenhouse/exampleco), the next poll reads its board\n"},
		{"activate", "company 1: exampleco (greenhouse/exampleco) is already on, nothing changed\n"},
	}
	for i, step := range steps {
		if printed := company(t, test.db, step.command, "1"); printed != step.want {
			t.Errorf("step %d: company %s 1 printed %q, want %q", i+1, step.command, printed, step.want)
		}
	}
	if requests := test.fake.fetches() - fetchesBefore; requests != 0 {
		t.Errorf("the board got %d requests, want 0", requests)
	}
}

func TestRunCompany_SwitchRefusesAWrongID(t *testing.T) {
	for _, command := range []string{"deactivate", "activate"} {
		tests := []struct {
			name    string
			args    []string
			wantErr string
		}{
			{"unknown id", []string{command, "99"}, command + " company 99: unknown company"},
			{"a slug instead of an id", []string{command, "exampleco"}, `"exampleco" is not a company id`},
			{"no id", []string{command}, "usage:"},
			{"two ids", []string{command, "1", "2"}, "usage:"},
		}
		for _, tt := range tests {
			t.Run(command+": "+tt.name, func(t *testing.T) {
				db := newTestDB(t)
				addCompany(t, db, "exampleco")
				var printed bytes.Buffer

				err := runCompany(context.Background(), db, nil, tt.args, &printed)

				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				if printed.Len() > 0 {
					t.Errorf("printed %q, want nothing", printed.String())
				}
			})
		}
	}
}

func TestRunCompany_ListShowsTheLastError(t *testing.T) {
	db := newTestDB(t)
	addCompany(t, db, "healthyco")
	failing := addCompany(t, db, "failingco")
	if _, err := db.Exec(`UPDATE companies SET last_error = 'status 404: board not found' WHERE id = ?`, failing); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSuffix(company(t, db, "list"), "\n"), "\n")

	if len(lines) != 3 {
		t.Fatalf("%d lines, want a header and 2 companies:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	for i, wantEnd := range []string{"LAST ERROR", "-", "status 404: board not found"} {
		if !strings.HasSuffix(lines[i], "  "+wantEnd) {
			t.Errorf("line %d = %q, want its last column to be %q", i+1, lines[i], wantEnd)
		}
	}
}

// Two companies with the same three jobs, one waiting for each stage. Only
// the company that is still on gets its jobs moved and its alerts sent.
func TestRunPoll_StagesLoadNoJobOfACompanyThatIsOff(t *testing.T) {
	waitingScoredJob := waitingNewJob
	jobs := []source.Job{waitingKeptJob, waitingDetailedJob, waitingScoredJob}
	test := newStageTest(t)
	stillOn := addCompany(t, test.db, "stillon")
	test.fake.setJobs("exampleco", jobs...)
	test.fake.setJobs("stillon", jobs...)
	if err := test.run(t, match.ScoreConfig{}, match.NotifyConfig{}, stageFetch); err != nil {
		t.Fatalf("runPoll -stages fetch: %v", err)
	}
	for i, state := range []string{stateKept, stateDetailed, stateScored} {
		if _, err := test.db.Exec(`
			UPDATE applications SET state = ?
			WHERE job_id IN (SELECT id FROM jobs WHERE source_job_id = ?)`,
			state, jobs[i].SourceJobID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := test.db.Exec(`
		INSERT INTO scores (job_id, overall, categories, reasoning, model, prompt_version)
		SELECT job_id, 9, '{}', 'made-up reason', 'test-model', 'score-test'
		FROM applications
		WHERE state = 'scored'`); err != nil {
		t.Fatal(err)
	}
	company(t, test.db, "deactivate", fmt.Sprint(test.companyID))
	scoreCfg := testScoreConfig()
	scoreCfg.MaxPerRun, scoreCfg.MaxPerDay = 10, 10
	sender := &recordingSender{}

	if err := test.run(t, scoreCfg, testNotifyConfig(sender), stageDetail, stageScore, stageNotify); err != nil {
		t.Fatalf("runPoll -stages detail,score,notify: %v", err)
	}

	test.wantState(t, waitingKeptJob, stateKept)
	test.wantState(t, waitingDetailedJob, stateDetailed)
	test.wantState(t, waitingScoredJob, stateScored)
	for _, job := range jobs {
		if row := getStage(t, test.db, stillOn, job.SourceJobID); row.State != stateNotified {
			t.Errorf("job %s of the company that is on: state = %q, want %q", job.SourceJobID, row.State, stateNotified)
		}
	}
	if len(sender.alerts) != 3 {
		t.Errorf("%d alerts sent, want 3", len(sender.alerts))
	}
	for _, alert := range sender.alerts {
		if alert.Company != "stillon" {
			t.Errorf("alert for a job of %s, want only stillon", alert.Company)
		}
	}
}

// No source reads the ATS "lever" in these tests, so its board fails. The
// log line does not fail the poll.
func TestRunPoll_OnlyARunWithFetchNamesTheFailingBoards(t *testing.T) {
	test := newStageTest(t)
	id, err := store.AddCompany(context.Background(), test.db, "Failing Co", "lever", "failingco")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := test.db.Exec(`UPDATE companies SET created_at = '2026-01-01T00:00:00Z' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	const wantLine = "board failing for "
	logged := captureLog(t)

	if err := test.run(t, match.ScoreConfig{}, match.NotifyConfig{}, stagePrefilter, stageDetail); err != nil {
		t.Fatalf("runPoll -stages prefilter,detail: %v", err)
	}
	if strings.Contains(logged.String(), wantLine) {
		t.Errorf("a run without fetch logged:\n%swant no line with %q", logged, wantLine)
	}

	if err := test.run(t, match.ScoreConfig{}, match.NotifyConfig{}, stageFetch); err != nil {
		t.Errorf("runPoll -stages fetch: err = %v, want nil: a failing board does not fail the poll", err)
	}
	if count := strings.Count(logged.String(), wantLine); count != 1 {
		t.Errorf("a run with fetch logged %d lines with %q, want 1:\n%s", count, wantLine, logged)
	}
}
