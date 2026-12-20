package match

// Rules of the vet of one job board (issue #99), checked here:
//
//   - A pass: the pre-filter keeps the job, and its title has a word of
//     `title`, or its JD has one word of `strong` or VetConfig.WeakNeeded
//     different words of `weak`.
//   - A client whose list has the JDs gets no request besides the list.
//   - Else the JDs are read one by one, titles with a weak word first, until
//     StrongPasses passes, MaxJDsPerBoard requests, or the last job.
//   - What a JD request brings (place, employment type) goes through the
//     pre-filter too, as in the detail stage.
//   - A 429, MaxFailedInARow failed JD requests in a row, no JD read at all, or
//     a failed list: the vet did not finish. An unknown board is finished.
//   - A pause between two requests does not use up a deadline.
//   - A cancelled run saves nothing, and neither does a vet whose candidate the
//     owner decided on in the meantime.
//
// JD = job description. All boards, words and places here are made up.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gogetjob/internal/source"
	"gogetjob/internal/store"
	"gogetjob/internal/util"
)

var vetNow = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

// testVetConfig has other numbers than the defaults: a fixed one in the code
// fails.
func testVetConfig() VetConfig {
	return VetConfig{
		Prefilter: PrefilterConfig{
			EmploymentTypeDrop: []string{"Intern"},
			DepartmentDrop:     []string{"finance"},
			TitleDrop:          []string{"recruiter"},
			Location:           LocationWords{Keep: []string{"sampleton"}, Drop: []string{"freedonia"}},
		},
		Words: VetWords{
			Title:  []string{"zorb engineer", "zorb platform"},
			Strong: []string{"zorbnet", "quasar cluster"},
			Weak:   []string{"infrastructure", "gizmo", "flux pipeline", "sprocket"},
		},
		WeakNeeded:      3,
		MaxJDsPerBoard:  50,
		MaxFailedInARow: 3,
		Rules:           store.VetRules{StrongPasses: 2, RevetAfter: 10 * 24 * time.Hour, RetryAfter: 6 * time.Hour},
		FetchTimeout:    time.Second,
		RequestTimeout:  time.Second,
	}
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// fakeBoard plays a client whose list has every JD.
type fakeBoard struct {
	jobs         []source.Job
	listErr      error
	listRequests int
}

func (b *fakeBoard) Name() string { return "lever" }

func (b *fakeBoard) Fetch(context.Context, string) ([]source.Job, error) {
	b.listRequests++
	return b.jobs, b.listErr
}

// fakeBoardWithoutJDs plays a client whose list has no JD, like Workday.
type fakeBoardWithoutJDs struct {
	fakeBoard
	details map[string]source.Detail // by SourceJobID; a missing one is an error
	errs    map[string]error         // by SourceJobID; wins over details
	asked   []string                 // the SourceJobIDs, in the order of the requests
	onAsk   func()                   // runs inside every request; nil = nothing
}

func (b *fakeBoardWithoutJDs) FetchDetail(_ context.Context, slug string, ref source.JobRef) (source.Detail, error) {
	b.asked = append(b.asked, ref.SourceJobID)
	if b.onAsk != nil {
		b.onAsk()
	}
	if slug != "acme" || ref.URL != "https://jobs.example.com/"+ref.SourceJobID {
		return source.Detail{}, fmt.Errorf("test: wrong request: slug %q, ref %+v", slug, ref)
	}
	if err := b.errs[ref.SourceJobID]; err != nil {
		return source.Detail{}, err
	}
	return b.details[ref.SourceJobID], nil
}

// The JDs of the tests: passingJD has a strong word, otherJD no word at all.
const (
	passingJD = "You will run Zorbnet for us."
	otherJD   = "You will water the plants."
)

// newBoardWithoutJDs returns a board with one job per title, in a place the
// pre-filter keeps. Their ids are "1", "2", ... and their JDs are otherJD,
// but passingJD for the ids in passingIDs.
func newBoardWithoutJDs(titles []string, passingIDs ...string) *fakeBoardWithoutJDs {
	board := &fakeBoardWithoutJDs{details: map[string]source.Detail{}, errs: map[string]error{}}
	for i, title := range titles {
		id := fmt.Sprint(i + 1)
		board.jobs = append(board.jobs, source.Job{SourceJobID: id, Title: title, Location: "Sampleton", URL: "https://jobs.example.com/" + id})
		jd := otherJD
		if slices.Contains(passingIDs, id) {
			jd = passingJD
		}
		board.details[id] = source.Detail{Description: jd}
	}
	return board
}

// vetNewCandidate vets a new candidate whose client is client, and returns
// the result and the row that was saved.
func vetNewCandidate(t *testing.T, client source.Source, cfg VetConfig) (store.VetResult, store.Candidate) {
	t.Helper()
	db := newTestDB(t)
	if _, err := store.AddCandidate(t.Context(), db, store.NewCandidate{ATS: "lever", Slug: "acme", Source: "manual"}, vetNow.AddDate(0, 0, -1)); err != nil {
		t.Fatal(err)
	}
	candidate, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil {
		t.Fatal(err)
	}

	cfg.Sources = map[string]source.Source{"lever": client}
	result, status, err := VetCandidate(t.Context(), db, candidate, cfg, vetNow)
	if err != nil {
		t.Fatalf("VetCandidate: %v", err)
	}
	saved, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Status != status {
		t.Errorf("returned status = %q, saved is %q", status, saved.Status)
	}
	if saved.VettedAt != "2026-12-20T10:00:00Z" {
		t.Errorf("vetted_at = %q, want the time given to VetCandidate", saved.VettedAt)
	}
	return result, saved
}

// ---------------------------------------------------------------------------
// 1. When a job is a pass
// ---------------------------------------------------------------------------

func TestVetCandidate_WhichJobIsAPass(t *testing.T) {
	tests := []struct {
		name     string
		job      source.Job // Location "" becomes a place the pre-filter keeps
		wantPass bool
	}{
		// --- the pre-filter comes first ---
		{"dropped place, though the title has a title word", source.Job{Title: "Zorb Engineer", Location: "Freedonia"}, false},
		{"dropped employment type, though the title has a title word", source.Job{Title: "Zorb Engineer", EmploymentType: "Intern"}, false},
		{"dropped title word, though the title has a title word", source.Job{Title: "Recruiter, Zorb Engineer"}, false},
		{"dropped department, though the title has a title word", source.Job{Title: "Zorb Engineer", Departments: []string{"Finance"}}, false},
		{"dropped place, though the JD has a strong word", source.Job{Title: "Engineer", Location: "Freedonia", Description: passingJD}, false},

		// --- the title ---
		{"title phrase, any case, no JD needed", source.Job{Title: "Senior ZORB engineer (m/f/d)"}, true},
		{"only a part of a title phrase", source.Job{Title: "Zorb Manager"}, false},
		{"title phrase inside a longer word", source.Job{Title: "Zorb Engineering"}, false},
		{"strong word in the title only", source.Job{Title: "Zorbnet Manager", Description: otherJD}, false},
		{"title phrase in the JD only", source.Job{Title: "Manager", Description: "You help each zorb engineer."}, false},

		// --- strong words in the JD ---
		{"one strong word", source.Job{Title: "Engineer", Description: passingJD}, true},
		{"one strong phrase over a line break", source.Job{Title: "Engineer", Description: "a Quasar\nCluster"}, true},
		{"strong word inside a longer word", source.Job{Title: "Engineer", Description: "Zorbnets"}, false},

		// --- weak words in the JD ---
		{"two weak words", source.Job{Title: "Engineer", Description: "infrastructure, gizmo"}, false},
		{"three weak words", source.Job{Title: "Engineer", Description: "Infrastructure, a flux pipeline and a gizmo"}, true},
		{"one weak word three times", source.Job{Title: "Engineer", Description: "sprocket sprocket sprocket"}, false},
		{"two weak words in the JD, a third in the title", source.Job{Title: "Sprocket Engineer", Description: "infrastructure, gizmo"}, false},

		// --- no word ---
		{"no word anywhere", source.Job{Title: "Engineer", Description: otherJD}, false},
		{"no JD", source.Job{Title: "Engineer"}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.job.Location == "" {
				test.job.Location = "Sampleton"
			}
			wantPasses := 0
			if test.wantPass {
				wantPasses = 1
			}
			result, _ := vetNewCandidate(t, &fakeBoard{jobs: []source.Job{test.job}}, testVetConfig())
			if result.Passes != wantPasses {
				t.Errorf("JD in the list: passes = %d, want %d", result.Passes, wantPasses)
			}

			// The same rule when the JD comes with a request of its own.
			board := newBoardWithoutJDs([]string{test.job.Title})
			board.details["1"] = source.Detail{Description: test.job.Description}
			test.job.SourceJobID, test.job.URL, test.job.Description = board.jobs[0].SourceJobID, board.jobs[0].URL, ""
			board.jobs[0] = test.job
			result, _ = vetNewCandidate(t, board, testVetConfig())
			if result.Passes != wantPasses {
				t.Errorf("JD asked for: passes = %d, want %d", result.Passes, wantPasses)
			}
		})
	}
}

// "Different words": the same word typed twice in the list is one word.
func TestVetCandidate_AWeakWordListedTwiceCountsOnce(t *testing.T) {
	cfg := testVetConfig()
	cfg.Words.Weak = []string{"flux pipeline", "Flux-Pipeline", "flux  pipeline", "gizmo"}
	board := &fakeBoard{jobs: []source.Job{{Title: "Engineer", Description: "a flux pipeline with a gizmo"}}}

	if result, _ := vetNewCandidate(t, board, cfg); result.Passes != 0 {
		t.Errorf("passes = %d, want 0: the JD has only two different weak words", result.Passes)
	}
}

// ---------------------------------------------------------------------------
// 2. Which JDs are read
// ---------------------------------------------------------------------------

// The list has the JDs: every pass is counted, also above StrongPasses.
func TestVetCandidate_ListWithJDsNeedsOneRequest(t *testing.T) {
	board := &fakeBoard{}
	for range 5 {
		board.jobs = append(board.jobs, source.Job{Title: "Engineer", Location: "Sampleton", Description: passingJD})
	}

	result, _ := vetNewCandidate(t, board, testVetConfig())
	if board.listRequests != 1 {
		t.Errorf("list requests = %d, want 1", board.listRequests)
	}
	if !result.IsFinished || result.Passes != 5 || result.JobsSeen != 5 || result.JDsRead != 0 {
		t.Errorf("result = %+v, want finished, 5 passes of 5 jobs, no JD request", result)
	}
}

func TestVetCandidate_WhichJDsAreRead(t *testing.T) {
	tests := []struct {
		name           string
		titles         []string
		passingIDs     []string // the jobs whose JD is a pass
		maxJDsPerBoard int
		wantAsked      []string
		wantPasses     int
		wantAtLimit    bool // IsStoppedAtJDLimit, also saved in the row
	}{
		{name: "the titles already give StrongPasses: no JD is read",
			titles: []string{"Engineer", "Zorb Engineer", "Zorb Platform Lead"}, passingIDs: []string{"1"}, maxJDsPerBoard: 50,
			wantAsked: nil, wantPasses: 2},
		{name: "one pass by title: reading stops at StrongPasses",
			titles: []string{"Engineer", "Zorb Engineer", "Analyst", "Writer"}, passingIDs: []string{"3", "4"}, maxJDsPerBoard: 50,
			wantAsked: []string{"1", "3"}, wantPasses: 2},
		{name: "reading stops at MaxJDsPerBoard, with the passes so far",
			titles: []string{"Engineer", "Analyst", "Writer", "Driver"}, passingIDs: []string{"1", "4"}, maxJDsPerBoard: 3,
			wantAsked: []string{"1", "2", "3"}, wantPasses: 1, wantAtLimit: true},
		{name: "as many as MaxJDsPerBoard: nothing is left unread",
			titles: []string{"Engineer", "Analyst", "Zorb Recruiter"}, passingIDs: []string{"1"}, maxJDsPerBoard: 2,
			wantAsked: []string{"1", "2"}, wantPasses: 1},
		{name: "StrongPasses at the last allowed JD: the limit is not the reason",
			titles: []string{"Engineer", "Analyst", "Writer"}, passingIDs: []string{"1", "2"}, maxJDsPerBoard: 2,
			wantAsked: []string{"1", "2"}, wantPasses: 2},
		{name: "all are read",
			titles: []string{"Engineer", "Analyst"}, passingIDs: []string{"2"}, maxJDsPerBoard: 50,
			wantAsked: []string{"1", "2"}, wantPasses: 1},
		{name: "titles with a weak word first, each part in the board's order",
			titles: []string{"Engineer", "Gizmo Expert", "Analyst", "Infrastructure Lead", "Flux Pipeline Lead"}, maxJDsPerBoard: 50,
			wantAsked: []string{"2", "4", "5", "1", "3"}, wantPasses: 0},
		{name: "no request for a job the pre-filter drops",
			titles: []string{"Recruiter", "Infrastructure Recruiter", "Analyst"}, maxJDsPerBoard: 50,
			wantAsked: []string{"3"}, wantPasses: 0},
		{name: "0 = titles only",
			titles: []string{"Engineer", "Zorb Engineer"}, passingIDs: []string{"1"}, maxJDsPerBoard: 0,
			wantAsked: nil, wantPasses: 1, wantAtLimit: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := testVetConfig()
			cfg.MaxJDsPerBoard = test.maxJDsPerBoard
			board := newBoardWithoutJDs(test.titles, test.passingIDs...)

			result, saved := vetNewCandidate(t, board, cfg)
			if !slices.Equal(board.asked, test.wantAsked) {
				t.Errorf("JDs asked for = %q, want %q", board.asked, test.wantAsked)
			}
			want := store.VetResult{IsFinished: true, Passes: test.wantPasses, JobsSeen: len(test.titles), JDsRead: len(test.wantAsked),
				IsStoppedAtJDLimit: test.wantAtLimit}
			result.Examples = nil
			if !reflect.DeepEqual(result, want) {
				t.Errorf("result = %+v, want %+v", result, want)
			}
			if saved.IsStoppedAtJDLimit != test.wantAtLimit {
				t.Errorf("saved: stopped at the JD limit = %v, want %v", saved.IsStoppedAtJDLimit, test.wantAtLimit)
			}
		})
	}
}

// The detail stage drops a job whose real place or employment type comes only
// with its JD, so the vet does not count it.
func TestVetCandidate_TheJDRequestBringsADroppedPlaceOrType(t *testing.T) {
	board := newBoardWithoutJDs([]string{"Engineer", "Analyst", "Writer"})
	board.details["1"] = source.Detail{Description: passingJD, Location: "Freedonia"}
	board.details["2"] = source.Detail{Description: passingJD, EmploymentType: "Intern"}
	board.details["3"] = source.Detail{Description: passingJD, Location: "Sampleton; Freedonia"}

	result, _ := vetNewCandidate(t, board, testVetConfig())
	want := []store.VetExample{{Title: "Writer", Location: "Sampleton; Freedonia"}}
	if result.Passes != 1 || !reflect.DeepEqual(result.Examples, want) {
		t.Errorf("passes = %d, examples = %+v; want only %+v", result.Passes, result.Examples, want)
	}
}

// ---------------------------------------------------------------------------
// 3. What is saved
// ---------------------------------------------------------------------------

func TestVetCandidate_FinishedIsSavedWithItsFirstPasses(t *testing.T) {
	cfg := testVetConfig()
	cfg.Rules.StrongPasses = 5
	// The pass by title is found before the first JD is read.
	board := newBoardWithoutJDs([]string{"Analyst", "Engineer", "Zorb Engineer", "Writer", "Driver"}, "1", "4", "5")

	_, saved := vetNewCandidate(t, board, cfg)
	want := []store.VetExample{
		{Title: "Zorb Engineer", Location: "Sampleton"},
		{Title: "Analyst", Location: "Sampleton"},
		{Title: "Writer", Location: "Sampleton"},
	}
	if !reflect.DeepEqual(saved.Examples, want) {
		t.Errorf("examples = %+v, want %+v", saved.Examples, want)
	}
	if saved.Status != store.CandidateAsk || saved.Passes != 4 || saved.JobsSeen != 5 || saved.JDsRead != 4 || saved.VetError != "" {
		t.Errorf("saved = %+v, want status ask, 4 passes, 5 jobs, 4 JDs, no error", saved)
	}
}

// A vet that did not finish never says no_match, "0 passes".
func TestVetCandidate_WhatWentWrongDecidesTheStatus(t *testing.T) {
	var (
		errNotFound    = fmt.Errorf("lever acme: status 404: %w", source.ErrNotFound)
		errRateLimited = fmt.Errorf("lever acme: status 429 (no Retry-After): %w", source.ErrRateLimited)
		errLaterPage   = fmt.Errorf("lever acme: %w: status 404: %w", source.ErrAfterFirstPage, source.ErrNotFound)
		errServer      = errors.New("lever acme: status 500")
	)
	boardWithDetailErrs := func(errs map[string]error) *fakeBoardWithoutJDs {
		board := newBoardWithoutJDs([]string{"Engineer", "Analyst", "Writer", "Driver", "Cook", "Baker", "Pilot"})
		board.errs = errs
		return board
	}
	tests := []struct {
		name       string
		client     source.Source
		wantStatus store.CandidateStatus
		wantError  string // vet_error; of a vet that did not finish only a part of it
		wantJDs    int
	}{
		// --- finished ---
		{"empty board", &fakeBoard{jobs: []source.Job{}}, store.CandidateNoMatch, "", 0},
		{"unknown board", &fakeBoard{listErr: errNotFound}, store.CandidateNoMatch, "board not found", 0},
		{"failed JD requests, but never 3 in a row",
			boardWithDetailErrs(map[string]error{"1": errServer, "2": errServer, "4": errServer, "5": errServer, "7": errServer}),
			store.CandidateNoMatch, "5 of 7 job descriptions could not be read, the last one: lever acme: status 500", 2},

		// --- not finished ---
		{"429 on the list", &fakeBoard{listErr: errRateLimited}, store.CandidateIncomplete, "rate limited", 0},
		{"429 on a JD", boardWithDetailErrs(map[string]error{"2": errRateLimited}), store.CandidateIncomplete, "rate limited", 1},
		{"3 failed JD requests in a row",
			boardWithDetailErrs(map[string]error{"2": errServer, "3": errServer, "4": errNotFound}),
			store.CandidateIncomplete, "3 job descriptions in a row could not be read", 1},
		{"404 on a later page of the list", &fakeBoard{listErr: errLaterPage}, store.CandidateIncomplete, "after the first page: status 404", 0},
		{"any other failure of the list", &fakeBoard{listErr: errServer}, store.CandidateIncomplete, "status 500", 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, saved := vetNewCandidate(t, test.client, testVetConfig())
			if saved.Status != test.wantStatus || saved.JDsRead != test.wantJDs {
				t.Errorf("status = %q with %d JDs read, want %q with %d", saved.Status, saved.JDsRead, test.wantStatus, test.wantJDs)
			}
			isErrorRight := strings.Contains(saved.VetError, test.wantError)
			if test.wantStatus == store.CandidateNoMatch {
				isErrorRight = saved.VetError == test.wantError // finished: exactly this text
			}
			if !isErrorRight {
				t.Errorf("vet_error = %q, want %q", saved.VetError, test.wantError)
			}
			if wantRateLimited := test.wantError == "rate limited"; result.IsRateLimited != wantRateLimited {
				t.Errorf("IsRateLimited = %v, want %v", result.IsRateLimited, wantRateLimited)
			}
			wantNextVet := vetNow.Add(6 * time.Hour) // RetryAfter
			if test.wantStatus == store.CandidateNoMatch {
				wantNextVet = vetNow.Add(10 * 24 * time.Hour) // RevetAfter
			}
			if saved.NextVetAt != wantNextVet.Format(time.RFC3339) {
				t.Errorf("next_vet_at = %q, want %s", saved.NextVetAt, wantNextVet.Format(time.RFC3339))
			}
		})
	}
}

// After a 429, and after the last allowed failure, no request follows.
func TestVetCandidate_NoRequestAfterTheStop(t *testing.T) {
	tests := []struct {
		name      string
		errs      map[string]error
		wantAsked []string
	}{
		{"429", map[string]error{"2": source.ErrRateLimited}, []string{"1", "2"}},
		{"3 failures in a row", map[string]error{"1": errors.New("x"), "2": errors.New("x"), "3": errors.New("x")}, []string{"1", "2", "3"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			board := newBoardWithoutJDs([]string{"Engineer", "Analyst", "Writer", "Driver", "Cook"})
			board.errs = test.errs
			vetNewCandidate(t, board, testVetConfig())
			if !slices.Equal(board.asked, test.wantAsked) {
				t.Errorf("JDs asked for = %q, want %q", board.asked, test.wantAsked)
			}
		})
	}
}

// A small board has fewer jobs than MaxFailedInARow, and a small cap sends
// fewer requests. When none of them brought a JD, "0 passes" would be a guess.
func TestVetCandidate_NoJDCouldBeReadIsNotFinished(t *testing.T) {
	for _, test := range []struct {
		name           string
		maxJDsPerBoard int
		titles         []string
	}{
		{"all 2 jobs of the board", 50, []string{"Engineer", "Analyst"}},
		{"all 2 requests the cap allows", 2, []string{"Engineer", "Analyst", "Writer", "Driver"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := testVetConfig()
			cfg.MaxJDsPerBoard = test.maxJDsPerBoard
			board := newBoardWithoutJDs(test.titles)
			board.details = nil // an empty JD is a failed request too

			_, saved := vetNewCandidate(t, board, cfg)
			if saved.Status != store.CandidateIncomplete || !strings.Contains(saved.VetError, "2 of 2 job descriptions could not be read") {
				t.Errorf("status = %q, vet_error = %q; want an incomplete vet that says why", saved.Status, saved.VetError)
			}
		})
	}
}

// A failed JD request counts for MaxJDsPerBoard too: it is a cap on requests.
func TestVetCandidate_FailedJDRequestsCountForTheCap(t *testing.T) {
	cfg := testVetConfig()
	cfg.MaxJDsPerBoard = 3
	board := newBoardWithoutJDs([]string{"Engineer", "Analyst", "Writer", "Driver"})
	board.errs = map[string]error{"2": errors.New("status 500")}

	result, _ := vetNewCandidate(t, board, cfg)
	if !slices.Equal(board.asked, []string{"1", "2", "3"}) || result.JDsRead != 2 || !result.IsFinished {
		t.Errorf("JDs asked for = %q, result = %+v; want 3 requests, 2 JDs read, finished", board.asked, result)
	}
}

// The board writes the titles and the places.
func TestVetCandidate_ExamplesAreShortLines(t *testing.T) {
	oddText := "\x1b[31m\nJob\u202e" + strings.Repeat("ä", 1000)
	board := &fakeBoard{jobs: []source.Job{{Title: "Zorb Engineer" + oddText, Location: "Sampleton" + oddText}}}

	_, saved := vetNewCandidate(t, board, testVetConfig())
	cutText := " [31m Job " + strings.Repeat("ä", 300)
	want := []store.VetExample{{Title: util.Truncate("Zorb Engineer"+cutText, 300), Location: util.Truncate("Sampleton"+cutText, 300)}}
	if !reflect.DeepEqual(saved.Examples, want) {
		t.Errorf("examples = %+q\nwant       %+q", saved.Examples, want)
	}
}

func TestVetCandidate_OnlyTheStartOfAHugeJDIsRead(t *testing.T) {
	board := &fakeBoard{jobs: []source.Job{
		{Title: "Engineer", Description: strings.Repeat("a ", 40_000) + "zorbnet"},
		{Title: "Analyst", Description: strings.Repeat("a ", 60_000) + "zorbnet"},
	}}
	if result, _ := vetNewCandidate(t, board, testVetConfig()); result.Passes != 1 || result.Examples[0].Title != "Engineer" {
		t.Errorf("result = %+v, want only the JD with the word in its first 100,000 characters", result)
	}
}

// A site may write a part of an error text.
func TestVetCandidate_VetErrorIsOneShortLine(t *testing.T) {
	_, saved := vetNewCandidate(t, &fakeBoard{listErr: errors.New("bad\x1b[31m\nanswer " + strings.Repeat("ä", 1000))}, testVetConfig())
	if !strings.HasPrefix(saved.VetError, "bad [31m answer ä") || len([]rune(saved.VetError)) != 500 {
		t.Errorf("vet_error has %d characters: %q; want 500, without control characters", len([]rune(saved.VetError)), saved.VetError)
	}
}

// ---------------------------------------------------------------------------
// 4. Nothing is saved
// ---------------------------------------------------------------------------

func TestVetCandidate_NothingIsSaved(t *testing.T) {
	db := newTestDB(t)
	if _, err := store.AddCandidate(t.Context(), db, store.NewCandidate{ATS: "lever", Slug: "acme", Source: "manual"}, vetNow); err != nil {
		t.Fatal(err)
	}
	before, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("the run is cancelled between two JDs", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		board := newBoardWithoutJDs([]string{"Zorb Engineer", "Engineer", "Analyst"})
		board.onAsk = cancel
		cfg := testVetConfig()
		cfg.Sources = map[string]source.Source{"lever": board}
		if _, _, err := VetCandidate(ctx, db, before, cfg, vetNow); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		if len(board.asked) != 1 {
			t.Errorf("JD requests = %d, want none after the cancel", len(board.asked))
		}
	})
	t.Run("no client for the ATS", func(t *testing.T) {
		if _, _, err := VetCandidate(t.Context(), db, before, testVetConfig(), vetNow); err == nil || !strings.Contains(err.Error(), `no client for ats "lever"`) {
			t.Errorf("err = %v, want it to name the ATS", err)
		}
	})

	after, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Errorf("candidate = %+v, want it unchanged: %+v", after, before)
	}
}

// The owner skipped the board between the load of the candidate and its vet.
func TestVetCandidate_ASkippedCandidateIsRefused(t *testing.T) {
	db := newTestDB(t)
	if _, err := store.AddCandidate(t.Context(), db, store.NewCandidate{ATS: "lever", Slug: "acme", Source: "manual"}, vetNow); err != nil {
		t.Fatal(err)
	}
	cfg := testVetConfig()
	cfg.Sources = map[string]source.Source{"lever": &fakeBoard{jobs: []source.Job{{Title: "Zorb Engineer"}}}}
	candidate, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, status, err := VetCandidate(t.Context(), db, candidate, cfg, vetNow); err != nil || status != store.CandidateAsk {
		t.Fatalf("first vet: status = %q, err = %v; want ask", status, err)
	}
	if err := store.SkipCandidate(t.Context(), db, 1, vetNow); err != nil {
		t.Fatal(err)
	}

	if _, _, err := VetCandidate(t.Context(), db, candidate, cfg, vetNow); !errors.Is(err, store.ErrCandidateRefused) {
		t.Errorf("err = %v, want store.ErrCandidateRefused", err)
	}
}

// ---------------------------------------------------------------------------
// 5. Deadlines
// ---------------------------------------------------------------------------

// deadlineBoard notes how much time each request has: it answers only when the
// time is over.
type deadlineBoard struct {
	fakeBoardWithoutJDs
	listPages int // requests for one list
	timesLeft []time.Duration
}

// useWholeDeadline is one request, begun as every real client does.
func (b *deadlineBoard) useWholeDeadline(ctx context.Context) {
	if source.WaitBeforeRequest(ctx) != nil {
		b.timesLeft = append(b.timesLeft, 0) // the pause used up the deadline
		return
	}
	start := time.Now()
	<-ctx.Done()
	b.timesLeft = append(b.timesLeft, time.Since(start))
}

func (b *deadlineBoard) Fetch(ctx context.Context, slug string) ([]source.Job, error) {
	for range b.listPages - 1 {
		if err := source.WaitBeforeRequest(ctx); err != nil {
			return nil, err
		}
	}
	b.useWholeDeadline(ctx)
	return b.fakeBoardWithoutJDs.Fetch(ctx, slug)
}

func (b *deadlineBoard) FetchDetail(ctx context.Context, slug string, ref source.JobRef) (source.Detail, error) {
	b.useWholeDeadline(ctx)
	return b.fakeBoardWithoutJDs.FetchDetail(ctx, slug, ref)
}

// slowDeadlineBoard names its own deadline for the list, like Workday.
type slowDeadlineBoard struct{ deadlineBoard }

func (b *slowDeadlineBoard) FetchTimeout() time.Duration { return time.Hour }

// The pause is longer than both deadlines: inside one, it would fail the request.
func TestVetBoard_EveryRequestHasItsWholeDeadline(t *testing.T) {
	const pause, listDeadline, jdDeadline = time.Minute, 3 * time.Second, 2 * time.Second
	cfg := testVetConfig()
	cfg.FetchTimeout, cfg.RequestTimeout = listDeadline, jdDeadline

	synctest.Test(t, func(t *testing.T) {
		ctx := source.WithRequestPacer(t.Context(), source.NewRequestPacer(pause))
		board := &deadlineBoard{fakeBoardWithoutJDs: *newBoardWithoutJDs([]string{"Engineer", "Analyst"}), listPages: 3}
		start := time.Now()
		vetBoard(ctx, board, "acme", cfg)
		vetBoard(ctx, board, "acme", cfg) // the next board of the same worker

		want := []time.Duration{listDeadline, jdDeadline, jdDeadline, listDeadline, jdDeadline, jdDeadline}
		if !slices.Equal(board.timesLeft, want) {
			t.Errorf("time left per request = %v, want %v", board.timesLeft, want)
		}
		if took, want := time.Since(start), 9*pause+2*listDeadline+4*jdDeadline; took != want {
			t.Errorf("10 requests took %v, want 9 pauses and 6 deadlines: %v", took, want)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		board := &slowDeadlineBoard{deadlineBoard{fakeBoardWithoutJDs: *newBoardWithoutJDs([]string{"Engineer"})}}
		vetBoard(t.Context(), board, "acme", cfg)
		if want := []time.Duration{time.Hour, jdDeadline}; !slices.Equal(board.timesLeft, want) {
			t.Errorf("a source with its own list deadline: time left = %v, want %v", board.timesLeft, want)
		}
	})
}

// The client only sees a cancelled ctx; the saved error must say why.
func TestVetBoard_ABoardThatIsTooSlowIsNamedSo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		board := &deadlineBoard{fakeBoardWithoutJDs: fakeBoardWithoutJDs{fakeBoard: fakeBoard{listErr: context.Canceled}}}
		result := vetBoard(t.Context(), board, "acme", testVetConfig())
		if want := "the board took longer than 1s to answer"; result.IsFinished || !strings.Contains(result.Error, want) {
			t.Errorf("result = %+v, want not finished, with the error %q", result, want)
		}
	})
}

func TestVetWords_IsEmpty(t *testing.T) {
	tests := []struct {
		name  string
		words VetWords
		want  bool
	}{
		{"no list", VetWords{}, true},
		{"entries without a letter match nothing", VetWords{Title: []string{""}, Strong: []string{" "}, Weak: []string{"100"}}, true},
		{"one title word", VetWords{Title: []string{"zorb"}}, false},
		{"one strong word", VetWords{Strong: []string{"zorb"}}, false},
		{"one weak word", VetWords{Weak: []string{"zorb"}}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.words.IsEmpty(); got != test.want {
				t.Errorf("IsEmpty = %v, want %v", got, test.want)
			}
		})
	}
}
