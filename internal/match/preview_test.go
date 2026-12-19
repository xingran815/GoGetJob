package match

// Rules of the previews for the page /profile (issue #76):
//
//	a preview says what the next run then does: each test runs the stage too
//	jobs he applied to, likes or had an alert about come first
//	a preview writes nothing
//
// All data here is made up.

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/store"
)

func idsOf(jobs []PreviewedJob) []int64 {
	var ids []int64
	for _, job := range jobs {
		ids = append(ids, job.ID)
	}
	return ids
}

// withTitleDrop is the test lists of TestDecide with one more title word.
func withTitleDrop(word string) testWords {
	lists := words
	lists.TitleDrop = append(slices.Clone(words.TitleDrop), word)
	return lists
}

func mustPreviewWordLists(t *testing.T, db *sql.DB, oldLists, newLists testWords) WordListsPreview {
	t.Helper()
	preview, err := PreviewWordLists(t.Context(), db, toConfig(oldLists), toConfig(newLists))
	if err != nil {
		t.Fatal(err)
	}
	return preview
}

func TestPreviewWordLists_NamesTheJobsTheFilterThenDrops(t *testing.T) {
	db := newTestDB(t)
	company := addCompany(t, db)
	place := str("Amsterdam, Netherlands")
	zorb := addJob(t, db, company, 1, testJob{title: "Zorb Engineer", location: place, state: "new"})
	addJob(t, db, company, 2, testJob{title: "Zorbing Engineer", location: place, state: "new"}) // another word
	recruiter := addJob(t, db, company, 3, testJob{title: "Zorb Recruiter", location: place, state: "new"})
	addJob(t, db, company, 4, testJob{title: "GPU Engineer", location: place, departments: str(`["Zorb"]`), state: "new"})
	delisted := addJob(t, db, company, 5, testJob{title: "ZORB lead", state: "new"})
	if _, err := db.Exec(`UPDATE jobs SET delisted_at = '2026-12-01T00:00:00Z' WHERE id = ?`, delisted); err != nil {
		t.Fatal(err)
	}

	newLists := withTitleDrop("zorb")
	preview := mustPreviewWordLists(t, db, words, newLists)
	if err := callStage(t.Context(), db, newLists, notifyNow); err != nil {
		t.Fatal(err)
	}

	if got, want := idsOf(preview.Dropped), []int64{delisted, zorb}; !slices.Equal(got, want) {
		t.Errorf("Dropped = %v, want %v", got, want)
	}
	if preview.DroppedByOld != 1 || preview.NewJobs != 5 || len(preview.Kept) != 0 {
		t.Errorf("DroppedByOld = %d, NewJobs = %d, Kept = %v; want 1 (the recruiter), 5, none",
			preview.DroppedByOld, preview.NewJobs, idsOf(preview.Kept))
	}
	for _, job := range preview.Dropped {
		if row := getStage(t, db, job.ID); row.State != "filtered_out" || row.Reason.String != job.Reason {
			t.Errorf("job %d is %s (%s) after the run, want filtered_out (%s)", job.ID, row.State, row.Reason.String, job.Reason)
		}
	}
	var dropped int
	if err := db.QueryRow(`SELECT COUNT(*) FROM applications WHERE state = 'filtered_out'`).Scan(&dropped); err != nil {
		t.Fatal(err)
	}
	if dropped != len(preview.Dropped)+preview.DroppedByOld {
		t.Errorf("the run dropped %d jobs, the preview says %d and %d (job %d)", dropped, len(preview.Dropped), preview.DroppedByOld, recruiter)
	}
}

// Every kind of word counts, not only those for the title.
func TestPreviewWordLists_JudgesAsTheFilterDoes(t *testing.T) {
	job := testJob{title: "GPU Engineer", location: str("Zorbia"), departments: str(`["Zorb Team"]`), employmentType: str("Zorb Contract"), state: "new"}
	tests := []struct {
		name       string
		change     func(lists *testWords)
		wantReason string
	}{
		{"department", func(lists *testWords) { lists.DepartmentDrop = []string{"zorb team"} }, "department: "},
		{"location", func(lists *testWords) { lists.Location.Drop = []string{"zorbia"} }, "location: "},
		{"employment type", func(lists *testWords) { lists.EmploymentTypeDrop = []string{"Zorb Contract"} }, "employment_type: "},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := newTestDB(t)
			jobID := addJob(t, db, addCompany(t, db), 1, job)
			newLists := words
			test.change(&newLists)

			preview := mustPreviewWordLists(t, db, words, newLists)
			if err := callStage(t.Context(), db, newLists, notifyNow); err != nil {
				t.Fatal(err)
			}

			if len(preview.Dropped) != 1 || !strings.HasPrefix(preview.Dropped[0].Reason, test.wantReason) {
				t.Fatalf("Dropped = %+v, want the job with %q", preview.Dropped, test.wantReason)
			}
			if row := getStage(t, db, jobID); row.State != "filtered_out" || row.Reason.String != preview.Dropped[0].Reason {
				t.Errorf("after the run: %s (%s), want filtered_out (%s)", row.State, row.Reason.String, preview.Dropped[0].Reason)
			}
		})
	}
}

func TestPreviewWordLists_JobsThatMatterComeFirst(t *testing.T) {
	db := newTestDB(t)
	company := addCompany(t, db)
	add := func(n int, state string) int64 {
		return addJob(t, db, company, n, testJob{title: "Zorb Engineer", state: state})
	}
	applied, liked, alerted := add(1, "notified"), add(2, "scored"), add(3, "notified")
	disliked, kept, detailed := add(4, "scored"), add(5, "kept"), add(6, "detailed")
	delistedWaiting, delistedAlerted := add(7, "kept"), add(8, "notified")
	add(9, "filtered_out") // dropped already: nothing new
	setProgress(t, db, applied, store.ProgressApplied)
	for _, answer := range []store.Feedback{
		{JobID: liked, Verdict: store.VerdictDislike}, {JobID: liked, Verdict: store.VerdictLike}, // the newest counts
		{JobID: disliked, Verdict: store.VerdictLike}, {JobID: disliked, Verdict: store.VerdictDislike},
	} {
		if err := store.SaveFeedback(t.Context(), db, answer, notifyNow); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE jobs SET delisted_at = '2026-12-01T00:00:00Z' WHERE id IN (?, ?)`, delistedWaiting, delistedAlerted); err != nil {
		t.Fatal(err)
	}

	preview := mustPreviewWordLists(t, db, words, withTitleDrop("zorb"))

	want := []int64{applied, liked, delistedAlerted, alerted, detailed, kept, disliked}
	if got := idsOf(preview.Dropped); !slices.Equal(got, want) {
		t.Fatalf("Dropped = %v, want %v", got, want)
	}
	if !preview.Dropped[0].HasProgress() || !preview.Dropped[1].IsLiked || !preview.Dropped[2].IsDelisted || preview.Dropped[4].Matters() {
		t.Errorf("wrong marks: %+v", preview.Dropped)
	}
}

func TestPreviewWordLists_DroppedJobsTheNewListsKeep(t *testing.T) {
	db := newTestDB(t)
	company := addCompany(t, db)
	zorb := addJob(t, db, company, 1, testJob{title: "Zorb Engineer", state: "filtered_out"})
	addJob(t, db, company, 2, testJob{title: "Zorb Recruiter", state: "filtered_out"}) // another word drops it still
	delisted := addJob(t, db, company, 3, testJob{title: "Zorb Engineer", state: "filtered_out"})
	addJob(t, db, company, 4, testJob{title: "GPU Engineer", state: "filtered_out"}) // both lists keep it
	if _, err := db.Exec(`UPDATE jobs SET delisted_at = '2026-12-01T00:00:00Z' WHERE id = ?`, delisted); err != nil {
		t.Fatal(err)
	}

	preview := mustPreviewWordLists(t, db, withTitleDrop("zorb"), words)

	if got := idsOf(preview.Kept); !slices.Equal(got, []int64{zorb}) || len(preview.Dropped) != 0 {
		t.Fatalf("Kept = %v, Dropped = %v; want only job %d kept", got, idsOf(preview.Dropped), zorb)
	}
	if got := preview.Kept[0].Reason; got != "title: zorb" {
		t.Errorf("Reason = %q, want the word that dropped it", got)
	}
}

// The preview and then the run, for several lines and caps, on jobs of every
// kind that the notify stage treats in a special way.
func TestPreviewAlertLine_MatchesTheNextRun(t *testing.T) {
	tests := []struct {
		minOverall             float64
		maxPerRun              int
		wantReady, wantNextRun int
	}{
		{minOverall: 8, maxPerRun: 10, wantReady: 1, wantNextRun: 1},
		{minOverall: 6, maxPerRun: 10, wantReady: 3, wantNextRun: 3},
		{minOverall: 5, maxPerRun: 10, wantReady: 4, wantNextRun: 4},
		{minOverall: 5, maxPerRun: 2, wantReady: 4, wantNextRun: 2},
		{minOverall: 5, maxPerRun: 0, wantReady: 4, wantNextRun: 0},
		{minOverall: 10, maxPerRun: 10, wantReady: 0, wantNextRun: 0},
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("min_overall %g, max_per_run %d", test.minOverall, test.maxPerRun), func(t *testing.T) {
			db := newTestDB(t)
			company := addScoreCompany(t, db)
			addPosting(t, db, company, 1, testPosting{title: "Engineer A", overall: 8.5})
			addPosting(t, db, company, 2, testPosting{title: "Engineer A", location: "Oslo", overall: 7}) // the same job
			addPosting(t, db, company, 3, testPosting{title: "Engineer B", overall: 5.9999999999999991})  // a rounded 6
			addPosting(t, db, company, 4, testPosting{title: "Engineer C", overall: 6.5})
			addPosting(t, db, company, 5, testPosting{title: "Engineer D", overall: 5.5})
			addPosting(t, db, company, 6, testPosting{title: "Engineer E", overall: 9, attempts: 3}) // stuck
			addScoredJob(t, db, company, 7, notifyJob{overall: 9, delisted: true})
			setProgress(t, db, addPosting(t, db, company, 8, testPosting{title: "Engineer F", overall: 9}), store.ProgressApplied)
			addPosting(t, db, company, 9, testPosting{title: "Engineer G", overall: 9}) // alerted in another city
			addPosting(t, db, company, 10, testPosting{title: "Engineer G", overall: 9})
			if _, err := db.Exec(`UPDATE applications SET state = 'notified', state_changed_at = '2026-12-12T00:00:00Z' WHERE job_id = 10`); err != nil {
				t.Fatal(err)
			}

			preview, err := PreviewAlertLine(t.Context(), db, NotifyConfig{MinOverall: test.minOverall, TopOverall: 8, MaxPerRun: test.maxPerRun}, notifyNow)
			if err != nil {
				t.Fatal(err)
			}
			wantStateAndReason(t, db, 9, "scored", "") // the preview joins nothing

			sender := newFakeSender()
			runNotifyStage(t, db, sender, testNotifyConfig{MinOverall: test.minOverall, TopOverall: 8, MaxPerRun: test.maxPerRun}, notifyNow)
			if preview.NextRunSends != sender.callCount() {
				t.Errorf("preview says %d sends, the run made %d", preview.NextRunSends, sender.callCount())
			}
			if preview.ReadyJobs != test.wantReady || preview.NextRunSends != test.wantNextRun {
				t.Errorf("ReadyJobs = %d, NextRunSends = %d; want %d, %d", preview.ReadyJobs, preview.NextRunSends, test.wantReady, test.wantNextRun)
			}
		})
	}
}

func TestPreviewAlertLine_LastSevenDays(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	daysAgo := func(days int) string { return notifyNow.AddDate(0, 0, -days).Format(time.RFC3339) }
	add := func(n int, title string, overall float64, state, reason string, days int) {
		id := addPosting(t, db, company, n, testPosting{title: title, overall: overall})
		for _, update := range []string{
			`UPDATE scores SET created_at = ? WHERE job_id = ?`,
			`UPDATE applications SET state_changed_at = ? WHERE job_id = ?`,
		} {
			if _, err := db.Exec(update, daysAgo(days), id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(`UPDATE applications SET state = ?, reason = NULLIF(?, '') WHERE job_id = ?`, state, reason, id); err != nil {
			t.Fatal(err)
		}
	}
	add(1, "Engineer A", 9, "notified", "", 2)
	add(2, "Engineer A", 8.5, "notified", "same job as 1", 2) // had no message of its own
	add(3, "Engineer B", 6.5, "notified", "", 7)
	add(12, "Engineer I", 9, "notified", "same job as 99", 2) // joined an alert that is not here
	add(4, "Engineer C", 9, "notified", "", 8)                // too long ago
	add(5, "Engineer D", 5.5, "scored", "", 3)                // below the old line
	add(6, "Engineer D", 5.2, "scored", "", 3)                // the same job in another city
	add(7, "Engineer E", 5.5, "scored", "", 9)                // too long ago
	add(8, "Engineer C", 5.5, "scored", "", 1)                // a new city of a job alerted before
	// The notify stage leaves these alone, so no line gives them an alert.
	add(9, "Engineer F", 9, "scored", "", 2)
	setProgress(t, db, 9, store.ProgressApplied)
	add(10, "Engineer G", 9, "scored", "", 2)
	add(11, "Engineer H", 9, "scored", "", 2)
	if _, err := db.Exec(`UPDATE applications SET attempts = 3 WHERE job_id = 10`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE jobs SET delisted_at = '2026-12-12T00:00:00Z' WHERE id = 11`); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		minOverall, topOverall float64
		want, wantTop          int
	}{{6, 8, 2, 1}, {7, 9.5, 1, 0}, {5, 6, 3, 2}} {
		preview, err := PreviewAlertLine(t.Context(), db, NotifyConfig{MinOverall: test.minOverall, TopOverall: test.topOverall, MaxPerRun: 10}, notifyNow)
		if err != nil {
			t.Fatal(err)
		}
		if preview.AlertsLastDays != test.want || preview.TopFitsLastDays != test.wantTop {
			t.Errorf("line %g, top %g: %d alerts, %d top fits; want %d, %d",
				test.minOverall, test.topOverall, preview.AlertsLastDays, preview.TopFitsLastDays, test.want, test.wantTop)
		}
	}
}

// addScoreCall records one call with these token counts.
func addScoreCall(t *testing.T, db *sql.DB, model string, input, cacheWrite, cacheRead, output int, isDebug bool) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), `
		INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model, effort, max_tokens,
		                         input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, duration_ms, is_debug)
		VALUES (1, '2026-12-12T00:00:00Z', 'v', 'm', ?, 'low', 1, ?, ?, ?, ?, 1, ?)`,
		model, input, cacheWrite, cacheRead, output, isDebug); err != nil {
		t.Fatal(err)
	}
}

func TestEstimateRescoreCost(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoredJob(t, db, company, 1, notifyJob{state: "notified"})
	addScoredJob(t, db, company, 2, notifyJob{state: "notified"})
	addScoredJob(t, db, company, 3, notifyJob{state: "notified", delisted: true})
	addScoredJob(t, db, company, 4, notifyJob{}) // no alert yet
	joined := addScoredJob(t, db, company, 5, notifyJob{state: "notified"})
	if _, err := db.Exec(`UPDATE applications SET reason = 'same job as 1' WHERE job_id = ?`, joined); err != nil {
		t.Fatal(err)
	}
	wantCost := func(what string, want RescoreCost) {
		t.Helper()
		got, err := EstimateRescoreCost(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(got.PerJob-want.PerJob) > 1e-9 || math.Abs(got.Total()-want.Total()) > 1e-9 ||
			got.Jobs != want.Jobs || got.Model != want.Model || got.IsKnown != want.IsKnown {
			t.Errorf("%s: %+v, want %+v", what, got, want)
		}
	}

	wantCost("no call recorded", RescoreCost{Jobs: 2})

	addScoreCall(t, db, "claude-opus-5-5", 9000, 0, 0, 9000, false) // another model, before
	addScoreCall(t, db, "claude-sonnet-5-5", 2000, 4000, 0, 1000, false)
	addScoreCall(t, db, "claude-sonnet-5-5", 4000, 0, 4000, 3000, false)
	addScoreCall(t, db, "claude-sonnet-5-5", 0, 0, 0, 0, false)      // no answer came
	addScoreCall(t, db, "claude-opus-5-5", 9000, 0, 0, 9000, true)   // a debug run
	perJob := (3000*2 + 2000*2.50 + 2000*0.10 + 2000*10) / 1_000_000 // the averages times the prices
	wantCost("two calls", RescoreCost{Jobs: 2, PerJob: perJob, Model: "claude-sonnet-5-5", IsKnown: true})

	addScoreCall(t, db, "claude-opus-5-5", 11000, 1000, 2000, 1000, false) // now the last model
	perJob = (10000*4 + 500*5 + 1000*0.20 + 5000*20) / 1_000_000           // with the first call
	wantCost("the other model", RescoreCost{Jobs: 2, PerJob: perJob, Model: "claude-opus-5-5", IsKnown: true})

	addScoreCall(t, db, "made-up-model", 1, 1, 1, 1, false)
	wantCost("unknown price", RescoreCost{Jobs: 2, Model: "made-up-model"})
}
