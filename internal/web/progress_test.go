package web

// Rules of the progress on the job page (issue #72), asked through the
// handler, without a port:
//
//	the menu sets each value, and the page shows it from then on
//	a note alone never changes the value, also from a page opened long ago
//	the history lists every change, the newest first, with who and the note
//	a form from another site, or one that is not ours, saves nothing
//
// All companies and jobs here are made up.

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/store"
)

// optionPattern finds one value of the menu: its value, whether it is the
// chosen one, its label.
var optionPattern = regexp.MustCompile(`<option value="([^"]*)"( selected)?>([^<]*)</option>`)

// wantChosenProgress checks that the menu shows exactly want as chosen.
func wantChosenProgress(t *testing.T, page string, want store.Progress) {
	t.Helper()
	var chosen []string
	for _, option := range optionPattern.FindAllStringSubmatch(page, -1) {
		if option[2] != "" {
			chosen = append(chosen, option[1])
		}
	}
	if len(chosen) != 1 || chosen[0] != string(want) {
		t.Errorf("the menu shows %q as chosen, want only %q", chosen, want)
	}
}

func countProgressChanges(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM progress_changes`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestProgress_EachValueOfTheMenuIsSavedAndShown(t *testing.T) {
	db, _ := newTestDB(t)
	otherJob := goodJob()
	otherJob.company = "Other Examplo"
	otherJobID := addJob(t, db, otherJob)
	jobID := addJob(t, db, goodJob())
	path := fmt.Sprintf("/jobs/%d", jobID)
	page := getJobPage(t, db, jobID)
	wantChosenProgress(t, page, store.ProgressNone)
	// autocomplete="off": else Firefox shows an unsaved choice after a reload.
	wantTexts(t, page, `<form class="progress" method="post" action="`+path+`/progress">`,
		`<select name="progress" aria-label="Progress" autocomplete="off">`, `<textarea id="note" name="note" rows="2" maxlength="500">`, `<button>Save</button>`)

	var labels []string
	options := optionPattern.FindAllStringSubmatch(page, -1)
	for _, option := range options {
		labels = append(labels, option[3])
	}
	if got, want := strings.Join(labels, ", "), "–, documents ready, applied, interviewing, offer, rejected, withdrawn"; got != want {
		t.Fatalf("the menu has %q, want %q", got, want)
	}

	for _, option := range append(options[1:], options[0]) { // "–" last: else it is no change
		answer := postForm(db, path+"/progress", url.Values{"progress": {option[1]}, "note": {""}}, nil)
		if answer.Code != http.StatusSeeOther || answer.Header().Get("Location") != path {
			t.Fatalf("%s: status %d, Location %q; want 303 back to %s", option[1], answer.Code, answer.Header().Get("Location"), path)
		}
		wantChosenProgress(t, getJobPage(t, db, jobID), store.Progress(option[1]))
	}
	if count := countProgressChanges(t, db); count != len(options) {
		t.Errorf("%d history rows, want %d: one per change", count, len(options))
	}
	wantChosenProgress(t, getJobPage(t, db, otherJobID), store.ProgressNone)
}

func TestProgress_HistoryShowsWhoWhenAndTheNote(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	madeAt := time.Date(2026, 12, 5, 9, 30, 0, 0, time.UTC)
	if err := store.AdvanceProgress(t.Context(), db, jobID, store.ProgressDocumentsReady, "", madeAt); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/jobs/%d/progress", jobID)
	postForm(db, path, url.Values{"progress": {"applied"}, "note": {"  <b>by</b>\r\nmail "}}, nil)
	postForm(db, path, url.Values{"progress": {"applied"}, "note": {"call on Tuesday"}}, nil)

	page := getJobPage(t, db, jobID)
	today := time.Now().UTC().Format("2006-01-02")
	_, history, _ := strings.Cut(page, `<ul class="history">`)
	history, _, _ = strings.Cut(history, "</ul>")
	lines := strings.Split(strings.TrimSpace(history), "\n")
	want := []string{
		`<li>` + today + ` \d\d:\d\d UTC: applied, by you: call on Tuesday</li>`,
		`<li>` + today + ` \d\d:\d\d UTC: documents ready → applied, by you: <b>by</b> mail</li>`,
		`<li>2026-12-05 09:30 UTC: – → documents ready, by the tool</li>`,
	}
	if !regexp.MustCompile("^" + strings.Join(want, "\n") + "$").MatchString(strings.Join(lines, "\n")) {
		t.Errorf("history:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if _, raw := getPath(t, db, fmt.Sprintf("/jobs/%d", jobID)); !strings.Contains(raw, "&lt;b&gt;by&lt;/b&gt; mail") {
		t.Error("the note is not escaped")
	}
}

// The page was opened at "–"; since then he set "applied" on the phone.
func TestProgress_NoteFromAnOldPageKeepsTheValue(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	path := fmt.Sprintf("/jobs/%d/progress", jobID)
	wantTexts(t, getJobPage(t, db, jobID), `<input type="hidden" name="shown_progress" value="none">`)
	postForm(db, path, url.Values{"shown_progress": {"none"}, "progress": {"applied"}}, nil)

	postForm(db, path, url.Values{"shown_progress": {"none"}, "progress": {"none"}, "note": {"call on Tuesday"}}, nil)
	page := getJobPage(t, db, jobID)
	wantChosenProgress(t, page, store.ProgressApplied)
	wantTexts(t, page, "UTC: applied, by you: call on Tuesday</li>")

	// A new choice is saved, whatever the page showed.
	postForm(db, path, url.Values{"shown_progress": {"none"}, "progress": {"withdrawn"}}, nil)
	wantChosenProgress(t, getJobPage(t, db, jobID), store.ProgressWithdrawn)
}

// After a roll back to an older binary: the menu must not offer "–" as if it
// were chosen, and the job still takes a note.
func TestProgress_ValueOfANewerVersionStaysChosen(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	mustExec(t, db, `INSERT INTO job_progress (job_id, progress, set_by) VALUES (?, 'phone_screen', 'owner')`, jobID)

	page := getJobPage(t, db, jobID)
	wantChosenProgress(t, page, "phone_screen")
	wantTexts(t, page, ">phone_screen</option>")

	form := url.Values{"shown_progress": {"phone_screen"}, "progress": {"phone_screen"}, "note": {"call on Tuesday"}}
	if answer := postForm(db, fmt.Sprintf("/jobs/%d/progress", jobID), form, nil); answer.Code != http.StatusSeeOther {
		t.Errorf("a note: status = %d, want 303", answer.Code)
	}
	wantTexts(t, getJobPage(t, db, jobID), "UTC: phone_screen, by you: call on Tuesday</li>")
}

func TestProgress_FormThatIsNotOursSavesNothing(t *testing.T) {
	db, _ := newTestDB(t)
	path := fmt.Sprintf("/jobs/%d/progress", addJob(t, db, goodJob()))
	applied := url.Values{"progress": {"applied"}}
	tests := []struct {
		name       string
		path       string
		form       url.Values
		header     map[string]string
		wantStatus int
	}{
		{"unknown job", "/jobs/999/progress", applied, nil, http.StatusNotFound},
		{"id that is no number", "/jobs/abc/progress", applied, nil, http.StatusNotFound},
		{"no progress", path, url.Values{"note": {"x"}}, nil, http.StatusBadRequest},
		{"unknown progress", path, url.Values{"progress": {"hired"}}, nil, http.StatusBadRequest},
		{"progress only in the address", path + "?progress=applied", nil, nil, http.StatusBadRequest},
		{"note too long", path, url.Values{"progress": {"applied"}, "note": {strings.Repeat("ä", maxOwnWordsLength+1)}}, nil, http.StatusBadRequest},
		{"from another site", path, applied, map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if answer := postForm(db, test.path, test.form, test.header); answer.Code != test.wantStatus {
				t.Errorf("status = %d, want %d", answer.Code, test.wantStatus)
			}
		})
	}
	if count := countProgressChanges(t, db); count != 0 {
		t.Errorf("%d history rows, want none", count)
	}

	db.Close()
	if answer := postForm(db, path, applied, nil); answer.Code != http.StatusInternalServerError {
		t.Errorf("without a database: status = %d, want 500", answer.Code)
	}
}
