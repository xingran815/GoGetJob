package match

// Tests for issue #69: the relevance check, the first step of the scoring
// stage. A cheap model says whether a job is worth a scoring call.
//
//	'detailed' ──check──▶ no          → 'filtered_out', reason "check: …", no scoring call
//	                  ├─▶ maybe, yes  → scored in the same run ("yes" first, same caps)
//	                  └─▶ failed      → waits for the next run; the 3rd time it is scored unchecked
//
// Rules these tests check:
//
//   - The model only answers short questions: yes, no or unclear, and the
//     countries of the job. Go code decides; the table of decideRelevance
//     is the rule. "unclear" never drops a job. An answer that does not
//     parse, or a reply outside the list, is a failed check: it drops
//     nothing.
//   - Places: one fine country is enough; no country named is fine. The
//     country lists come from the private profile's front matter.
//   - One check per job: applications.relevance_verdict keeps the answer.
//     The poller sets it back when the content changes
//     (internal/poller/queue_test.go).
//   - A failed check costs no scoring attempt (applications.attempts).
//   - The cap per run counts the checks, best rank first, then newest.
//     Checks do not count for score.max_per_day.
//   - Scoring order: "yes" first, then "maybe" and 3 failed checks; within
//     each, best rank first, then newest.
//   - Checks run also when no scoring call is allowed (score.max_per_run 0).
//   - A systemic error stops the check and blames no job. So do
//     maxRelevanceFailuresInARow failed checks in a row: the API is in
//     trouble, not the jobs. The jobs that have passed are still scored, and
//     the run ends with the error.
//   - A check has its own short deadline (relevanceTimeout).
//   - Not checked: delisted jobs, jobs in another state, and stuck jobs (3
//     failed scoring calls).
//   - Switched off (no checker), the stage works as before #69.
//   - Every check that was sent leaves one score_calls row with
//     is_relevance_check = 1, and its prompt in score_prompts.
//   - One summary line:
//     match: relevance checked=N dropped=N passed=N failed=N waiting=N
//   - The debug run prints the check too, and goes on to the scoring call
//     whatever the verdict is.
//   - What the model reads: title, company, location, employment type,
//     departments, and the text where the tasks and where the requirements
//     start. When none of it says "remote" but the text does: that place too.
//
// All data here is made up. No network.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// The fake checker and helpers
// ---------------------------------------------------------------------------

// Answers of the checker, as the model sends them, with testPlaces.
const (
	answerYes = `{"hands_on":"yes","wanted_area":"yes","other_profession":"no","other_it":"no",` +
		`"internship":"no","countries":["XA"],"remote":"no"}`
	answerMaybe = `{"hands_on":"yes","wanted_area":"unclear","other_profession":"no","other_it":"no",` +
		`"internship":"no","countries":["XA"],"remote":"no"}`
	answerNoPlace = `{"hands_on":"yes","wanted_area":"yes","other_profession":"no","other_it":"no",` +
		`"internship":"no","countries":["XB"],"remote":"no"}`
)

// testPlaces are the country lists of these tests: "XA" is fine on site,
// "XC" never; "XB" stands for any other country. ISO 3166 keeps XA to XZ
// free, so these are made up.
var testPlaces = RelevancePlaces{Fine: []string{"XA"}, RemoteNever: []string{"XC"}}

// fakeChecker plays the cheap model. A job without a script gets
// answerYes. Safe for concurrent use.
type fakeChecker struct {
	mu         sync.Mutex
	answers    map[string]string    // title → answer text
	errs       map[string]error     // title → the error of its call
	calls      []JobToCheck         // every call, in the order they started
	duringCall func(job JobToCheck) // runs inside every call, when set
}

func newFakeChecker() *fakeChecker {
	return &fakeChecker{answers: map[string]string{}, errs: map[string]error{}}
}

// CheckRelevance answers one call the way the job's script says. Like the
// real checker it returns the request's facts also with an error.
func (f *fakeChecker) CheckRelevance(_ context.Context, job JobToCheck) (ScoreAnswer, error) {
	f.mu.Lock()
	f.calls = append(f.calls, job)
	text, hasText := f.answers[job.Title]
	err := f.errs[job.Title]
	f.mu.Unlock()
	if f.duringCall != nil {
		f.duringCall(job)
	}

	answer := ScoreAnswer{
		PromptVersion: "relevance-test-00000000",
		Facts: ScoreCallFacts{
			SystemPrompt:   "Made-up check instructions and profile.",
			UserMessage:    formatCheckMessage(job),
			RequestedModel: "fake-cheap-model",
			Effort:         "low",
			MaxTokens:      1000,
		},
	}
	if err != nil {
		return answer, err
	}
	if !hasText {
		text = answerYes
	}
	answer.Text, answer.Model = text, "fake-cheap-model"
	answer.InputTokens, answer.CachedTokens, answer.OutputTokens = 900, 600, 20
	return answer, nil
}

// answerWith makes the checks of job number n answer with text.
func (f *fakeChecker) answerWith(n int, text string) { f.answers[scoreTitleOf(n)] = text }

// failWith makes the checks of job number n fail with err.
func (f *fakeChecker) failWith(n int, err error) { f.errs[scoreTitleOf(n)] = err }

// titlesChecked returns the title of every check so far, sorted: several
// checks run at once, so their order is not fixed.
func (f *fakeChecker) titlesChecked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var titles []string
	for _, job := range f.calls {
		titles = append(titles, job.Title)
	}
	slices.Sort(titles)
	return titles
}

// relevanceConfig is the stage's config with both fakes: caps 25 and 150
// for the scoring calls, 500 for the checks.
func relevanceConfig(checker RelevanceChecker, scorer *fakeScorer) ScoreConfig {
	return ScoreConfig{
		Scorer:         fakeScorerAdapter{scorer},
		MaxPerRun:      25,
		MaxPerDay:      150,
		RequestTimeout: 2 * time.Second,
		Workers:        1,
		Weights:        DefaultScoreWeights,
		Relevance:      RelevanceConfig{Checker: checker, Places: testPlaces, MaxPerRun: 500},
	}
}

// runRelevanceStage runs the scoring stage once and stops the test when it
// returns an error.
func runRelevanceStage(t *testing.T, db *sql.DB, cfg ScoreConfig, now time.Time) {
	t.Helper()
	if err := RunScore(context.Background(), db, cfg, now); err != nil {
		t.Fatalf("RunScore: %v", err)
	}
}

// relevanceRow is the part of an applications row the check may change.
type relevanceRow struct {
	State    string
	Verdict  string // relevance_verdict; "" = NULL: not checked yet
	Failures int    // relevance_attempts
	Reason   string // "" = NULL
	Error    string // "" = NULL
	Attempts int    // failed scoring calls: no check may touch it
}

func getRelevanceRow(t *testing.T, db *sql.DB, jobID int64) relevanceRow {
	t.Helper()
	var row relevanceRow
	err := db.QueryRow(`
		SELECT state, COALESCE(relevance_verdict, ''), relevance_attempts, COALESCE(reason, ''), COALESCE(error, ''), attempts
		FROM applications
		WHERE job_id = ?`, jobID).Scan(&row.State, &row.Verdict, &row.Failures, &row.Reason, &row.Error, &row.Attempts)
	if err != nil {
		t.Fatalf("applications row of job %d: %v", jobID, err)
	}
	return row
}

func wantRelevanceRow(t *testing.T, what string, got, want relevanceRow) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got  %+v\n want %+v", what, got, want)
	}
}

// wantChecked checks which jobs were checked so far, by their numbers.
func wantChecked(t *testing.T, checker *fakeChecker, wantNumbers ...int) {
	t.Helper()
	want := titlesOf(wantNumbers...)
	slices.Sort(want)
	if got := checker.titlesChecked(); !slices.Equal(got, want) {
		t.Errorf("checked %q, want %q", got, want)
	}
}

// countChecks returns how many score_calls rows are checks, or scoring calls.
func countChecks(t *testing.T, db *sql.DB, isRelevanceCheck bool) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM score_calls WHERE is_relevance_check = ?`, isRelevanceCheck).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// wantLogLine checks that the log has line in it.
func wantLogLine(t *testing.T, logOutput fmt.Stringer, line string) {
	t.Helper()
	if !strings.Contains(logOutput.String(), line) {
		t.Errorf("the log lacks %q:\n%s", line, logOutput)
	}
}

// ---------------------------------------------------------------------------
// 1. The verdict decides
// ---------------------------------------------------------------------------

func TestRelevance_OnlyANoDropsAJob(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answerWith(1, answerNoPlace)
	checker.answerWith(2, answerMaybe)
	checker.answerWith(3, answerYes)
	logOutput := captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreNow)

	wantRelevanceRow(t, "no", getRelevanceRow(t, db, ids[0]), relevanceRow{State: "filtered_out", Verdict: "no", Reason: "check: place"})
	wantRelevanceRow(t, "maybe", getRelevanceRow(t, db, ids[1]), relevanceRow{State: "scored", Verdict: "maybe"})
	wantRelevanceRow(t, "yes", getRelevanceRow(t, db, ids[2]), relevanceRow{State: "scored", Verdict: "yes"})
	if changedAt := getScoreStateRow(t, db, ids[0]).StateChangedAt; changedAt != scoreNowText {
		t.Errorf("dropped job: state_changed_at = %q, want the run's clock %q", changedAt, scoreNowText)
	}
	wantCallsInOrder(t, scorer, 3, 2) // job 1 gets no scoring call
	wantLogLine(t, logOutput, `match: relevance checked=3 dropped=1 passed=2 failed=0 waiting=0 top: "check: place"=1`)
	wantLogLine(t, logOutput, "match: score checked=2 scored=2 failed=0 waiting=0 stuck=0")
}

// "yes" is scored before "maybe", whatever the rank and the age, so the caps
// on scoring calls go to the likely matches first. Within each, best rank
// first, then newest, as without the check (TestScore_BestRankThenNewest).
func TestRelevance_YesScoredBeforeMaybe(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addRankJob(t, db, company, 1, rank0Title(1), nil, scoreJob{}) // yes, oldest
	addRankJob(t, db, company, 2, rank2Title(2), nil, scoreJob{}) // maybe, best rank
	addRankJob(t, db, company, 3, rank0Title(3), nil, scoreJob{}) // maybe
	addRankJob(t, db, company, 4, rank1Title(4), nil, scoreJob{}) // yes
	addRankJob(t, db, company, 5, rank0Title(5), nil, scoreJob{}) // 3 failed checks in earlier runs
	_, err := db.Exec(`
		UPDATE applications
		SET relevance_verdict = ?, relevance_attempts = ?
		WHERE job_id = (SELECT id FROM jobs WHERE title = ?)`, relevanceFailed, maxRelevanceAttempts, rank0Title(5))
	if err != nil {
		t.Fatal(err)
	}
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answers[rank2Title(2)] = answerMaybe
	checker.answers[rank0Title(3)] = answerMaybe
	cfg := relevanceConfig(checker, scorer)
	cfg.BoostWords = testBoostWords
	captureLog(t)

	runRelevanceStage(t, db, cfg, scoreNow)

	wantTitlesCalled(t, scorer, rank1Title(4), rank0Title(1), rank2Title(2), rank0Title(5), rank0Title(3))
}

func TestDecodeRelevance(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		want    relevanceAnswer
		wantErr bool
	}{
		{name: "yes", text: answerYes, want: relevanceAnswer{Verdict: "yes", Reason: "none"}},
		{name: "maybe", text: answerMaybe, want: relevanceAnswer{Verdict: "maybe", Reason: "none"}},
		{name: "no with its reason", text: answerNoPlace, want: relevanceAnswer{Verdict: "no", Reason: "place"}},
		{name: "a field the schema does not have does not matter", text: strings.Replace(answerYes, "{", `{"verdict":"no",`, 1),
			want: relevanceAnswer{Verdict: "yes", Reason: "none"}},

		// --- a failed check: it must never drop the job ---
		{name: "not JSON", text: "no", wantErr: true},
		{name: "an empty object", text: "{}", wantErr: true},
		{name: "a reply outside the list", text: strings.Replace(answerYes, `"internship":"no"`, `"internship":"never"`, 1), wantErr: true},
		{name: "a missing reply", text: strings.Replace(answerYes, `"remote":"no"`, `"remotely":"no"`, 1), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decodeRelevance(tt.text, testPlaces)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("answer = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// repliesWith returns the replies about a hands-on job in a wanted area
// and a fine country, after change.
func repliesWith(change func(replies *checkReplies)) checkReplies {
	replies := checkReplies{HandsOn: replyYes, WantedArea: replyYes, OtherProfession: replyNo, OtherIT: replyNo,
		Internship: replyNo, Countries: []string{"XA"}, Remote: replyNo}
	change(&replies)
	return replies
}

func TestDecideRelevance(t *testing.T) {
	yes := relevanceAnswer{Verdict: relevanceYes, Reason: noRelevanceReason}
	maybe := relevanceAnswer{Verdict: relevanceMaybe, Reason: noRelevanceReason}
	tests := []struct {
		name   string
		change func(replies *checkReplies)
		want   relevanceAnswer
	}{
		// --- yes: wanted work in a fine place ---
		{name: "hands-on work in a wanted area and a fine country", change: func(*checkReplies) {}, want: yes},
		{name: "no country named: the place is fine", change: func(r *checkReplies) { r.Countries = nil }, want: yes},
		{name: "internship unclear does not matter", change: func(r *checkReplies) { r.Internship = replyUnclear }, want: yes},

		// --- no: the first drop rule that fits names the reason ---
		{name: "an internship", change: func(r *checkReplies) { r.Internship = replyYes }, want: dropBecause("internship")},
		{name: "an internship in a ruled-out place: internship first",
			change: func(r *checkReplies) { r.Internship, r.Countries = replyYes, []string{"XB"} }, want: dropBecause("internship")},
		{name: "every country ruled out", change: func(r *checkReplies) { r.Countries = []string{"XB"} }, want: dropBecause("place")},
		{name: "not hands-on, even in a wanted area", change: func(r *checkReplies) { r.HandsOn = replyNo }, want: dropBecause("not hands-on")},
		{name: "another profession outside the wanted areas",
			change: func(r *checkReplies) { r.OtherProfession, r.WantedArea = replyYes, replyNo }, want: dropBecause("another profession")},
		{name: "other IT work outside the wanted areas",
			change: func(r *checkReplies) { r.OtherIT, r.WantedArea = replyYes, replyNo }, want: dropBecause("other IT work")},
		{name: "both unwanted: another profession first",
			change: func(r *checkReplies) { r.OtherProfession, r.OtherIT, r.WantedArea = replyYes, replyYes, replyNo }, want: dropBecause("another profession")},

		// --- maybe: a link to the wanted work, or a doubt ---
		{name: "another profession in a wanted area: kept", change: func(r *checkReplies) { r.OtherProfession = replyYes }, want: maybe},
		{name: "other IT work in a wanted area: kept", change: func(r *checkReplies) { r.OtherIT = replyYes }, want: maybe},
		{name: "another profession unclear in a wanted area", change: func(r *checkReplies) { r.OtherProfession = replyUnclear }, want: maybe},
		{name: "outside the wanted areas, nothing unwanted", change: func(r *checkReplies) { r.WantedArea = replyNo }, want: maybe},
		{name: "wanted area unclear", change: func(r *checkReplies) { r.WantedArea = replyUnclear }, want: maybe},
		{name: "hands-on unclear", change: func(r *checkReplies) { r.HandsOn = replyUnclear }, want: maybe},
		{name: "a place that may be fine", change: func(r *checkReplies) { r.Countries, r.Remote = []string{"XC"}, replyYes }, want: maybe},

		// --- "unclear" never drops ---
		{name: "another profession unclear, outside the wanted areas",
			change: func(r *checkReplies) { r.OtherProfession, r.WantedArea = replyUnclear, replyNo }, want: maybe},
		{name: "remote unclear in another country", change: func(r *checkReplies) { r.Countries, r.Remote = []string{"XB"}, replyUnclear }, want: maybe},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := decideRelevance(repliesWith(tt.change), testPlaces); got != tt.want {
				t.Errorf("answer = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRelevancePlaces_Fit(t *testing.T) {
	tests := []struct {
		name      string
		countries []string
		remote    checkReply
		want      placeFit
	}{
		// --- one fine country is enough ---
		{name: "a fine country, on site", countries: []string{"XA"}, remote: replyNo, want: placeFine},
		{name: "a fine country in a list", countries: []string{"XB", "XA"}, remote: replyNo, want: placeFine},
		{name: "another country, fully remote", countries: []string{"XB"}, remote: replyYes, want: placeFine},
		{name: "a never country next to a remote one: the best wins", countries: []string{"XC", "XB"}, remote: replyYes, want: placeFine},

		// --- unknown places are fine ---
		{name: "no country named", countries: nil, remote: replyNo, want: placeFine},
		{name: "a reply that is not a code", countries: []string{"XB", "Freedonia"}, remote: replyNo, want: placeFine},
		{name: "a code in small letters is still a code", countries: []string{" xb"}, remote: replyNo, want: placeRuledOut},

		// --- unclear: scored, never a "yes" ---
		{name: "another country, remote unclear", countries: []string{"XB"}, remote: replyUnclear, want: placeUnclear},
		{name: "a never country, fully remote", countries: []string{"XC"}, remote: replyYes, want: placeUnclear},
		{name: "a never country, remote unclear", countries: []string{"XC"}, remote: replyUnclear, want: placeUnclear},

		// --- ruled out: every country ---
		{name: "another country, on site", countries: []string{"XB"}, remote: replyNo, want: placeRuledOut},
		{name: "a never country, on site", countries: []string{"XC", "XB"}, remote: replyNo, want: placeRuledOut},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := testPlaces.fit(tt.countries, tt.remote); got != tt.want {
				t.Errorf("fit(%q, %q) = %d, want %d", tt.countries, tt.remote, got, tt.want)
			}
		})
	}
	t.Run("no place rule: every place is fine", func(t *testing.T) {
		if got := (RelevancePlaces{}).fit([]string{"XB"}, replyNo); got != placeFine {
			t.Errorf("fit = %d, want placeFine", got)
		}
	})
}

func TestNormalizeCountryCode(t *testing.T) {
	for country, want := range map[string]string{" xa ": "XA", "UK": "GB", "uk": "GB", "EL": "GR", "Freedonia": "FREEDONIA"} {
		if got := normalizeCountryCode(country); got != want {
			t.Errorf("normalizeCountryCode(%q) = %q, want %q", country, got, want)
		}
	}
}

// testCheckProfile is a private profile of the check that parses. Made up.
const testCheckProfile = "---\nplaces_fine: [XA]\nplaces_remote_never: [xc]\n---\n" +
	"- hands_on: Does the job polish zorbs?\n- wanted_area: Does it touch zorbs?\n- other_profession: Is it about blorbs?\n" +
	"- other_it: Is it about flarbs?\n- internship: Is it an internship?"

func TestParseRelevanceProfile(t *testing.T) {
	t.Run("the country lists for the code, the questions for the model", func(t *testing.T) {
		profile, err := parseRelevanceProfile(testCheckProfile)
		if err != nil {
			t.Fatal(err)
		}
		if want := (RelevancePlaces{Fine: []string{"XA"}, RemoteNever: []string{"XC"}}); !slices.Equal(profile.places.Fine, want.Fine) ||
			!slices.Equal(profile.places.RemoteNever, want.RemoteNever) {
			t.Errorf("places = %+v, want %+v", profile.places, want)
		}
		if !strings.HasPrefix(profile.questions, "- hands_on:") || strings.Contains(profile.questions, "places_fine") {
			t.Errorf("questions = %q, want the text after the front matter", profile.questions)
		}
	})

	tests := []struct {
		name    string
		profile string
		wantErr string
	}{
		{name: "no front matter", profile: testCheckProfile[strings.Index(testCheckProfile, "- hands_on"):], wantErr: "no front matter"},
		{name: "front matter not closed", profile: strings.Replace(testCheckProfile, "\n---\n", "\n", 1), wantErr: "no front matter"},
		{name: "a typo in a key", profile: strings.Replace(testCheckProfile, "places_remote_never", "places_remote_nevr", 1), wantErr: "places_remote_nevr"},
		{name: "no fine country", profile: strings.Replace(testCheckProfile, "places_fine: [XA]", "places_fine: []", 1), wantErr: "places_fine is empty"},
		{name: "a country name, not a code", profile: strings.Replace(testCheckProfile, "[XA]", "[Freedonia]", 1), wantErr: "Freedonia"},
		{name: "a question missing", profile: strings.Replace(testCheckProfile, "- internship:", "- intern:", 1), wantErr: `"internship"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseRelevanceProfile(tt.profile); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want one that says %q", err, tt.wantErr)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2. One check per job
// ---------------------------------------------------------------------------

func TestRelevance_ACheckedJobIsNotCheckedAgain(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answerWith(1, answerNoPlace)
	captureLog(t)
	cfg := relevanceConfig(checker, scorer)
	cfg.MaxPerRun = 0 // no scoring call is allowed: the checks run all the same

	runRelevanceStage(t, db, cfg, scoreNow)
	wantChecked(t, checker, 1, 2)
	wantRelevanceRow(t, "passed job", getRelevanceRow(t, db, ids[1]), relevanceRow{State: "detailed", Verdict: "yes"})
	if n := scorer.callCount(); n != 0 {
		t.Errorf("%d scoring calls, want 0", n)
	}

	cfg.MaxPerRun = 25
	runRelevanceStage(t, db, cfg, scoreLaterRun)
	wantChecked(t, checker, 1, 2) // no new check
	wantCallsInOrder(t, scorer, 2)
}

// The owner can bring a dropped job back by hand: state 'detailed' is
// enough. Its verdict is there, so it goes straight to the scorer.
func TestRelevance_ADroppedJobPutBackByHandIsScored(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answerWith(1, answerNoPlace)
	captureLog(t)
	runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreNow)

	if _, err := db.Exec(`UPDATE applications SET state = 'detailed', reason = NULL WHERE job_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreLaterRun)

	wantChecked(t, checker, 1)
	wantCallsInOrder(t, scorer, 1)
}

// ---------------------------------------------------------------------------
// 3. A failed check never drops a job
// ---------------------------------------------------------------------------

func TestRelevance_AFailedCheckWaitsAndTheThirdOneIsScoredUnchecked(t *testing.T) {
	tests := []struct {
		name      string
		script    func(checker *fakeChecker)
		wantError string // part of applications.error
	}{
		{name: "the call failed", script: func(checker *fakeChecker) { checker.failWith(1, errors.New("made-up timeout")) },
			wantError: "made-up timeout"},
		{name: "a broken answer", script: func(checker *fakeChecker) { checker.answerWith(1, `{"verdict":"no","reason":"none"}`) },
			wantError: "relevance check"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			checker, scorer := newFakeChecker(), newFakeScorer()
			tt.script(checker)
			logOutput := captureLog(t)

			for failures, now := range []time.Time{scoreNow, scoreLaterRun} {
				runRelevanceStage(t, db, relevanceConfig(checker, scorer), now)
				got := getRelevanceRow(t, db, id)
				if !strings.Contains(got.Error, tt.wantError) {
					t.Errorf("error = %q, want it to say %q", got.Error, tt.wantError)
				}
				got.Error = ""
				wantRelevanceRow(t, fmt.Sprintf("after run %d", failures+1), got, relevanceRow{State: "detailed", Failures: failures + 1})
				var lastFailedAt string
				if err := db.QueryRow(`SELECT COALESCE(last_failed_at, '') FROM applications WHERE job_id = ?`, id).Scan(&lastFailedAt); err != nil || lastFailedAt != now.UTC().Format(time.RFC3339) {
					t.Errorf("last_failed_at = %q, err %v; want the run's clock", lastFailedAt, err)
				}
				if n := scorer.callCount(); n != 0 {
					t.Fatalf("%d scoring calls after run %d, want 0: the job waits for its check", n, failures+1)
				}
			}
			wantLogLine(t, logOutput, "match: relevance checked=1 dropped=0 passed=0 failed=1 waiting=0")
			wantLogLine(t, logOutput, "attempt=2 of 3")

			runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreThirdRun)
			wantRelevanceRow(t, "after run 3", getRelevanceRow(t, db, id), relevanceRow{State: "scored", Verdict: "failed", Failures: 3})
			wantCallsInOrder(t, scorer, 1)
		})
	}
}

func TestRelevance_ACheckThatWorksClearsTheErrorBefore(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	checker := newFakeChecker()
	checker.failWith(1, errors.New("made-up timeout"))
	captureLog(t)
	cfg := relevanceConfig(checker, newFakeScorer())
	cfg.MaxPerRun = 0
	runRelevanceStage(t, db, cfg, scoreNow)

	delete(checker.errs, scoreTitleOf(1))
	runRelevanceStage(t, db, cfg, scoreLaterRun)

	wantRelevanceRow(t, "job 1", getRelevanceRow(t, db, id), relevanceRow{State: "detailed", Verdict: "yes", Failures: 1})
}

func TestRelevance_ASystemicErrorBlamesNoJobAndPassedJobsAreScored(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	if _, err := db.Exec(`UPDATE applications SET relevance_verdict = 'yes' WHERE job_id = ?`, ids[0]); err != nil {
		t.Fatal(err) // job 1 passed in an earlier run
	}
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.failWith(2, fmt.Errorf("%w: made-up 401", ErrScoreSystemic))
	captureLog(t)

	err := RunScore(context.Background(), db, relevanceConfig(checker, scorer), scoreNow)

	if !errors.Is(err, ErrScoreSystemic) {
		t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
	}
	wantRelevanceRow(t, "job 1", getRelevanceRow(t, db, ids[0]), relevanceRow{State: "scored", Verdict: "yes"})
	wantRelevanceRow(t, "job 2", getRelevanceRow(t, db, ids[1]), relevanceRow{State: "detailed"})
	wantCallsInOrder(t, scorer, 1)
	if n := countChecks(t, db, true); n != 1 {
		t.Errorf("%d score_calls rows, want 1: the call was sent", n)
	}
}

// Every check fails, e.g. the API answers 500: the check gives up early. So
// few jobs lose an attempt, and the backlog does not go to the scorer
// unchecked three runs later.
func TestRelevance_FailuresInARowStopTheCheck(t *testing.T) {
	const jobCount = 60
	db := newTestDB(t)
	addScoreJobs(t, db, addScoreCompany(t, db), 1, jobCount, scoreJob{})
	checker := newFakeChecker()
	for n := 1; n <= jobCount; n++ {
		checker.failWith(n, errors.New("made-up 500"))
	}
	captureLog(t)

	err := RunScore(context.Background(), db, relevanceConfig(checker, newFakeScorer()), scoreNow)

	if err == nil || !strings.Contains(err.Error(), "failed in a row") || !strings.Contains(err.Error(), "made-up 500") {
		t.Errorf("err = %v, want one that says the checks failed in a row, and why", err)
	}
	// Each worker may have a check under way, and one more to send, when the
	// writer stops the run.
	if n, most := len(checker.titlesChecked()), maxRelevanceFailuresInARow+2*relevanceWorkers; n < maxRelevanceFailuresInARow || n > most {
		t.Errorf("%d checks, want %d to %d of %d", n, maxRelevanceFailuresInARow, most, jobCount)
	}
}

func TestSaveRelevance_AnAnswerEndsTheFailuresInARow(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	counts := relevanceCounts{dropCountByReason: map[string]int{}}
	captureLog(t)
	save := func(outcome scoreOutcome) error {
		return saveRelevance(context.Background(), db, outcome, &counts, scoreNowText)
	}
	failed := scoreOutcome{job: detailedJob{ID: ids[0]}, err: errors.New("made-up 500")}
	passed := scoreOutcome{job: detailedJob{ID: ids[1]}, relevance: relevanceAnswer{Verdict: relevanceYes, Reason: noRelevanceReason}}

	for range 2 {
		for range maxRelevanceFailuresInARow - 1 {
			if err := save(failed); err != nil {
				t.Fatalf("stopped after %d failures in a row: %v", counts.failuresInARow, err)
			}
		}
		if err := save(passed); err != nil {
			t.Fatal(err)
		}
	}
}

// A hanging API must not hold the run for the scorer's long deadline.
func TestCheckOneJob_HasItsOwnShortDeadline(t *testing.T) {
	checker := deadlineChecker{}
	cfg := relevanceConfig(&checker, newFakeScorer())
	cfg.RequestTimeout = time.Hour

	checkOneJob(context.Background(), detailedJob{}, cfg)

	if checker.left <= 0 || checker.left > relevanceTimeout {
		t.Errorf("the check has %v left, want at most %v", checker.left, relevanceTimeout)
	}
}

// deadlineChecker keeps how much time its last call had.
type deadlineChecker struct{ left time.Duration }

func (c *deadlineChecker) CheckRelevance(ctx context.Context, _ JobToCheck) (ScoreAnswer, error) {
	if deadline, ok := ctx.Deadline(); ok {
		c.left = time.Until(deadline)
	}
	return ScoreAnswer{Text: answerYes}, nil
}

// Job 1 gets a systemic error while job 2 is still being checked: the stop
// cuts job 2 off, which is not its fault.
func TestRelevance_ACheckCutOffByTheStopBlamesNoJob(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	captureLog(t)

	err := RunScore(context.Background(), db, relevanceConfig(&cutOffChecker{isSecondSent: make(chan struct{})}, newFakeScorer()), scoreNow)

	if !errors.Is(err, ErrScoreSystemic) {
		t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
	}
	for i, id := range ids {
		wantRelevanceRow(t, fmt.Sprintf("job %d", i+1), getRelevanceRow(t, db, id), relevanceRow{State: "detailed"})
	}
}

// cutOffChecker fails job 1 with a systemic error once job 2 is being
// checked; the check of job 2 ends only when the run stops.
type cutOffChecker struct{ isSecondSent chan struct{} }

func (c *cutOffChecker) CheckRelevance(ctx context.Context, job JobToCheck) (ScoreAnswer, error) {
	if job.Title == scoreTitleOf(1) {
		<-c.isSecondSent
		return ScoreAnswer{}, fmt.Errorf("%w: made-up 401", ErrScoreSystemic)
	}
	close(c.isSecondSent)
	<-ctx.Done()
	return ScoreAnswer{}, ctx.Err()
}

// The job left 'detailed' during its check, e.g. its content changed: the
// result is about the old text, so it is not saved.
func TestRelevance_AJobThatChangedDuringItsCheckKeepsItsNewState(t *testing.T) {
	const brokenAnswer = "{}"
	for _, answer := range []string{answerNoPlace, answerYes, brokenAnswer} {
		t.Run(answer, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
			checker, scorer := newFakeChecker(), newFakeScorer()
			checker.answerWith(1, answer)
			checker.duringCall = func(JobToCheck) { setBackToNew(t, db, id) }
			captureLog(t)

			runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreNow)

			wantRelevanceRow(t, "job 1", getRelevanceRow(t, db, id), relevanceRow{State: "new"})
		})
	}
}

// ---------------------------------------------------------------------------
// 4. Which jobs are checked, and how many
// ---------------------------------------------------------------------------

func TestRelevance_TheCapPerRunGoesToTheBestJobs(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	ids := addScoreJobs(t, db, company, 1, 5, scoreJob{})
	if _, err := db.Exec(`UPDATE jobs SET departments = '["Zorb Team"]' WHERE id = ?`, ids[0]); err != nil {
		t.Fatal(err) // the oldest job has the only boost word
	}
	checker, scorer := newFakeChecker(), newFakeScorer()
	logOutput := captureLog(t)
	cfg := relevanceConfig(checker, scorer)
	cfg.BoostWords = []string{"zorb"}
	cfg.Relevance.MaxPerRun = 2

	runRelevanceStage(t, db, cfg, scoreNow)
	wantChecked(t, checker, 1, 5)
	wantCallsInOrder(t, scorer, 1, 5)
	wantLogLine(t, logOutput, "match: relevance checked=2 dropped=0 passed=2 failed=0 waiting=3")

	runRelevanceStage(t, db, cfg, scoreLaterRun)
	wantChecked(t, checker, 1, 5, 4, 3)
}

func TestRelevance_ChecksDoNotCountForTheCapPerDay(t *testing.T) {
	db := newTestDB(t)
	addScoreJobs(t, db, addScoreCompany(t, db), 1, 4, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.answerWith(4, answerNoPlace)
	checker.failWith(3, errors.New("made-up timeout"))
	captureLog(t)
	cfg := relevanceConfig(checker, scorer)
	cfg.MaxPerDay = 2

	runRelevanceStage(t, db, cfg, scoreNow)

	wantCallsInOrder(t, scorer, 2, 1) // 4 checks, and still 2 scoring calls
	if n := countRows(t, db, "unscored_calls"); n != 0 {
		t.Errorf("%d unscored_calls rows, want 0: they feed the cap per day", n)
	}
}

func TestRelevance_JobsThatGetNoScoringCallGetNoCheck(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoreJob(t, db, company, 1, scoreJob{delisted: true})
	addScoreJob(t, db, company, 2, scoreJob{attempts: 3}) // stuck
	addScoreJob(t, db, company, 3, scoreJob{state: "kept"})
	addScoreJob(t, db, company, 4, scoreJob{state: "scored"})
	addScoreJob(t, db, company, 5, scoreJob{hidden: true}) // like any other job
	checker, scorer := newFakeChecker(), newFakeScorer()
	logOutput := captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(checker, scorer), scoreNow)

	wantChecked(t, checker, 5)
	wantCallsInOrder(t, scorer, 5)
	wantLogLine(t, logOutput, "match: score checked=2 scored=1 failed=0 waiting=0 stuck=1")
}

// Every other test of the stage runs without a checker. This one adds what
// a run with the check left behind.
func TestRelevance_SwitchedOffEveryJobIsScored(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 3, scoreJob{})
	if _, err := db.Exec(`UPDATE applications SET relevance_verdict = 'yes' WHERE job_id = ?`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE applications SET relevance_attempts = 1 WHERE job_id = ?`, ids[1]); err != nil {
		t.Fatal(err)
	}
	scorer := newFakeScorer()
	logOutput := captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(nil, scorer), scoreNow)

	wantCallsInOrder(t, scorer, 3, 2, 1)
	if strings.Contains(logOutput.String(), "relevance") {
		t.Errorf("the log names the check, want nothing about it:\n%s", logOutput)
	}
}

// ---------------------------------------------------------------------------
// 5. The record of every check
// ---------------------------------------------------------------------------

func TestRelevance_EveryCheckLeavesOneRow(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	checker := newFakeChecker()
	checker.answerWith(1, answerNoPlace)
	checker.failWith(2, errors.New("made-up timeout"))
	captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(checker, newFakeScorer()), scoreNow)

	if n := countChecks(t, db, true); n != 2 {
		t.Errorf("%d score_calls rows with is_relevance_check = 1, want 2", n)
	}
	if n := countChecks(t, db, false); n != 0 {
		t.Errorf("%d rows of scoring calls, want 0", n)
	}
	worked := getOnlyScoreCall(t, db, ids[0])
	wantText(t, "answer_text", worked.AnswerText, answerNoPlace)
	wantNull(t, "error", worked.Error)
	if !strings.Contains(worked.UserMessage, "Title: "+scoreTitleOf(1)) || worked.RequestedModel != "fake-cheap-model" ||
		worked.CalledAt != scoreNowText || worked.PromptVersion != "relevance-test-00000000" {
		t.Errorf("row = %+v, want the message, the model, the run's clock and the prompt version", worked)
	}
	if got := [3]int64{worked.InputTokens, worked.CacheReadTokens, worked.OutputTokens}; got != [3]int64{300, 600, 20} {
		t.Errorf("input (not cached), cache read, output tokens = %v, want [300 600 20]", got)
	}
	wantErrorContaining(t, getOnlyScoreCall(t, db, ids[1]).Error, "made-up timeout")

	var prompt string
	if err := db.QueryRow(`SELECT system_prompt FROM score_prompts WHERE prompt_version = 'relevance-test-00000000'`).Scan(&prompt); err != nil ||
		prompt != "Made-up check instructions and profile." {
		t.Errorf("stored prompt = %q, err %v", prompt, err)
	}
}

// ---------------------------------------------------------------------------
// 6. The debug run: `gogetjob score -job N`
// ---------------------------------------------------------------------------

func TestScoreDebug_PrintsTheCheckAndScoresWhateverItSays(t *testing.T) {
	tests := []struct {
		name   string
		script func(checker *fakeChecker)
		want   string
	}{
		{name: "a no", script: func(checker *fakeChecker) { checker.answerWith(1, answerNoPlace) }, want: "verdict:        no (place)"},
		{name: "a yes", script: func(checker *fakeChecker) { checker.answerWith(1, answerYes) }, want: "verdict:        yes"},
		{name: "a failed check", script: func(checker *fakeChecker) { checker.failWith(1, errors.New("made-up timeout")) }, want: "made-up timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{state: "scored"})
			if _, err := db.Exec(`UPDATE jobs SET departments = '["Zorbs"]' WHERE id = ?`, id); err != nil { // made up
				t.Fatal(err)
			}
			before := getRelevanceRow(t, db, id)
			checker, scorer := newFakeChecker(), newFakeScorer()
			tt.script(checker)
			captureLog(t)
			var out bytes.Buffer

			if err := RunScoreDebug(context.Background(), db, relevanceConfig(checker, scorer), []int64{id}, scoreNow, &out); err != nil {
				t.Fatalf("RunScoreDebug: %v\noutput:\n%s", err, &out)
			}

			for _, want := range []string{"== relevance check ==", tt.want, formatCheckMessage(checker.calls[0]), "Departments: Zorbs", "overall:        7.80"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("the output lacks %q:\n%s", want, &out)
				}
			}
			wantRelevanceRow(t, "job 1", getRelevanceRow(t, db, id), before)
			calls := getScoreCalls(t, db, id)
			if len(calls) != 2 || !calls[0].IsDebug || !calls[1].IsDebug || countChecks(t, db, true) != 1 {
				t.Errorf("score_calls rows = %+v, want one check and one scoring call, both with is_debug = 1", calls)
			}
		})
	}
}

func TestScoreDebug_ASystemicErrorOfTheCheckStopsTheRun(t *testing.T) {
	db := newTestDB(t)
	ids := addScoreJobs(t, db, addScoreCompany(t, db), 1, 2, scoreJob{})
	checker, scorer := newFakeChecker(), newFakeScorer()
	checker.failWith(1, fmt.Errorf("%w: made-up 401", ErrScoreSystemic))
	captureLog(t)
	var out bytes.Buffer

	err := RunScoreDebug(context.Background(), db, relevanceConfig(checker, scorer), ids, scoreNow, &out)

	if !errors.Is(err, ErrScoreSystemic) {
		t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
	}
	wantChecked(t, checker, 1)
	if n := scorer.callCount(); n != 0 {
		t.Errorf("%d scoring calls, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// 7. What the model reads about a job
// ---------------------------------------------------------------------------

func TestFormatCheckMessage(t *testing.T) {
	job := JobToCheck{ // made up
		Company:        "Examplo Compute",
		Title:          "Zorb Engineer",
		Location:       "Example City",
		EmploymentType: "Full-time",
		Departments:    []string{"Zorbs", "Widgets"},
		Text:           "About us: we make zorbs.\nYour role: you polish zorbs.",
	}
	want := `Title: Zorb Engineer
Company: Examplo Compute
Location: Example City
Employment type: Full-time
Departments: Zorbs, Widgets

From the job text:
Your role: you polish zorbs.`
	if got := formatCheckMessage(job); got != want {
		t.Errorf("message =\n%s\nwant\n%s", got, want)
	}

	job.Location, job.EmploymentType, job.Departments = "", "", nil
	for _, want := range []string{"Location: unknown", "Employment type: unknown", "Departments: unknown"} {
		if got := formatCheckMessage(job); !strings.Contains(got, want) {
			t.Errorf("message lacks %q:\n%s", want, got)
		}
	}
}

// The stage hands the checker every field the message needs.
func TestRelevance_TheCheckerIsGivenTheJob(t *testing.T) {
	db := newTestDB(t)
	id := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	if _, err := db.Exec(`UPDATE jobs SET departments = '["Zorbs"]' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	checker := newFakeChecker()
	captureLog(t)

	runRelevanceStage(t, db, relevanceConfig(checker, newFakeScorer()), scoreNow)

	want := []string{scoreCompanyName, scoreTitleOf(1), scoreJobLocation, scoreJobEmploymentType, "Zorbs", scoreJobText}
	job := checker.calls[0]
	if got := []string{job.Company, job.Title, job.Location, job.EmploymentType, strings.Join(job.Departments, ","), job.Text}; !slices.Equal(got, want) {
		t.Errorf("job =\n%q\nwant\n%q", got, want)
	}
}

func TestCutCheckText(t *testing.T) {
	filler := strings.Repeat("We like zorbs. ", 100) // 1,500 characters that name neither heading
	tests := []struct {
		name             string
		text             string
		wantParts        int
		wantStartsOfPart []string
	}{
		{name: "tasks and requirements, after a long introduction",
			text:             filler + "Responsibilities: polish zorbs. " + filler + "Requirements: two hands. " + filler,
			wantParts:        2,
			wantStartsOfPart: []string{"Responsibilities: polish zorbs.", "Requirements: two hands."}},
		{name: "German headings",
			text:             filler + "Deine Aufgaben: Zorbs polieren. " + filler + "Dein Profil: zwei Hände. " + filler,
			wantParts:        2,
			wantStartsOfPart: []string{"Deine Aufgaben: Zorbs polieren.", "Dein Profil: zwei Hände."}},
		{name: "no heading at all: the start of the text", text: filler, wantParts: 1, wantStartsOfPart: []string{"We like zorbs."}},
		{name: "requirements only: the start of the text, then the requirements",
			text:             filler + "Requirements: two hands.",
			wantParts:        2,
			wantStartsOfPart: []string{"We like zorbs.", "Requirements: two hands."}},
		{name: "a clear heading wins over an earlier weak one",
			text:             "In the role of a pioneer, you will love zorbs. " + filler + "Responsibilities: polish zorbs.",
			wantParts:        1,
			wantStartsOfPart: []string{"Responsibilities: polish zorbs."}},
		{name: "a weak heading, when there is no clear one",
			text:             filler + "In this role you polish zorbs. " + filler,
			wantParts:        1,
			wantStartsOfPart: []string{"In this role you polish zorbs."}},
		{name: "emissions and a purpose are no headings",
			text:             "Our purpose: zorbs without emissions. " + filler,
			wantParts:        1,
			wantStartsOfPart: []string{"Our purpose: zorbs without emissions."}},

		// --- "remote" decides about the place ---
		{name: "remote, outside the parts: a part of its own",
			text:             "Your role: polish zorbs. " + filler + "Requirements: two hands. " + filler + "This is a fully remote position.",
			wantParts:        3,
			wantStartsOfPart: []string{"Your role: polish zorbs.", "Requirements: two hands."}},
		{name: "remote, already in a part: not twice",
			text:             "Your role: polish zorbs, fully remote. " + filler + "Remote means remote.",
			wantParts:        1,
			wantStartsOfPart: []string{"Your role: polish zorbs, fully remote."}},

		{name: "line breaks become spaces", text: "Polish\n zorbs.", wantParts: 1, wantStartsOfPart: []string{"Polish zorbs."}},
		{name: "no text", text: "", wantParts: 1, wantStartsOfPart: []string{""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts := cutCheckText(tt.text)
			if len(parts) != tt.wantParts {
				t.Fatalf("%d parts, want %d: %q", len(parts), tt.wantParts, parts)
			}
			for i, want := range tt.wantStartsOfPart {
				if !strings.HasPrefix(parts[i], want) {
					t.Errorf("part %d = %q, want it to start with %q", i+1, parts[i], want)
				}
				if length := len([]rune(parts[i])); length > checkTextPartLength {
					t.Errorf("part %d has %d characters, want at most %d", i+1, length, checkTextPartLength)
				}
			}
		})
	}

	t.Run("the remote part shows the words around it", func(t *testing.T) {
		parts := cutCheckText(filler + "Café: this is a fully Remote position in Freedonia. " + filler) // made up
		last := parts[len(parts)-1]
		if !strings.Contains(last, "Café: this is a fully Remote position in Freedonia.") || len([]rune(last)) > checkTextPartLength {
			t.Errorf("last part = %q, want the sentence about remote work", last)
		}
	})
	t.Run("cut in characters, not in bytes", func(t *testing.T) {
		parts := cutCheckText(strings.Repeat("岗", checkTextPartLength+50))
		if want := strings.Repeat("岗", checkTextPartLength); len(parts) != 1 || parts[0] != want {
			t.Errorf("parts = %q, want the first %d characters whole", parts, checkTextPartLength)
		}
	})
}

// ---------------------------------------------------------------------------
// 8. The real checker: what it sends
// ---------------------------------------------------------------------------

// checkedJob is the job these tests send.
var checkedJob = JobToCheck{Company: "Examplo Compute", Title: "Zorb Engineer", Text: "Your role: you polish zorbs."} // made up

// newRealChecker writes profile to a file and builds the real checker.
func newRealChecker(t *testing.T, model, profile string) RelevanceChecker {
	t.Helper()
	path := filepath.Join(t.TempDir(), "relevance-profile.md")
	if err := os.WriteFile(path, []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	checker, _, err := NewAnthropicRelevanceChecker(model, path)
	if err != nil {
		t.Fatal(err)
	}
	return checker
}

func TestRealChecker_Request(t *testing.T) {
	profile := testCheckProfile
	api := newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(answer map[string]any) {
		answer["model"] = "claude-haiku-5-5"
		answer["content"] = []any{textBlock(answerNoPlace)}
	}))

	answer, err := newRealChecker(t, "", profile).CheckRelevance(context.Background(), checkedJob)
	if err != nil {
		t.Fatalf("CheckRelevance: %v", err)
	}

	if answer.Text != answerNoPlace || answer.Model != "claude-haiku-5-5" || answer.PromptVersion != relevancePromptVersion(profile) {
		t.Errorf("answer = %+v, want the text, the model and the prompt version", answer)
	}
	request := api.lastSentRequest(t)
	if request.Model != "claude-haiku-5-5" || request.OutputConfig.Effort != "low" {
		t.Errorf("model %q, effort %q, want the defaults claude-haiku-5-5 and low", request.Model, request.OutputConfig.Effort)
	}
	if len(request.System) != 1 || request.System[0].CacheControl.Type != "ephemeral" ||
		!strings.HasPrefix(request.systemText(), relevancePrompt) || !strings.HasSuffix(request.systemText(), "- internship: Is it an internship?") ||
		strings.Contains(request.systemText(), "places_fine") {
		t.Errorf("system = %+v, want one block with the cache mark: the instructions, then the questions without the front matter", request.System)
	}
	if got := request.userText(); got != formatCheckMessage(checkedJob) {
		t.Errorf("user message = %q, want %q", got, formatCheckMessage(checkedJob))
	}
	// Haiku has no refusal fallback on the API's side: the API would reject the field.
	if request.Fallbacks != nil || strings.Contains(strings.Join(api.lastHeader().Values("anthropic-beta"), ","), "fallback") {
		t.Errorf("fallbacks = %s, want none", request.Fallbacks)
	}

	var schema struct {
		Properties map[string]struct {
			Type string
			Enum []string
		}
		Required []string
	}
	if err := json.Unmarshal(request.OutputConfig.Format.Schema, &schema); err != nil {
		t.Fatal(err)
	}
	fields := []string{"hands_on", "wanted_area", "other_profession", "other_it", "internship", "countries", "remote"}
	if !slices.Equal(schema.Properties["hands_on"].Enum, []string{"yes", "no", "unclear"}) || schema.Properties["countries"].Type != "array" ||
		!slices.Equal(schema.Required, fields) {
		t.Errorf("schema = %s, want the replies yes, no or unclear, a list of countries, all required", request.OutputConfig.Format.Schema)
	}
	// The model writes the fields in this order: the questions, then the place.
	for i := 1; i < len(fields); i++ {
		if schemaText := string(request.OutputConfig.Format.Schema); strings.Index(schemaText, `"`+fields[i-1]+`"`) > strings.Index(schemaText, `"`+fields[i]+`"`) {
			t.Errorf("schema has %s before %s: %s", fields[i], fields[i-1], schemaText)
		}
	}
}

func TestRealChecker_ModelFromTheConfigAndErrors(t *testing.T) {
	t.Run("the model of the config is asked", func(t *testing.T) {
		api := newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(map[string]any) {}))
		if _, err := newRealChecker(t, "claude-made-up-9", testCheckProfile).CheckRelevance(context.Background(), checkedJob); err != nil {
			t.Fatal(err)
		}
		if got := api.lastSentRequest(t).Model; got != "claude-made-up-9" {
			t.Errorf("model = %q, want claude-made-up-9", got)
		}
	})
	t.Run("a refusal is an error for this job only", func(t *testing.T) {
		newFakeAnthropicAPI(t, http.StatusOK, fakeAnswerWith(t, func(answer map[string]any) {
			answer["stop_reason"], answer["content"] = "refusal", []any{}
		}))
		if _, err := newRealChecker(t, "", testCheckProfile).CheckRelevance(context.Background(), checkedJob); err == nil || errors.Is(err, ErrScoreSystemic) {
			t.Errorf("err = %v, want one that is not systemic", err)
		}
	})
	t.Run("a wrong API key is systemic", func(t *testing.T) {
		newFakeAnthropicAPI(t, http.StatusUnauthorized, []byte(`{"type":"error","error":{"type":"made_up_error","message":"made up"}}`))
		if _, err := newRealChecker(t, "", testCheckProfile).CheckRelevance(context.Background(), checkedJob); !errors.Is(err, ErrScoreSystemic) {
			t.Errorf("err = %v, want one that wraps ErrScoreSystemic", err)
		}
	})
	t.Run("a missing, empty or broken profile is an error that names the file", func(t *testing.T) {
		emptyPath, brokenPath := filepath.Join(t.TempDir(), "empty.md"), filepath.Join(t.TempDir(), "broken.md")
		if err := os.WriteFile(emptyPath, []byte(" \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(brokenPath, []byte("Wants to polish zorbs."), 0o600); err != nil { // made up
			t.Fatal(err)
		}
		for _, path := range []string{emptyPath, brokenPath, filepath.Join(t.TempDir(), "missing.md")} {
			if _, _, err := NewAnthropicRelevanceChecker("", path); err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("err = %v, want one that names %s", err, path)
			}
		}
	})
}

// relevanceRequestHashes pins what one relevancePromptPrefix stands for,
// like scoreRequestHashes: edited relevance_v2.md or checkSchema?
// Raise the prefix and add a line here; never change a line.
var relevanceRequestHashes = map[string]scoreRequestHash{
	"relevance-v1-": {prompt: "e892bb32d5732b7a3c7a9a49054d9ecce7d9fa3943c51ea9eeae39aa7356e557",
		schema: "55eed7594c32d41f9e1b23b7c50085aff9dca52302b862110123609e25a2a23a"},
	"relevance-v2-": {prompt: "0a0bc4f5fb5c9bb27a981106bc938430004a77b19f13813d5f4d8e871b2a78ea",
		schema: "f5996724b78f60e8d0ffa4777a880cdac1aee96a675b804b058db6c741351a4e"},
}

func TestRelevanceRequest_EditNeedsANewPromptVersion(t *testing.T) {
	schemaJSON, err := json.Marshal(checkSchema)
	if err != nil {
		t.Fatal(err)
	}
	hashOf := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	got := scoreRequestHash{prompt: hashOf([]byte(relevancePrompt)), schema: hashOf(schemaJSON)}
	if want := relevanceRequestHashes[relevancePromptPrefix]; got != want {
		t.Errorf("relevance_v2.md and checkSchema have the hashes\n  %+v\nbut %q is pinned to\n  %+v\n"+
			"raise relevancePromptPrefix in relevance.go and add the new prefix and hashes to relevanceRequestHashes", got, relevancePromptPrefix, want)
	}
}
