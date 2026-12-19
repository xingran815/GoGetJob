package web

// What the forms of the job page share: POST /jobs/{id}/... with one field
// for own words (feedback.go, progress.go).

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"gogetjob/internal/store"
)

const (
	maxFormBytes      = 16 << 10 // 16 KB: far more than the longest own words need
	maxOwnWordsLength = 500      // characters; the same number is in templates/job.html
)

// readJobForm reads the job's id from the address and the form, of which it
// returns the field ownWordsField on one line. The other fields are in
// r.PostForm. When ok is false it has answered: 404 for an id that is no
// number, 400 for a form that is not ours.
func readJobForm(w http.ResponseWriter, r *http.Request, ownWordsField string) (jobID int64, ownWords string, ok bool) {
	jobID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return 0, "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "the form cannot be read", http.StatusBadRequest)
		return 0, "", false
	}
	ownWords = strings.Join(strings.Fields(r.PostForm.Get(ownWordsField)), " ")
	if utf8.RuneCountInString(ownWords) > maxOwnWordsLength {
		http.Error(w, fmt.Sprintf("the %s is longer than %d characters", ownWordsField, maxOwnWordsLength), http.StatusBadRequest)
		return 0, "", false
	}
	return jobID, ownWords, true
}

// answerJobForm answers after the save, which ended with saveErr: back to
// the job page (303, so that a reload does not save it again), 404 for an
// unknown job, else 500.
func answerJobForm(w http.ResponseWriter, r *http.Request, jobID int64, saveErr error) {
	if errors.Is(saveErr, store.ErrUnknownJob) {
		http.NotFound(w, r)
		return
	}
	if saveErr != nil {
		answerServerError(w, saveErr)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", jobID), http.StatusSeeOther)
}
