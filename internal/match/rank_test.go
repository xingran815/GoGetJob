package match

// Tests for issue #40: the scoring stage takes the best matches first.
//
// Rules these tests check:
//   - rank = how many boost words a job's title and departments contain.
//     Whole words, any case, like the pre-filter's title list. The words of
//     a phrase must stand next to each other, in one title or one
//     department. A word found twice counts once.
//   - The stage loads the waiting jobs by rank (highest first), then newest
//     first. It ranks before the caps cut: they go to the best jobs, not to
//     the newest ones.
//   - The rank drops nothing: a rank-0 job is scored after the ranked ones.
//   - Without boost words: newest first, and one log line says why. It has
//     "match: score" and "boost" in it. With boost words there is no such
//     line.
//
// All words, titles and departments here are made up.

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/util"
)

// testBoostWords are the boost words of these tests. "GPU Engineer", the
// title of the other tests' jobs, matches none of them.
var testBoostWords = []string{"zorb", "quasar", "flux capacitor"}

// ---------------------------------------------------------------------------
// The rank of one job
// ---------------------------------------------------------------------------

func TestRank(t *testing.T) {
	tests := []struct {
		name        string
		title       string
		departments []string
		boost       []string // nil = testBoostWords
		want        int
	}{
		{name: "no boost word", title: "Office Engineer", departments: []string{"Widgets"}, want: 0},
		{name: "one word in the title", title: "Zorb Engineer", want: 1},
		{name: "two words in the title", title: "Zorb Engineer, Quasar", want: 2},
		{name: "a word in a department", title: "Engineer", departments: []string{"Widgets", "Quasar Systems"}, want: 1},
		{name: "title and department add up", title: "Zorb Engineer", departments: []string{"Quasar"}, want: 2},
		{name: "a word found twice counts once", title: "Zorb Engineer (Zorb)", departments: []string{"Zorb"}, want: 1},
		{name: "any case in the job", title: "ZORB Engineer", departments: []string{"QuAsAr"}, want: 2},
		{name: "any case in the list", title: "quasar engineer", boost: []string{"QUASAR"}, want: 1},

		{name: "whole words: not the start of a word", title: "Zorbing Engineer", departments: []string{"Quasars"}, want: 0},
		{name: "whole words: not the end of a word", title: "Megazorb Engineer", want: 0},
		{name: "punctuation separates words", title: "Engineer (Zorb/Quasar)", want: 2},

		{name: "a phrase", title: "Senior Flux Capacitor Engineer", want: 1},
		{name: "a phrase with its words apart", title: "Flux Engineer, Capacitor Team", want: 0},
		{name: "a phrase is not split over two departments", title: "Engineer", departments: []string{"Flux", "Capacitor"}, want: 0},
		{name: "a phrase is not split over title and department", title: "Engineer, Flux", departments: []string{"Capacitor"}, want: 0},

		{name: "no boost words", title: "Zorb Engineer", boost: []string{}, want: 0},
		{name: "an empty list entry matches nothing", title: "Engineer", boost: []string{"", " - "}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			boost := tt.boost
			if boost == nil {
				boost = testBoostWords
			}
			if got := rankJob(tt.title, tt.departments, boost); got != tt.want {
				t.Errorf("rankJob(%q, %q, %q) = %d, want %d", tt.title, tt.departments, boost, got, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The order of the scoring stage
// ---------------------------------------------------------------------------

// Titles of job number n, one per rank with testBoostWords. The number
// keeps each title apart; digits are not words.
func rank2Title(n int) string { return fmt.Sprintf("Zorb Quasar Engineer %d", n) }
func rank1Title(n int) string { return fmt.Sprintf("Zorb Engineer %d", n) }
func rank0Title(n int) string { return fmt.Sprintf("Office Engineer %d", n) }

// addRankJob inserts job number n like addScoreJob, with this title and
// these departments. A higher number is a newer job.
func addRankJob(t *testing.T, db *sql.DB, companyID int64, n int, title string, departments []string, j scoreJob) {
	t.Helper()
	id := addScoreJob(t, db, companyID, n, j)
	list, err := util.EncodeList(departments)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE jobs SET title = ?, departments = ? WHERE id = ?`, title, list, id); err != nil {
		t.Fatal(err)
	}
}

// runRankedStage runs the stage once with these boost words, at most
// maxCalls calls and one worker, so the calls come in the order of the load.
func runRankedStage(t *testing.T, db *sql.DB, scorer *fakeScorer, boostWords []string, maxCalls int, now time.Time) {
	t.Helper()
	cfg := ScoreConfig{
		Scorer:         fakeScorerAdapter{scorer},
		MaxPerRun:      maxCalls,
		MaxPerDay:      DefaultScoreMaxPerDay,
		RequestTimeout: 2 * time.Second,
		Workers:        1,
		Weights:        DefaultScoreWeights,
		BoostWords:     boostWords,
	}
	if err := RunScore(context.Background(), db, cfg, now); err != nil {
		t.Fatalf("scoring stage: %v", err)
	}
}

// wantTitlesCalled checks which jobs the scorer was called for, in order.
func wantTitlesCalled(t *testing.T, scorer *fakeScorer, want ...string) {
	t.Helper()
	if got := scorer.titlesCalled(); !slices.Equal(got, want) {
		t.Errorf("calls, in order:\n got  %q\n want %q", got, want)
	}
}

// boostLogLines returns the stage's log lines about the boost words.
func boostLogLines(logOutput fmt.Stringer) []string {
	var lines []string
	for line := range strings.SplitSeq(logOutput.String(), "\n") {
		if strings.Contains(line, "match: score") && strings.Contains(line, "boost") {
			lines = append(lines, line)
		}
	}
	return lines
}

// 30 jobs, odd ones ranked. More than 12 on purpose: up to 12, a sort that
// is not stable keeps the order by luck.
func TestScore_EqualRankNewestFirst(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	const count = 30
	for n := 1; n <= count; n++ {
		title := rank0Title(n)
		if n%2 == 1 {
			title = rank1Title(n)
		}
		addRankJob(t, db, company, n, title, nil, scoreJob{})
	}
	scorer := newFakeScorer()
	captureLog(t)

	runRankedStage(t, db, scorer, testBoostWords, count, scoreNow)

	var want []string
	for n := count - 1; n >= 1; n -= 2 { // 29, 27 … 1: the ranked ones, newest first
		want = append(want, rank1Title(n))
	}
	for n := count; n >= 2; n -= 2 { // 30, 28 … 2: the others, newest first
		want = append(want, rank0Title(n))
	}
	wantTitlesCalled(t, scorer, want...)
}

// One call per run: it goes to the old ranked job, not to the newest job.
// Once no ranked job waits, rank-0 jobs are scored, newest first.
func TestScore_CapGoesToTheBestJobs(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addRankJob(t, db, company, 1, rank1Title(1), nil, scoreJob{})
	for n := 2; n <= 5; n++ {
		addRankJob(t, db, company, n, rank0Title(n), nil, scoreJob{})
	}
	scorer := newFakeScorer()
	captureLog(t)

	for _, now := range []time.Time{scoreNow, scoreLaterRun, scoreThirdRun} {
		runRankedStage(t, db, scorer, testBoostWords, 1, now)
	}

	wantTitlesCalled(t, scorer, rank1Title(1), rank0Title(5), rank0Title(4))
}

// The stage reads jobs.departments. Departments it cannot read are missing
// data, as in the pre-filter: the job is ranked by its title and still
// scored.
func TestScore_DepartmentsCount(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addRankJob(t, db, company, 1, rank0Title(1), []string{"Quasar Systems"}, scoreJob{})
	addRankJob(t, db, company, 2, rank0Title(2), []string{"Widgets"}, scoreJob{})
	addRankJob(t, db, company, 3, rank1Title(3), nil, scoreJob{})
	addRankJob(t, db, company, 4, rank0Title(4), nil, scoreJob{})
	// Job 3: not a JSON list. Job 4: NULL, as for an ATS with no departments.
	if _, err := db.Exec(`UPDATE jobs SET departments = CASE id WHEN 3 THEN 'not a list' END WHERE id IN (3, 4)`); err != nil {
		t.Fatal(err)
	}
	scorer := newFakeScorer()
	captureLog(t)

	runRankedStage(t, db, scorer, testBoostWords, 25, scoreNow)

	wantTitlesCalled(t, scorer, rank1Title(3), rank0Title(1), rank0Title(4), rank0Title(2))
}

func TestScore_WithoutBoostWords(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addRankJob(t, db, company, 1, rank2Title(1), []string{"Quasar"}, scoreJob{})
	addRankJob(t, db, company, 2, rank0Title(2), nil, scoreJob{})
	addRankJob(t, db, company, 3, rank0Title(3), nil, scoreJob{})
	scorer := newFakeScorer()
	logOutput := captureLog(t)

	runRankedStage(t, db, scorer, nil, 25, scoreNow)

	wantTitlesCalled(t, scorer, rank0Title(3), rank0Title(2), rank2Title(1))
	if lines := boostLogLines(logOutput); len(lines) != 1 {
		t.Errorf("log lines with \"match: score\" and \"boost\" = %q, want one that says why the order is newest first\nlog:\n%s",
			lines, logOutput)
	}
}
