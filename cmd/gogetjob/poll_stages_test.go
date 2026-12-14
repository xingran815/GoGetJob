package main

// Tests for issue #57: `gogetjob poll -stages ...` runs only the chosen
// stages. Rules these tests check:
//
//   - parseStages: the chosen stages come back in pipeline order, whatever
//     order was typed. An unknown name or an empty list is an error that
//     lists the five names.
//   - runPoll with stages: a stage that is not chosen does not run. Without
//     fetch the board gets no request; each chosen stage finds its jobs
//     in the database.
//   - describeStages: the first log line names the stages that run and the
//     skipped ones.
//
// The binary's part (exit code 2, the first log line, no Workday Python
// check) is in smoke_stages_test.go. All companies and jobs are made up.

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/poller"
	"gogetjob/internal/source"
)

// ---------------------------------------------------------------------------
// parseStages
// ---------------------------------------------------------------------------

func TestParseStages_ReturnsTheStagesInPipelineOrder(t *testing.T) {
	tests := []struct {
		name string
		list string
		want []pollStage
	}{
		{"one stage", "score", []pollStage{stageScore}},
		{"typed order is ignored", "notify,score", []pollStage{stageScore, stageNotify}},
		{"stages that are not neighbours", "fetch,score", []pollStage{stageFetch, stageScore}},
		{"spaces around names are ignored", " detail , score ", []pollStage{stageDetail, stageScore}},
		{"a name twice counts once", "score,score", []pollStage{stageScore}},
		{"all five", "fetch,prefilter,detail,score,notify", allStages},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseStages(tc.list)
			if err != nil {
				t.Fatalf("parseStages(%q): %v", tc.list, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("parseStages(%q) = %q, want %q", tc.list, got, tc.want)
			}
		})
	}
}

func TestParseStages_UnknownNameOrEmptyListIsAnErrorThatListsTheNames(t *testing.T) {
	for _, list := range []string{"", " ", "scoring", "score,", "score,fetsh"} {
		t.Run(list, func(t *testing.T) {
			_, err := parseStages(list)
			if err == nil {
				t.Fatalf("parseStages(%q): err = nil, want an error", list)
			}
			if !strings.Contains(err.Error(), "fetch,prefilter,detail,score,notify") {
				t.Errorf("err = %q, want it to list the five names", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// What a stage needs: board clients, word lists
// ---------------------------------------------------------------------------

// A stage that sends requests without clients would quietly mark every
// kept job 'detailed' with no description; so each stage is a row here.
func TestNeedsSources_FetchAndDetailSendRequests(t *testing.T) {
	want := map[pollStage]bool{stageFetch: true, stagePrefilter: false, stageDetail: true, stageScore: false, stageNotify: false}
	for _, stage := range allStages {
		if got := needsSources([]pollStage{stage}); got != want[stage] {
			t.Errorf("needsSources(%s) = %v, want %v", stage, got, want[stage])
		}
	}
}

func TestNeedsWordLists_PrefilterDetailAndScoreReadThem(t *testing.T) {
	want := map[pollStage]bool{stageFetch: false, stagePrefilter: true, stageDetail: true, stageScore: true, stageNotify: false}
	for _, stage := range allStages {
		if got := needsWordLists([]pollStage{stage}); got != want[stage] {
			t.Errorf("needsWordLists(%s) = %v, want %v", stage, got, want[stage])
		}
	}
}

// ---------------------------------------------------------------------------
// describeStages: the first log line
// ---------------------------------------------------------------------------

func TestDescribeStages_NamesTheStagesThatRunAndTheSkippedOnes(t *testing.T) {
	tests := []struct {
		stages []pollStage
		want   string
	}{
		{[]pollStage{stageDetail, stageScore, stageNotify}, "poll: stages=detail,score,notify skipped=fetch,prefilter"},
		{allStages, "poll: stages=fetch,prefilter,detail,score,notify skipped=none"},
	}
	for _, tc := range tests {
		if got := describeStages(tc.stages); got != tc.want {
			t.Errorf("describeStages(%q) = %q, want %q", tc.stages, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// runPoll with chosen stages
// ---------------------------------------------------------------------------

// Three more jobs for the stage tests, all kept by the word lists.
var (
	waitingNewJob = source.Job{ // made up
		SourceJobID: "11", Title: "GPU Cluster Engineer", Location: "Remote",
		URL: "https://example.com/jobs/11", Description: "Run GPU clusters.",
	}
	waitingKeptJob = source.Job{ // made up
		SourceJobID: "12", Title: "InfiniBand Engineer", Location: "Remote",
		URL: "https://example.com/jobs/12", Description: "Build fabrics.",
	}
	waitingDetailedJob = source.Job{ // made up
		SourceJobID: "13", Title: "HPC Platform Engineer", Location: "Remote",
		URL: "https://example.com/jobs/13", Description: "Build schedulers.",
	}
)

// stageTest is one database with jobs that wait in chosen states, as if
// earlier polls had left them there.
type stageTest struct {
	db        *sql.DB
	fake      *fakeSource
	companyID int64
	wordLists string // path of the word list file
}

// waitingJob is a job and the state it waits in.
type waitingJob struct {
	job   source.Job
	state string // e.g. stateKept
}

// newStageTest saves the jobs with a fetch-only run, then moves each one
// to the state it waits in.
func newStageTest(t *testing.T, waiting ...waitingJob) stageTest {
	t.Helper()
	test := stageTest{db: newTestDB(t), fake: newFakeSource(), wordLists: writeWordLists(t, wordLists)}
	test.companyID = addCompany(t, test.db, "exampleco")
	var jobs []source.Job
	for _, w := range waiting {
		jobs = append(jobs, w.job)
	}
	test.fake.setJobs("exampleco", jobs...)
	captureLog(t)
	if err := test.run(t, match.ScoreConfig{}, match.NotifyConfig{}, stageFetch); err != nil {
		t.Fatalf("runPoll -stages fetch: %v", err)
	}
	for _, w := range waiting {
		_, err := test.db.Exec(`
			UPDATE applications SET state = ?
			WHERE job_id = (SELECT id FROM jobs WHERE source_job_id = ?)`,
			w.state, w.job.SourceJobID)
		if err != nil {
			t.Fatal(err)
		}
	}
	return test
}

// run is one runPoll with stages, on the fake board of this test.
func (test stageTest) run(t *testing.T, scoreCfg match.ScoreConfig, notifyCfg match.NotifyConfig, stages ...pollStage) error {
	t.Helper()
	return runPoll(context.Background(), test.db, newTestPoller(test.db, test.fake), test.wordLists,
		testDetailConfig(test.fake), scoreCfg, notifyCfg, stages...)
}

// wantState fails the test unless job is in state.
func (test stageTest) wantState(t *testing.T, job source.Job, want string) {
	t.Helper()
	if row := getStage(t, test.db, test.companyID, job.SourceJobID); row.State != want {
		t.Errorf("job %s: state = %q, want %q", job.SourceJobID, row.State, want)
	}
}

func TestRunPoll_ScoreAloneSendsNoRequestAndScoresOnlyDetailedJobs(t *testing.T) {
	test := newStageTest(t,
		waitingJob{waitingNewJob, stateNew},
		waitingJob{waitingKeptJob, stateKept},
		waitingJob{waitingDetailedJob, stateDetailed},
	)
	fetchesBefore := test.fake.fetches()

	if err := test.run(t, testScoreConfig(), match.NotifyConfig{}, stageScore); err != nil {
		t.Fatalf("runPoll -stages score: %v", err)
	}

	if requests := test.fake.fetches() - fetchesBefore; requests != 0 {
		t.Errorf("the board got %d requests, want 0: fetch is not chosen", requests)
	}
	test.wantState(t, waitingNewJob, stateNew)
	test.wantState(t, waitingKeptJob, stateKept)
	test.wantState(t, waitingDetailedJob, stateScored)
}

func TestRunPoll_DetailScoreNotifyTakesAKeptJobToNotifiedWithoutAListRequest(t *testing.T) {
	test := newStageTest(t, waitingJob{waitingKeptJob, stateKept})
	fetchesBefore := test.fake.fetches()
	sender := &recordingSender{}

	err := test.run(t, testScoreConfig(), testNotifyConfig(sender), stageDetail, stageScore, stageNotify)
	if err != nil {
		t.Fatalf("runPoll -stages detail,score,notify: %v", err)
	}

	if requests := test.fake.fetches() - fetchesBefore; requests != 0 {
		t.Errorf("the board got %d list requests, want 0: fetch is not chosen", requests)
	}
	test.wantState(t, waitingKeptJob, stateNotified)
	if len(sender.alerts) != 1 {
		t.Errorf("%d alerts sent, want 1", len(sender.alerts))
	}
}

// The job is scored and alerted in one run only if score runs before notify.
func TestRunPoll_TypedOrderIsIgnoredScoreRunsBeforeNotify(t *testing.T) {
	test := newStageTest(t, waitingJob{waitingDetailedJob, stateDetailed})
	stages, err := parseStages("notify,score")
	if err != nil {
		t.Fatal(err)
	}

	if err := test.run(t, testScoreConfig(), testNotifyConfig(&recordingSender{}), stages...); err != nil {
		t.Fatalf("runPoll -stages notify,score: %v", err)
	}

	test.wantState(t, waitingDetailedJob, stateNotified)
}

// runPoll loads the word lists only for prefilter, detail and score, so a
// broken file does not stop fetch and notify here. (In the binary, fetch
// still reads location.keep for the Workday client: initPollSources.)
func TestRunPoll_FetchAndNotifyDoNotLoadTheWordLists(t *testing.T) {
	test := newStageTest(t, waitingJob{waitingNewJob, stateNew})
	test.wordLists = writeWordLists(t, "title_dropp: [recruiter]\n") // an unknown key: loading it is an error

	if err := test.run(t, match.ScoreConfig{}, match.NotifyConfig{}, stageFetch, stageNotify); err != nil {
		t.Errorf("runPoll -stages fetch,notify: err = %v, want nil: the word lists must not be loaded", err)
	}
	test.wantState(t, waitingNewJob, stateNew)
}

// detail alone still loads the word lists: an employment type that only
// the detail brings drops the job, as in a full run
// (TestRunPoll_DetailStageDropsWithTheWordLists).
func TestRunPoll_DetailAloneStillDropsWithTheWordLists(t *testing.T) {
	internJob := source.Job{SourceJobID: "3", Title: "HPC Engineer", Location: "Remote", URL: "https://example.com/jobs/3"} // made up
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := &fakeDetailSource{
		fakeSource:    newFakeSource(),
		detailByJobID: map[string]source.Detail{internJob.SourceJobID: {Description: "Learn GPU clusters.", EmploymentType: "Intern"}},
	}
	fake.setJobs("exampleco", internJob)
	sources := map[string]source.Source{fakeATS: fake}
	detailCfg := testDetailConfig(fake.fakeSource)
	detailCfg.Sources = sources
	path := writeWordLists(t, wordLists+"employment_type_drop: [intern]\n")
	captureLog(t)
	poll := func(stages ...pollStage) {
		t.Helper()
		companyPoller := poller.New(db, sources, poller.Config{WorkersPerATS: 2, FetchTimeout: time.Second})
		if err := runPoll(context.Background(), db, companyPoller, path, detailCfg, match.ScoreConfig{}, match.NotifyConfig{}, stages...); err != nil {
			t.Fatalf("runPoll -stages %s: %v", joinStages(stages), err)
		}
	}
	poll(stageFetch, stagePrefilter) // the list has no employment type: kept

	poll(stageDetail)

	row := getStage(t, db, exampleCo, internJob.SourceJobID)
	if want := "employment_type: intern"; row.State != stateFilteredOut || row.Reason.String != want {
		t.Errorf("state, reason = %q, %q; want %q, %q", row.State, row.Reason.String, stateFilteredOut, want)
	}
}
