package match

// Tests for issue #68: one alert per job posted in several cities.
//
// The words of these tests: a posting is one row of jobs; a job is all
// postings of one company with the same title and nearly the same text; a
// group is the postings of one job that are ready for an alert in this run.
// Rules they check:
//
//   - One group is one send, built from the posting with the highest
//     overall, with the places of all. It counts once for notify.max_per_run.
//   - Titles that differ only in case, punctuation or spaces are the same.
//     Punctuation separates words like a space, else "I/II" would be "III".
//     "+" and "#" are no punctuation: C++, C# and C are three languages.
//   - The same title with another text is another job: a CPU expert and a
//     GPU expert can both be "Solutions Architect". 80 % of the text must be
//     the same (minSameText); a paragraph about the city may differ.
//   - The send worked → every posting of the group is 'notified'. All but the
//     sent one get the reason "same job as <id of the sent one>".
//   - The send failed → every posting stays 'scored', attempts + 1 for the
//     sent one only.
//   - A posting of a job alerted in the last 30 days gets no send: 'notified'
//     with the same kind of reason, and a log line. Only a message counts: a
//     posting without one does not make the 30 days longer.
//   - alert_sends has one row per message.
//   - The summary line ends with joined=N: the postings saved with a reason.
//
// The rules of one posting alone are in notify_test.go. All data is made up.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// testPosting is one posting to insert, ready for an alert when its overall
// is at or above testMinOverall.
type testPosting struct {
	title    string
	location string // "" = NULL
	overall  float64
	attempts int
	text     string // jobs.description; "" = the one of addScoredJob, the same for all
}

// addPosting inserts posting number n and returns its jobs.id, which is n.
func addPosting(t *testing.T, db *sql.DB, companyID int64, n int, posting testPosting) int64 {
	t.Helper()
	id := addScoredJob(t, db, companyID, n, notifyJob{overall: posting.overall, attempts: posting.attempts})
	if _, err := db.Exec(`UPDATE jobs SET title = ?, location = NULLIF(?, ''), description = COALESCE(NULLIF(?, ''), description) WHERE id = ?`,
		posting.title, posting.location, posting.text, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// wantStateAndReason checks applications.state and reason of one posting;
// reason "" = NULL.
func wantStateAndReason(t *testing.T, db *sql.DB, jobID int64, wantState, wantReason string) {
	t.Helper()
	var state string
	var reason sql.NullString
	if err := db.QueryRow(`SELECT state, reason FROM applications WHERE job_id = ?`, jobID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if want := (sql.NullString{String: wantReason, Valid: wantReason != ""}); state != wantState || reason != want {
		t.Errorf("posting %d: state %q, reason %+v; want %q, %+v", jobID, state, reason, wantState, want)
	}
}

// ---------------------------------------------------------------------------
// 1. One group is one message
// ---------------------------------------------------------------------------

func TestNotifyGroup_FourCitiesGiveOneAlert(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	const title = "GPU Engineer"
	addPosting(t, db, company, 1, testPosting{title: title, location: "Oslo, Norway", overall: 7})
	addPosting(t, db, company, 2, testPosting{title: title, location: "Exampleby, Norway", overall: 8.6})
	addPosting(t, db, company, 3, testPosting{title: title, location: "Testville, Sweden", overall: 6.5, attempts: 1})
	addPosting(t, db, company, 4, testPosting{title: title, location: "Sampleton, Finland", overall: 7.5})
	sender := newFakeSender()
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	t.Run("one send, for the posting with the highest overall", func(t *testing.T) {
		wantSendsInOrder(t, sender, 2)
		alert, _ := sender.alertFor(2)
		if alert.Overall != 8.6 || !alert.IsTopFit || alert.Summary != summaryOf(2) || alert.PostingURL != urlOf(2) || alert.JobPageURL != testBaseURL+"/jobs/2" {
			t.Errorf("alert = %+v, want score, summary and links of posting 2", alert)
		}
	})
	t.Run("the alert has the four places, the best posting's first", func(t *testing.T) {
		alert, _ := sender.alertFor(2)
		if want := []string{"Sampleton, Finland", "Oslo, Norway", "Testville, Sweden"}; alert.Location != "Exampleby, Norway" || !slices.Equal(alert.OtherLocations, want) {
			t.Errorf("places %q and %q, want %q and %q", alert.Location, alert.OtherLocations, "Exampleby, Norway", want)
		}
	})
	t.Run("all four are notified, three with a reason", func(t *testing.T) {
		wantStateAndReason(t, db, 2, "notified", "")
		for _, id := range []int64{1, 3, 4} {
			wantStateAndReason(t, db, id, "notified", "same job as 2")
			wantScoreState(t, fmt.Sprintf("posting %d", id), getScoreStateRow(t, db, id), notifiedRow(notifyNow))
		}
	})
	t.Run("one alert_sends row, and the summary line counts three joined", func(t *testing.T) {
		getOnlyAlertSend(t, db, 2)
		if n := countRows(t, db, "alert_sends"); n != 1 {
			t.Errorf("%d alert_sends rows, want 1: one per message", n)
		}
		wantNotifySummary(t, logOutput, notifySummary{sent: 1, joined: 3})
	})
	t.Run("the next run sends nothing", func(t *testing.T) {
		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)
		wantSendsInOrder(t, sender, 2)
	})
}

func TestNotifyGroup_PlacesAreNamedOnce(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	for n, location := range []string{"Oslo, Norway", "", "oslo,  Norway", "Sampleton", "Sampleton"} {
		addPosting(t, db, company, n+1, testPosting{title: "GPU Engineer", location: location, overall: 9 - float64(n)/10})
	}
	sender := newFakeSender()
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	alert, _ := sender.alertFor(1)
	if want := []string{"Sampleton"}; alert.Location != "Oslo, Norway" || !slices.Equal(alert.OtherLocations, want) {
		t.Errorf("places %q and %q, want %q and %q", alert.Location, alert.OtherLocations, "Oslo, Norway", want)
	}
}

// Some boards put several places into one location text.
func TestNotifyGroup_PlacesInsideOneLocationAreNamedOnce(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	for n, location := range []string{"Oslo, Norway; Hybrid", "Sampleton; Hybrid", "Testville; Oslo, Norway"} {
		addPosting(t, db, company, n+1, testPosting{title: "GPU Engineer", location: location, overall: 9 - float64(n)/10})
	}
	sender := newFakeSender()
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	alert, _ := sender.alertFor(1)
	if want := []string{"Sampleton", "Testville"}; alert.Location != "Oslo, Norway; Hybrid" || !slices.Equal(alert.OtherLocations, want) {
		t.Errorf("places %q and %q, want %q and %q", alert.Location, alert.OtherLocations, "Oslo, Norway; Hybrid", want)
	}
}

// A posting that is not ready (below the threshold, stuck, delisted) is not
// part of the group: no place in the message, no change of its row.
func TestNotifyGroup_OnlyReadyPostingsBelongToIt(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	const title = "GPU Engineer"
	addPosting(t, db, company, 1, testPosting{title: title, location: "Oslo", overall: 8})
	addPosting(t, db, company, 2, testPosting{title: title, location: "Exampleby", overall: 5})
	addPosting(t, db, company, 3, testPosting{title: title, location: "Sampleton", overall: 9, attempts: 3})
	addPosting(t, db, company, 4, testPosting{title: title, location: "Testville", overall: 9})
	if _, err := db.Exec(`UPDATE jobs SET delisted_at = ? WHERE id = 4`, scoreJobTime(4)); err != nil {
		t.Fatal(err)
	}
	sender := newFakeSender()
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, 1)
	if alert, _ := sender.alertFor(1); len(alert.OtherLocations) != 0 {
		t.Errorf("other places %q, want none", alert.OtherLocations)
	}
	for _, id := range []int64{2, 3, 4} {
		wantStateAndReason(t, db, id, "scored", "")
	}
	wantNotifySummary(t, logOutput, notifySummary{sent: 1, below: 1, stuck: 1})
}

// ---------------------------------------------------------------------------
// 2. Which postings are the same job
// ---------------------------------------------------------------------------

func TestNotifyGroup_SameTitleAtTwoCompaniesIsTwoJobs(t *testing.T) {
	db := newTestDB(t)
	posting := testPosting{title: "GPU Engineer", location: "Oslo", overall: 8}
	addPosting(t, db, addScoreCompany(t, db), 1, posting)
	addPosting(t, db, addDetailCompany(t, db, "ashby", "other"), 2, posting)
	sender := newFakeSender()
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	if n := sender.callCount(); n != 2 {
		t.Errorf("%d sends, want 2", n)
	}
}

func TestNotifyGroup_TitlesOfOneJob(t *testing.T) {
	tests := []struct {
		name          string
		first, second string
		isSameJob     bool
	}{
		// --- the same job ---
		{"case", "Senior GPU Engineer", "senior gpu ENGINEER", true},
		{"case of a letter outside ASCII", "Ingénieur Système", "INGÉNIEUR SYSTÈME", true},
		{"spaces", "Senior GPU Engineer", " Senior\tGPU  Engineer ", true},
		{"punctuation", "Engineer, GPU (Kernel)", "Engineer - GPU / Kernel", true},
		{"hyphen or space", "Full-Stack Engineer", "Full Stack Engineer", true},
		{"dash outside ASCII", "Engineer – GPU", "Engineer GPU", true},

		// --- two jobs ---
		{"one more word", "Engineer", "Senior Engineer", false},
		{"another level", "Engineer II", "Engineer III", false},
		{"another number", "Engineer 1", "Engineer 2", false},
		{"two levels and another level", "Engineer I/II", "Engineer III", false},
		{"two numbers and another number", "Engineer 1-2", "Engineer 12", false},
		{"one word and two: one alert too many, none lost", "Backend Engineer", "Back-End Engineer", false},
		// No "#" in a row name: it is part of the DB path, and SQLite ends a path there.
		{"C++ and C sharp", "C++ Engineer", "C# Engineer", false},
		{"C++ and C", "C++ Engineer", "C Engineer", false},
		{"C sharp and C", "C# Engineer", "C Engineer", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			company := addScoreCompany(t, db)
			addPosting(t, db, company, 1, testPosting{title: tt.first, location: "Oslo", overall: 8})
			addPosting(t, db, company, 2, testPosting{title: tt.second, location: "Sampleton", overall: 7})
			sender := newFakeSender()
			captureLog(t)

			runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

			want := []int64{2, 1}
			if tt.isSameJob {
				want = []int64{1}
			}
			wantSendsInOrder(t, sender, want...)
		})
	}
}

// Two texts of one company, both for a "Solutions Architect". The first and
// the last sentence are the same: every job of the company has them.
const (
	cpuJobText = "Examplo builds computers for everyone. You know how a processor works inside. You tune compilers, caches and memory for our largest customers. We welcome every applicant."
	gpuJobText = "Examplo builds computers for everyone. You run training on thousands of graphics cards. You find slow network links and fix them with the customer. We welcome every applicant."
)

func TestNotifyGroup_SameTitleWithAnotherTextIsTwoJobs(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	gpuOslo := addPosting(t, db, company, 1, testPosting{title: "Solutions Architect", location: "Oslo", overall: 8, text: gpuJobText})
	cpuOslo := addPosting(t, db, company, 2, testPosting{title: "Solutions Architect", location: "Oslo", overall: 7, text: cpuJobText})
	gpuSampleton := addPosting(t, db, company, 3, testPosting{title: "Solutions Architect", location: "Sampleton", overall: 6.5, text: gpuJobText + " Our office is near the river."})
	cpuSampleton := addPosting(t, db, company, 4, testPosting{title: "Solutions Architect", location: "Sampleton", overall: 6.4, text: cpuJobText})
	sender := newFakeSender()
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, cpuOslo, gpuOslo) // the best one last
	wantStateAndReason(t, db, gpuOslo, "notified", "")
	wantStateAndReason(t, db, cpuOslo, "notified", "")
	wantStateAndReason(t, db, gpuSampleton, "notified", "same job as 1")
	wantStateAndReason(t, db, cpuSampleton, "notified", "same job as 2")
	wantNotifySummary(t, logOutput, notifySummary{sent: 2, joined: 2})
}

// Three texts of 15 words. One changed word is in 3 of the 15 phrases, so A
// and B have 0.8 in common, and so have B and C; A and C have only 0.6.
const (
	chainTextA = "w1 w2 w3 w4 w5 w6 w7 w8 w9 w10 w11 w12 w13 w14 w15"
	chainTextB = "w1 w2 w3 w4 w5 w6 w7 w8 w9 w10 new w12 w13 w14 w15"
	chainTextC = "w1 w2 w3 w4 new w6 w7 w8 w9 w10 new w12 w13 w14 w15"
)

// C is like B, and B is like A. But C is not like A, the posting that the
// message is about: so C gets its own, in the same run and in a later one.
func TestNotifyGroup_EachPostingIsComparedWithTheAlertedOne(t *testing.T) {
	for _, isLaterRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("later run %v", isLaterRun), func(t *testing.T) {
			db := newTestDB(t)
			company := addScoreCompany(t, db)
			sender := newFakeSender()
			captureLog(t)
			postingA := addPosting(t, db, company, 1, testPosting{title: "GPU Engineer", overall: 9, text: chainTextA})
			if isLaterRun {
				runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow.Add(-10*testDay))
			}
			postingB := addPosting(t, db, company, 2, testPosting{title: "GPU Engineer", overall: 8, text: chainTextB})
			postingC := addPosting(t, db, company, 3, testPosting{title: "GPU Engineer", overall: 7, text: chainTextC})

			runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

			wantStateAndReason(t, db, postingA, "notified", "")
			wantStateAndReason(t, db, postingB, "notified", "same job as 1")
			wantStateAndReason(t, db, postingC, "notified", "")
		})
	}
}

func TestHasSameText_FromFourFifthsOn(t *testing.T) {
	const words14A = "w1 w2 w3 w4 w5 w6 w7 w8 w9 w10 w11 w12 w13 w14"
	const words14B = "w1 w2 w3 w4 w5 w6 new w8 w9 w10 w11 w12 w13 w14"
	if !hasSameText(chainTextA, chainTextB) {
		t.Errorf("12 of 15 phrases (%v) = another text, want the same", sameTextShare(chainTextA, chainTextB))
	}
	if hasSameText(words14A, words14B) {
		t.Errorf("11 of 14 phrases (%v) = the same text, want another", sameTextShare(words14A, words14B))
	}
}

// The CPU job was alerted before the GPU job. A new posting is compared with
// both, and the reason names the one with its text.
func TestNotifyGroup_AlertSilencesOnlyItsOwnText(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	cpuJob := addPosting(t, db, company, 1, testPosting{title: "Solutions Architect", overall: 8, text: cpuJobText})
	sender := newFakeSender()
	captureLog(t)
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow.Add(-10*testDay))

	gpuJob := addPosting(t, db, company, 2, testPosting{title: "Solutions Architect", overall: 7, text: gpuJobText})
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow.Add(-5*testDay))
	wantSendsInOrder(t, sender, cpuJob, gpuJob)

	cpuNewCity := addPosting(t, db, company, 3, testPosting{title: "Solutions Architect", overall: 8, text: cpuJobText})
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)
	wantSendsInOrder(t, sender, cpuJob, gpuJob) // no third one
	wantStateAndReason(t, db, cpuNewCity, "notified", "same job as 1")
}

func TestSameTextShare(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want float64
	}{
		{"the same text", "one two three four", "one two three four", 1},
		{"case, punctuation and spaces do not count", "One, two!\nThree  four.", "one two three four", 1},
		{"nothing in common", "one two three", "four five six", 0},
		{"the same words in another order", "one two three", "three two one", 0},
		{"both without a text: only the title is left to compare", "", " ", 1},
		{"one without a text", "one two three", "", 0},
		{"a phrase counts as often as both have it", "one one one one", "one one one", 6.0 / 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, swapped := sameTextShare(tt.a, tt.b), sameTextShare(tt.b, tt.a)
			if math.Abs(got-tt.want) > 1e-9 || got != swapped {
				t.Errorf("share = %v, the other way round %v; want %v", got, swapped, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. A failed send
// ---------------------------------------------------------------------------

// After 3 failed sends the best posting is stuck: the group goes on without
// it, so its text cannot block the other cities.
func TestNotifyGroup_FailedSendKeepsTheGroupForTheNextRun(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	const title = "GPU Engineer"
	best := addPosting(t, db, company, 1, testPosting{title: title, location: "Oslo", overall: 9})
	second := addPosting(t, db, company, 2, testPosting{title: title, location: "Sampleton", overall: 8})
	third := addPosting(t, db, company, 3, testPosting{title: title, location: "Testville", overall: 7})
	ids := []int64{best, second, third}
	sender := newFakeSender()
	sender.failWith(best, errors.New("message too long (made up)"))

	wantAttempts := func(wantBest int) {
		t.Helper()
		for i, want := range []int{wantBest, 0, 0} {
			wantStateAndReason(t, db, ids[i], "scored", "")
			if got := getScoreStateRow(t, db, ids[i]).Attempts; got != want {
				t.Errorf("posting %d: attempts = %d, want %d: only the sent one counts a try", ids[i], got, want)
			}
		}
	}

	for attempt, now := range []time.Time{notifyNow, notifyLaterRun, notifyThirdRun} {
		logOutput := captureLog(t)
		runNotifyStage(t, db, sender, defaultNotifyConfig(), now)
		wantAttempts(attempt + 1)
		wantNotifySummary(t, logOutput, notifySummary{failed: 1, waiting: 2})
		if n := countRows(t, db, "alert_sends"); n != attempt+1 {
			t.Errorf("%d alert_sends rows after %d sends, want one per send", n, attempt+1)
		}
	}

	logOutput := captureLog(t)
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyFourthRun)
	wantSendsInOrder(t, sender, best, best, best, second)
	wantStateAndReason(t, db, best, "scored", "")
	wantStateAndReason(t, db, second, "notified", "")
	wantStateAndReason(t, db, third, "notified", "same job as 2")
	wantNotifySummary(t, logOutput, notifySummary{sent: 1, joined: 1, stuck: 1})
}

func TestNotifyGroup_NextRunAfterAFailedSendSendsTheWholeGroup(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	best := addPosting(t, db, company, 1, testPosting{title: "GPU Engineer", location: "Oslo", overall: 9})
	other := addPosting(t, db, company, 2, testPosting{title: "GPU Engineer", location: "Sampleton", overall: 8})
	sender := newFakeSender()
	sender.failWith(best, errors.New("message too long (made up)"))
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)
	sender.sendWorks(best)
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)

	wantSendsInOrder(t, sender, best, best)
	if alert, _ := sender.alertFor(best); !slices.Equal(alert.OtherLocations, []string{"Sampleton"}) {
		t.Errorf("other places %q, want Sampleton", alert.OtherLocations)
	}
	wantStateAndReason(t, db, best, "notified", "")
	wantStateAndReason(t, db, other, "notified", "same job as 1")
}

func TestNotifyGroup_SystemicErrorLeavesTheGroupUnchanged(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	best := addPosting(t, db, company, 1, testPosting{title: "GPU Engineer", overall: 9})
	other := addPosting(t, db, company, 2, testPosting{title: "GPU Engineer", overall: 8})
	before := getScoreStateRows(t, db, []int64{best, other})
	sender := newFakeSender()
	sender.failSystemic(best)
	captureLog(t)

	runNotifyStageMayFail(t, context.Background(), db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, best)
	wantScoreState(t, "sent posting", getScoreStateRow(t, db, best), before[0])
	wantScoreState(t, "other posting", getScoreStateRow(t, db, other), before[1])
}

// ---------------------------------------------------------------------------
// 4. The cap counts groups
// ---------------------------------------------------------------------------

func TestNotifyGroup_CountsOnceForTheCap(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addPosting(t, db, company, 1, testPosting{title: "HPC Engineer", location: "Oslo", overall: 8})
	addPosting(t, db, company, 2, testPosting{title: "HPC Engineer", location: "Sampleton", overall: 7})
	addPosting(t, db, company, 3, testPosting{title: "GPU Engineer", location: "Oslo", overall: 9})
	addPosting(t, db, company, 4, testPosting{title: "GPU Engineer", location: "Sampleton", overall: 6})
	cfg := defaultNotifyConfig()
	cfg.MaxPerRun = 1
	sender := newFakeSender()
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, cfg, notifyNow)

	wantSendsInOrder(t, sender, 3)
	wantStateAndReason(t, db, 4, "notified", "same job as 3")
	wantStateAndReason(t, db, 1, "scored", "")
	wantStateAndReason(t, db, 2, "scored", "")
	wantNotifySummary(t, logOutput, notifySummary{sent: 1, joined: 1, waiting: 2})

	runNotifyStage(t, db, sender, cfg, notifyLaterRun)
	wantSendsInOrder(t, sender, 3, 1)
	wantStateAndReason(t, db, 2, "notified", "same job as 1")
}

// ---------------------------------------------------------------------------
// 5. A new city later
// ---------------------------------------------------------------------------

const testDay = 24 * time.Hour

func TestNotifyGroup_NewPostingOfAnAlertedJob(t *testing.T) {
	tests := []struct {
		name       string
		alertedAgo time.Duration
		wantSend   bool
	}{
		{"alerted 10 days ago", 10 * testDay, false},
		{"alerted 29 days ago", 29 * testDay, false},
		{"alerted 31 days ago", 31 * testDay, true},
		{"alerted 40 days ago", 40 * testDay, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			company := addScoreCompany(t, db)
			alerted := addPosting(t, db, company, 1, testPosting{title: "GPU Engineer", location: "Oslo", overall: 7})
			sender := newFakeSender()
			captureLog(t)
			runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow.Add(-tt.alertedAgo))
			newCity := addPosting(t, db, company, 2, testPosting{title: "GPU engineer", location: "Sampleton", overall: 9})
			logOutput := captureLog(t)

			runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

			if tt.wantSend {
				wantSendsInOrder(t, sender, alerted, newCity)
				wantStateAndReason(t, db, newCity, "notified", "")
				wantNotifySummary(t, logOutput, notifySummary{sent: 1})
				return
			}
			wantSendsInOrder(t, sender, alerted) // only the first run's
			wantStateAndReason(t, db, newCity, "notified", "same job as 1")
			wantScoreState(t, "new posting", getScoreStateRow(t, db, newCity), notifiedRow(notifyNow))
			wantNotifySummary(t, logOutput, notifySummary{joined: 1})
			if want := "job=2: same job as 1"; !strings.Contains(logOutput.String(), want) {
				t.Errorf("the log lacks %q:\n%s", want, logOutput)
			}
			if n := countRows(t, db, "alert_sends"); n != 1 {
				t.Errorf("%d alert_sends rows, want 1: no message, no row", n)
			}
		})
	}
}

// Day 0: an alert. Day 20: a new city, no message. Day 35: one more new
// city: the only message is 35 days old, so this one gets an alert.
func TestNotifyGroup_PostingWithoutAMessageDoesNotMakeTheSilenceLonger(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	sender := newFakeSender()
	captureLog(t)
	for n, day := range []int{0, 20, 35} {
		addPosting(t, db, company, n+1, testPosting{title: "GPU Engineer", overall: 8})
		runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow.Add(time.Duration(day)*testDay))
	}

	wantSendsInOrder(t, sender, 1, 3)
	wantStateAndReason(t, db, 2, "notified", "same job as 1")
	wantStateAndReason(t, db, 3, "notified", "")
}

// The company took the alerted posting down and put it up again under a new ID.
func TestNotifyGroup_ADelistedPostingCountsAsAlerted(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	sender := newFakeSender()
	captureLog(t)
	addPosting(t, db, company, 1, testPosting{title: "GPU Engineer", overall: 8})
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)
	if _, err := db.Exec(`UPDATE jobs SET delisted_at = ? WHERE id = 1`, runAt(notifyNow)); err != nil {
		t.Fatal(err)
	}
	addPosting(t, db, company, 2, testPosting{title: "GPU Engineer", overall: 8})

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)

	wantSendsInOrder(t, sender, 1)
	wantStateAndReason(t, db, 2, "notified", "same job as 1")
}

// Only an alert of the same company silences a job.
func TestNotifyGroup_AlertOfAnotherCompanySilencesNothing(t *testing.T) {
	db := newTestDB(t)
	sender := newFakeSender()
	captureLog(t)
	addPosting(t, db, addScoreCompany(t, db), 1, testPosting{title: "GPU Engineer", overall: 8})
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)
	addPosting(t, db, addDetailCompany(t, db, "ashby", "other"), 2, testPosting{title: "GPU Engineer", overall: 8})

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)

	wantSendsInOrder(t, sender, 1, 2)
}

func TestNotifyGroup_PostingsOfAnAlertedJobUseNoCap(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	sender := newFakeSender()
	captureLog(t)
	addPosting(t, db, company, 1, testPosting{title: "GPU Engineer", overall: 9})
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)
	addPosting(t, db, company, 2, testPosting{title: "GPU Engineer", overall: 9})
	addPosting(t, db, company, 3, testPosting{title: "HPC Engineer", overall: 7})
	addPosting(t, db, company, 4, testPosting{title: "GPU Engineer", overall: 8})
	cfg := defaultNotifyConfig()
	cfg.MaxPerRun = 1
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, cfg, notifyLaterRun)

	wantSendsInOrder(t, sender, 1, 3)
	for _, id := range []int64{2, 4} {
		wantStateAndReason(t, db, id, "notified", "same job as 1")
	}
	wantNotifySummary(t, logOutput, notifySummary{sent: 1, joined: 2})
}

// Alerts sent before #68: one job can have two in the last 30 days.
func TestNotifyGroup_ReasonNamesTheNewestAlert(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	for n, alertedAgo := range []time.Duration{5 * testDay, 2 * testDay, 8 * testDay} { // postings 1 to 3
		id := addPosting(t, db, company, n+1, testPosting{title: "GPU Engineer", overall: 8})
		if _, err := db.Exec(`UPDATE applications SET state = 'notified', state_changed_at = ? WHERE job_id = ?`,
			runAt(notifyNow.Add(-alertedAgo)), id); err != nil {
			t.Fatal(err)
		}
	}
	addPosting(t, db, company, 4, testPosting{title: "GPU Engineer", overall: 8})
	captureLog(t)

	runNotifyStage(t, db, newFakeSender(), defaultNotifyConfig(), notifyNow)

	wantStateAndReason(t, db, 4, "notified", "same job as 2")
}

// ---------------------------------------------------------------------------
// 6. Something changes during the run
// ---------------------------------------------------------------------------

// Two postings of the second group, the best one and another, get progress
// while the first group is sent: the alert goes out for the rest of the
// group, without their places.
func TestNotifyGroup_ProgressDuringTheRunTakesAPostingOut(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	sentFirst := addPosting(t, db, company, 1, testPosting{title: "HPC Engineer", overall: 7})
	bestWithProgress := addPosting(t, db, company, 2, testPosting{title: "GPU Engineer", location: "Oslo", overall: 9})
	rest := addPosting(t, db, company, 3, testPosting{title: "GPU Engineer", location: "Sampleton", overall: 8})
	otherWithProgress := addPosting(t, db, company, 4, testPosting{title: "GPU Engineer", location: "Testville", overall: 7.5})
	sender := newFakeSender()
	sender.duringSend = func(_ context.Context, alert testAlert) {
		if alert.JobID == sentFirst {
			setProgress(t, db, bestWithProgress, "applied")
			setProgress(t, db, otherWithProgress, "applied")
		}
	}
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, sentFirst, rest)
	if alert, _ := sender.alertFor(rest); alert.Location != "Sampleton" || len(alert.OtherLocations) != 0 {
		t.Errorf("places %q and %q, want only Sampleton", alert.Location, alert.OtherLocations)
	}
	wantStateAndReason(t, db, bestWithProgress, "scored", "")
	wantStateAndReason(t, db, otherWithProgress, "scored", "")
	wantStateAndReason(t, db, rest, "notified", "")
}

func TestNotifyGroup_StateChangedDuringTheSendIsNotOverwritten(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	for n := 1; n <= 3; n++ {
		addPosting(t, db, company, n, testPosting{title: "GPU Engineer", overall: 10 - float64(n)})
	}
	sender := newFakeSender()
	sender.duringSend = func(context.Context, testAlert) {
		if _, err := db.Exec(`UPDATE applications SET state = 'new' WHERE job_id = 2`); err != nil {
			t.Error(err)
		}
	}
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantStateAndReason(t, db, 1, "notified", "")
	wantStateAndReason(t, db, 2, "new", "")
	wantStateAndReason(t, db, 3, "notified", "same job as 1")
	wantNotifySummary(t, logOutput, notifySummary{sent: 1, joined: 1})
	if !strings.Contains(logOutput.String(), "state changed") {
		t.Errorf("the log does not say that the state changed:\n%s", logOutput)
	}
}

// One save for the whole group: when the save of one posting fails, none is
// 'notified', and the run ends with an error.
func TestNotifyGroup_IsSavedWholeOrNotAtAll(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addPosting(t, db, company, 1, testPosting{title: "GPU Engineer", overall: 9})
	addPosting(t, db, company, 2, testPosting{title: "GPU Engineer", overall: 8})
	if _, err := db.Exec(`CREATE TRIGGER refuse_posting_2 BEFORE UPDATE ON applications WHEN NEW.job_id = 2
		BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`); err != nil {
		t.Fatal(err)
	}
	captureLog(t)

	err := callNotifyStage(context.Background(), db, newFakeSender(), defaultNotifyConfig(), notifyNow)

	if err == nil || !strings.Contains(err.Error(), "refused by the test") {
		t.Errorf("err = %v, want the failed save", err)
	}
	wantStateAndReason(t, db, 1, "scored", "")
	wantStateAndReason(t, db, 2, "scored", "")
	getOnlyAlertSend(t, db, 1)
}
