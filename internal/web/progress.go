package web

// The progress menu on the job page, POST /jobs/{id}/progress (issue #72).
// The rules and their tests are in progress_test.go.

import (
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"time"

	"gogetjob/internal/store"
)

// progressHandler answers POST /jobs/{id}/progress: the form with the fields
// progress (a value of the menu), shown_progress (the value the page showed
// as chosen) and note (own words, may be empty).
type progressHandler struct {
	db *sql.DB
}

// ServeHTTP saves the choice. readJobForm and answerJobForm say what the
// browser gets; a new choice that is not in the menu is
// a 400.
func (handler progressHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	jobID, note, ok := readJobForm(w, r, "note")
	if !ok {
		return
	}
	chosen := r.PostForm.Get("progress")
	var err error
	if chosen != "" && chosen == r.PostForm.Get("shown_progress") {
		// He left the menu alone. The page can be old: saving its value again
		// would undo a change made since then.
		err = store.AddProgressNote(r.Context(), handler.db, jobID, note, time.Now())
	} else {
		err = store.SetProgress(r.Context(), handler.db, jobID, store.Progress(chosen), note, time.Now())
	}
	if errors.Is(err, store.ErrUnknownProgress) {
		http.Error(w, "unknown progress", http.StatusBadRequest)
		return
	}
	answerJobForm(w, r, jobID, err)
}

// ProgressMenu lists the values of the menu. The value of the job is always
// one of them, also one that only a newer version of the tool knows: without
// it the browser would show the first value as chosen.
func (page jobPage) ProgressMenu() []store.Progress {
	menu := store.AllProgress()
	if !slices.Contains(menu, page.Job.Progress) {
		menu = append(menu, page.Job.Progress)
	}
	return menu
}
