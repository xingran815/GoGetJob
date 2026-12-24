package web

// Like and dislike on the job page, POST /jobs/{id}/feedback (issue #73),
// with the same reasons as in Telegram (issue #116).
// The rules and their tests are in feedback_test.go.

import (
	"database/sql"
	"net/http"
	"slices"
	"time"

	"gogetjob/internal/store"
)

// feedbackHandler answers POST /jobs/{id}/feedback: the form with the
// fields verdict ("like" or "dislike"), reason (one of store.DislikeReasons)
// and details (own words). The last two may be empty.
type feedbackHandler struct {
	db *sql.DB
}

// ServeHTTP saves the answer. readJobForm and answerJobForm say what the
// browser gets; an unknown verdict or reason is a 400.
func (handler feedbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	jobID, details, ok := readJobForm(w, r, "details")
	if !ok {
		return
	}
	verdict := r.PostForm.Get("verdict")
	if verdict != store.VerdictLike && verdict != store.VerdictDislike {
		http.Error(w, "verdict must be like or dislike", http.StatusBadRequest)
		return
	}
	reason := r.PostForm.Get("reason")
	if reason != "" && !slices.Contains(store.DislikeReasons(), reason) {
		http.Error(w, "unknown reason: reload the job page and answer again", http.StatusBadRequest)
		return
	}
	if verdict == store.VerdictLike {
		reason = "" // a like takes none, and he cannot clear a chosen radio button
	}
	feedback := store.Feedback{JobID: jobID, Verdict: verdict, Reason: store.JoinReason(reason, details)}
	err := store.SaveFeedback(r.Context(), handler.db, feedback, time.Now())
	answerJobForm(w, r, jobID, err)
}

// DislikeReasons lists the reasons of the form.
func (jobPage) DislikeReasons() []string { return store.DislikeReasons() }

// SavedDislikeReason is the reason the form shows as chosen, "" = none: the
// one of the answer that counts. Without it, details added later would
// replace the reason, and feedback.sql would no longer count it.
func (page jobPage) SavedDislikeReason() string {
	if page.Feedback == nil {
		return ""
	}
	return page.Feedback.DislikeReason()
}
