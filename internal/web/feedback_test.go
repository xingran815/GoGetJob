package web

// Rules of like and dislike on the job page (issue #73), asked through the
// handler, without a port:
//
//	a press adds one feedback row, the same one a Telegram tap adds
//	the reasons are the ones of Telegram; a like takes none (issue #116)
//	the page shows the answer that counts, wherever it came from
//	a form from another site, or one that is not ours, saves nothing
//
// All companies and jobs here are made up.

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/board"
	"gogetjob/internal/store"
)

// postForm sends the form to path, as a browser on our page does: it
// names the page's own address as the origin. header replaces or adds
// headers; "" removes one.
func postForm(db *sql.DB, path string, form url.Values, header map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "http://"+request.Host)
	for name, value := range header {
		request.Header.Set(name, value)
		if value == "" {
			request.Header.Del(name)
		}
	}
	answer := httptest.NewRecorder()
	NewHandler(db, []string{testHost}, board.Reader{}).ServeHTTP(answer, request)
	return answer
}

func countFeedback(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM feedback`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestFeedback_PressIsSavedAndShown(t *testing.T) {
	db, _ := newTestDB(t)
	otherJob := goodJob()
	otherJob.company = "Other Examplo"
	addJob(t, db, otherJob) // so that the id of our job is not 1
	jobID := addJob(t, db, goodJob())
	path := fmt.Sprintf("/jobs/%d", jobID)
	page := getJobPage(t, db, jobID)
	wantTexts(t, page, "no answer yet", `<form class="feedback" method="post" action="`+path+`/feedback">`,
		`<textarea id="details" name="details"`, `<button name="verdict" value="like">👍 Like</button>`, `<button name="verdict" value="dislike">👎 Not for me</button>`)

	answer := postForm(db, path+"/feedback", url.Values{"verdict": {"like"}, "details": {""}}, nil)
	if answer.Code != http.StatusSeeOther || answer.Header().Get("Location") != path {
		t.Fatalf("status %d, Location %q; want 303 back to %s", answer.Code, answer.Header().Get("Location"), path)
	}
	wantTexts(t, getJobPage(t, db, jobID), "👍 Liked (20")

	// He changes his mind. The newest answer counts.
	postForm(db, path+"/feedback", url.Values{"verdict": {"dislike"}, "details": {"  <b>too much</b>\r\ntravel "}}, nil)
	page = getJobPage(t, db, jobID)
	wantTexts(t, page, "👎 Not for me: <b>too much</b> travel (20")
	wantNoTexts(t, page, "👍 Liked")
	if _, raw := getPath(t, db, path); !strings.Contains(raw, "&lt;b&gt;too much&lt;/b&gt;") {
		t.Error("the details are not escaped")
	}

	newest, err := store.LoadNewestFeedback(t.Context(), db, jobID)
	if err != nil || newest.Verdict != store.VerdictDislike || newest.Reason != "<b>too much</b> travel" || newest.TelegramCallbackID != "" {
		t.Errorf("saved = %+v, %v; want the dislike with its details on one line", newest, err)
	}
	if count := countFeedback(t, db); count != 2 {
		t.Errorf("%d feedback rows, want 2: one per press", count)
	}
}

func TestFeedback_ReasonAndDetailsAreSavedTogether(t *testing.T) {
	tests := []struct {
		name                     string
		verdict, reason, details string
		wantReason               string
	}{
		{"a reason alone", "dislike", "wrong place", "", "wrong place"},
		{"a reason with details", "dislike", "wrong place", " only\r\non site ", "wrong place: only on site"},
		{"details alone stay as typed", "dislike", "", "only on site", "only on site"},
		{"neither", "dislike", "", "", ""},
		{"a like takes only the details", "like", "wrong place", "nice team", "nice team"},
		{"a like drops a chosen reason", "like", "wrong place", "", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, _ := newTestDB(t)
			jobID := addJob(t, db, goodJob())
			form := url.Values{"verdict": {test.verdict}, "details": {test.details}}
			if test.reason != "" {
				form.Set("reason", test.reason) // a browser leaves out a radio group without a choice
			}

			answer := postForm(db, fmt.Sprintf("/jobs/%d/feedback", jobID), form, nil)

			if answer.Code != http.StatusSeeOther {
				t.Fatalf("status = %d, want 303", answer.Code)
			}
			newest, err := store.LoadNewestFeedback(t.Context(), db, jobID)
			if err != nil || newest.Verdict != test.verdict || newest.Reason != test.wantReason {
				t.Errorf("saved = %+v, %v; want %s with the reason %q", newest, err, test.verdict, test.wantReason)
			}
		})
	}
}

func TestFeedback_PageOffersTheReasonsOfDislikeReasons(t *testing.T) {
	db, _ := newTestDB(t)
	page := getJobPage(t, db, addJob(t, db, goodJob()))
	var reasons []string
	for _, radio := range regexp.MustCompile(`<input type="radio" name="reason" value="([^"]*)"[^>]*> ([^<]*)</label>`).FindAllStringSubmatch(page, -1) {
		if radio[1] != radio[2] {
			t.Errorf("the radio button %q says %q", radio[1], radio[2])
		}
		reasons = append(reasons, radio[1])
	}
	if want := store.DislikeReasons(); !slices.Equal(reasons, want) {
		t.Errorf("reasons on the page = %q, want %q", reasons, want)
	}
}

func TestFeedback_PageShowsTheSavedReasonAsChosen(t *testing.T) {
	tests := []struct {
		name            string
		verdict, reason string
		wantChosen      []string
	}{
		{"a tap in Telegram", store.VerdictDislike, "wrong level", []string{"wrong level"}},
		{"a reason with details", store.VerdictDislike, "wrong place: only on site", []string{"wrong place"}},
		{"own words", store.VerdictDislike, "too much travel", nil},
		{"no reason", store.VerdictDislike, "", nil},
		{"a like", store.VerdictLike, "nice team", nil},
		{"no answer yet", "", "", nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, _ := newTestDB(t)
			jobID := addJob(t, db, goodJob())
			if test.verdict != "" {
				answer := store.Feedback{JobID: jobID, Verdict: test.verdict, Reason: test.reason}
				if err := store.SaveFeedback(t.Context(), db, answer, time.Now()); err != nil {
					t.Fatal(err)
				}
			}

			var chosen []string
			for _, radio := range regexp.MustCompile(`name="reason" value="([^"]*)"[^>]* checked>`).FindAllStringSubmatch(getJobPage(t, db, jobID), -1) {
				chosen = append(chosen, radio[1])
			}

			if !slices.Equal(chosen, test.wantChosen) {
				t.Errorf("chosen = %q, want %q", chosen, test.wantChosen)
			}
		})
	}
}

func TestFeedback_PageShowsATelegramTap(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	tap := store.Feedback{JobID: jobID, Verdict: store.VerdictDislike, Reason: "wrong level", TelegramCallbackID: "tap-1"}
	if err := store.SaveFeedback(t.Context(), db, tap, time.Date(2026, 12, 5, 9, 30, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	wantTexts(t, getJobPage(t, db, jobID), "👎 Not for me: wrong level (2026-12-05 09:30 UTC)")
}

func TestFeedback_RequestFromAnotherSiteIsRefused(t *testing.T) {
	tests := []struct {
		name       string
		header     map[string]string
		wantStatus int
	}{
		// --- our own page ---
		{"our page", nil, http.StatusSeeOther},
		{"our page, a browser that says so", map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusSeeOther},
		{"no browser, e.g. curl", map[string]string{"Origin": ""}, http.StatusSeeOther},
		// --- another site ---
		{"another site", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, http.StatusForbidden},
		{"another site over http: browsers leave Sec-Fetch-Site out", map[string]string{"Origin": "http://evil.example"}, http.StatusForbidden},
		{"another port of the same machine", map[string]string{"Origin": "http://example.com:9999"}, http.StatusForbidden},
		{"a page that hides its address", map[string]string{"Origin": "null"}, http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, _ := newTestDB(t)
			jobID := addJob(t, db, goodJob())

			answer := postForm(db, fmt.Sprintf("/jobs/%d/feedback", jobID), url.Values{"verdict": {"like"}}, test.header)

			if answer.Code != test.wantStatus {
				t.Errorf("status = %d, want %d", answer.Code, test.wantStatus)
			}
			if isSaved := countFeedback(t, db) == 1; isSaved != (test.wantStatus == http.StatusSeeOther) {
				t.Errorf("saved = %v with status %d", isSaved, answer.Code)
			}
		})
	}
}

func TestFeedback_FormThatIsNotOursSavesNothing(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	path := fmt.Sprintf("/jobs/%d/feedback", jobID)
	like := url.Values{"verdict": {"like"}}
	tests := []struct {
		name       string
		path       string
		form       url.Values
		wantStatus int
	}{
		{"unknown job", "/jobs/999/feedback", like, http.StatusNotFound},
		{"id that is no number", "/jobs/abc/feedback", like, http.StatusNotFound},
		{"no verdict", path, url.Values{"details": {"x"}}, http.StatusBadRequest},
		{"unknown verdict", path, url.Values{"verdict": {"love"}}, http.StatusBadRequest},
		{"verdict only in the address", path + "?verdict=like", nil, http.StatusBadRequest},
		{"unknown reason", path, url.Values{"verdict": {"dislike"}, "reason": {"wrong planet"}}, http.StatusBadRequest},
		{"unknown reason of a like", path, url.Values{"verdict": {"like"}, "reason": {"wrong planet"}}, http.StatusBadRequest},
		{"details too long", path, url.Values{"verdict": {"like"}, "details": {strings.Repeat("ä", maxOwnWordsLength+1)}}, http.StatusBadRequest},
		{"form too large", path, url.Values{"verdict": {"like"}, "details": {strings.Repeat(" ", maxFormBytes)}}, http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if answer := postForm(db, test.path, test.form, nil); answer.Code != test.wantStatus {
				t.Errorf("status = %d, want %d", answer.Code, test.wantStatus)
			}
		})
	}
	if count := countFeedback(t, db); count != 0 {
		t.Errorf("%d feedback rows, want none", count)
	}

	longest := url.Values{"verdict": {"like"}, "details": {strings.Repeat("ä", maxOwnWordsLength)}}
	if answer := postForm(db, path, longest, nil); answer.Code != http.StatusSeeOther {
		t.Errorf("the longest details: status = %d, want 303", answer.Code)
	}
}

func TestFeedback_DatabaseErrorIs500(t *testing.T) {
	db, _ := newTestDB(t)
	db.Close()
	if answer := postForm(db, "/jobs/1/feedback", url.Values{"verdict": {"like"}}, nil); answer.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", answer.Code)
	}
}
