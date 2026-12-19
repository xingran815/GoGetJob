package web

// Like and dislike on the job page, POST /jobs/{id}/feedback (issue #73).
// The rules and their tests are in feedback_test.go.

import (
	"database/sql"
	"net/http"
	"time"

	"gogetjob/internal/store"
)

// feedbackHandler answers POST /jobs/{id}/feedback: the form with the
// fields verdict ("like" or "dislike") and reason (own words, may be empty).
type feedbackHandler struct {
	db *sql.DB
}

// ServeHTTP saves the answer. readJobForm and answerJobForm say what the
// browser gets; a verdict that is neither of the two is a 400.
func (handler feedbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	jobID, reason, ok := readJobForm(w, r, "reason")
	if !ok {
		return
	}
	verdict := r.PostForm.Get("verdict")
	if verdict != store.VerdictLike && verdict != store.VerdictDislike {
		http.Error(w, "verdict must be like or dislike", http.StatusBadRequest)
		return
	}
	err := store.SaveFeedback(r.Context(), handler.db, store.Feedback{JobID: jobID, Verdict: verdict, Reason: reason}, time.Now())
	answerJobForm(w, r, jobID, err)
}
