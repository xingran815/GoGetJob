package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The two values of feedback.verdict.
const (
	VerdictLike    = "like"    // the alert was right
	VerdictDislike = "dislike" // "not for me"
)

// The reasons he can choose for a dislike, in Telegram and on the job page.
// They are saved in feedback.reason, and docs/queries/feedback.sql counts
// them by these names: never change one.
const (
	ReasonWrongWork  = "wrong work"
	ReasonWrongLevel = "wrong level"
	ReasonWrongPlace = "wrong place"
	ReasonOther      = "other"
)

// DislikeReasons returns all of them, in the order to show.
func DislikeReasons() []string {
	return []string{ReasonWrongWork, ReasonWrongLevel, ReasonWrongPlace, ReasonOther}
}

// JoinReason makes the text of Feedback.Reason from a chosen reason and
// details in own words; each may be "":
//
//	"wrong place", "only on site"  →  "wrong place: only on site"
//	"wrong place", ""              →  "wrong place"
//	"", "only on site"             →  "only on site"
func JoinReason(reason, details string) string {
	if reason == "" || details == "" {
		return reason + details
	}
	return reason + ": " + details
}

// ErrUnknownJob means the database has no job with that id.
var ErrUnknownJob = errors.New("unknown job")

// Feedback is one answer of the owner to one job: was the alert right? It
// is one row of the feedback table. Rows are only added; the newest one of
// a job counts.
type Feedback struct {
	JobID              int64
	Verdict            string // VerdictLike or VerdictDislike
	Reason             string // one of DislikeReasons, own words from the job page, or both (JoinReason); "" = none given
	TelegramCallbackID string // Telegram's id of the tap; "" = the answer came from the job page
	CreatedAt          string // UTC RFC 3339; SaveFeedback sets it
}

// IsLike reports whether the answer is a like; else it is a dislike.
func (feedback Feedback) IsLike() bool { return feedback.Verdict == VerdictLike }

// DislikeReason returns the one of DislikeReasons that JoinReason put into
// Reason: "wrong place: only on site" → "wrong place". It is "" for a like,
// for other own words and when none was given. feedback.sql uses the same
// rule.
func (feedback Feedback) DislikeReason() string {
	if feedback.IsLike() {
		return ""
	}
	for _, reason := range DislikeReasons() {
		if feedback.Reason == reason || strings.HasPrefix(feedback.Reason, reason+": ") {
			return reason
		}
	}
	return ""
}

// SaveFeedback adds one row with the answer, given at now. A tap whose
// TelegramCallbackID is already stored adds nothing and is no error:
// Telegram can deliver it again. A job id that is not in the database is
// ErrUnknownJob.
func SaveFeedback(ctx context.Context, db *sql.DB, feedback Feedback, now time.Time) error {
	var isKnown bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE id = ?)`, feedback.JobID).Scan(&isKnown)
	if err != nil {
		return fmt.Errorf("save feedback of job %d: %w", feedback.JobID, err)
	}
	if !isKnown {
		return fmt.Errorf("save feedback of job %d: %w", feedback.JobID, ErrUnknownJob)
	}
	// Not INSERT OR IGNORE: that would also hide an unknown verdict.
	_, err = db.ExecContext(ctx, `
		INSERT INTO feedback (job_id, verdict, reason, created_at, telegram_callback_id)
		VALUES (?, ?, NULLIF(?, ''), ?, NULLIF(?, ''))
		ON CONFLICT (telegram_callback_id) DO NOTHING`,
		feedback.JobID, feedback.Verdict, feedback.Reason, now.UTC().Format(time.RFC3339), feedback.TelegramCallbackID)
	if err != nil {
		return fmt.Errorf("save feedback of job %d: %w", feedback.JobID, err)
	}
	return nil
}

// LoadNewestFeedback returns the answer of job jobID that counts, the one
// saved last, or nil when there is none yet.
func LoadNewestFeedback(ctx context.Context, db *sql.DB, jobID int64) (*Feedback, error) {
	feedback := Feedback{JobID: jobID}
	err := db.QueryRowContext(ctx, `
		SELECT verdict, COALESCE(reason, ''), COALESCE(telegram_callback_id, ''), created_at
		FROM feedback
		WHERE job_id = ?
		ORDER BY id DESC
		LIMIT 1`, jobID).Scan(&feedback.Verdict, &feedback.Reason, &feedback.TelegramCallbackID, &feedback.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load feedback of job %d: %w", jobID, err)
	}
	return &feedback, nil
}
