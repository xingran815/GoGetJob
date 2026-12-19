package web

// Like and dislike on the job page, POST /jobs/{id}/feedback (issue #73).
// The rules and their tests are in feedback_test.go.

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gogetjob/internal/store"
)

const (
	maxFeedbackFormBytes = 16 << 10 // 16 KB: far more than the longest reason needs
	maxReasonLength      = 500      // characters; the same number is in templates/job.html
)

// feedbackHandler answers POST /jobs/{id}/feedback: the form with the
// fields verdict ("like" or "dislike") and reason (own words, may be empty).
type feedbackHandler struct {
	db *sql.DB
}

// ServeHTTP saves the answer and sends the browser back to the job page
// (303, so that a reload does not save it again). 404 for an id that is no
// number or names no job, 400 for a form that is not ours.
func (handler feedbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	jobID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFeedbackFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "the form cannot be read", http.StatusBadRequest)
		return
	}
	verdict := r.PostForm.Get("verdict")
	if verdict != store.VerdictLike && verdict != store.VerdictDislike {
		http.Error(w, "verdict must be like or dislike", http.StatusBadRequest)
		return
	}
	reason := strings.Join(strings.Fields(r.PostForm.Get("reason")), " ") // one line
	if utf8.RuneCountInString(reason) > maxReasonLength {
		http.Error(w, fmt.Sprintf("the reason is longer than %d characters", maxReasonLength), http.StatusBadRequest)
		return
	}

	err = store.SaveFeedback(r.Context(), handler.db, store.Feedback{JobID: jobID, Verdict: verdict, Reason: reason}, time.Now())
	if errors.Is(err, store.ErrUnknownJob) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		answerServerError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", jobID), http.StatusSeeOther)
}
