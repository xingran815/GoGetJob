package store

// The progress of a job (issue #72): the track after the alert, next to
// applications.state. The rules and their tests are in progress_test.go.
//
//	none ─▶ documents ready ─▶ applied ─▶ interviewing ─▶ offer
//	               └──────────────┴────────────┴─▶ rejected / withdrawn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Progress is how far the owner is with a job, as the database stores it.
type Progress string

const (
	ProgressNone           Progress = "none"            // nothing done yet: the start value
	ProgressDocumentsReady Progress = "documents_ready" // CV and cover letter for this job exist
	ProgressApplied        Progress = "applied"         // the application is sent
	ProgressInterviewing   Progress = "interviewing"    // at least one interview
	ProgressOffer          Progress = "offer"           // the company made an offer
	ProgressRejected       Progress = "rejected"        // the company said no
	ProgressWithdrawn      Progress = "withdrawn"       // the owner stopped
)

// progressValue is one value the tool knows.
type progressValue struct {
	Progress   Progress
	Label      string // how a reader sees it
	ToolMaySet bool   // AdvanceProgress may set it; the owner may set every value
}

// progressList holds every value, in the order of the menu; forward means
// down this list. A new value is one more line here: the database takes any
// text. Never change the stored text of a line: old rows keep it.
var progressList = []progressValue{
	{ProgressNone, "–", false},
	{ProgressDocumentsReady, "documents ready", true},
	{ProgressApplied, "applied", true},
	{ProgressInterviewing, "interviewing", false},
	{ProgressOffer, "offer", false},
	{ProgressRejected, "rejected", false},
	{ProgressWithdrawn, "withdrawn", false},
}

// AllProgress returns every value, in the order of the menu.
func AllProgress() []Progress {
	var all []Progress
	for _, value := range progressList {
		all = append(all, value.Progress)
	}
	return all
}

// position returns the place of progress in progressList, -1 when the list
// does not have it.
func (progress Progress) position() int {
	return slices.IndexFunc(progressList, func(value progressValue) bool { return value.Progress == progress })
}

// Label is the text a reader sees: "documents ready", "–" for none. A value
// that a newer version of the tool saved comes out as stored.
func (progress Progress) Label() string {
	if position := progress.position(); position >= 0 {
		return progressList[position].Label
	}
	return string(progress)
}

// The two values of job_progress.set_by and progress_changes.changed_by.
const (
	ChangedByOwner = "owner" // by hand, on a page
	ChangedByTool  = "tool"  // by a later phase
)

// ProgressChange is one progress_changes row.
type ProgressChange struct {
	From      Progress
	To        Progress // equal to From: the owner only added a note
	ChangedAt string   // UTC RFC 3339
	ChangedBy string   // ChangedByOwner or ChangedByTool
	Note      string   // "call on Tuesday"; "" = none
}

// IsByOwner reports whether the owner made the change; else the tool did.
func (change ProgressChange) IsByOwner() bool { return change.ChangedBy == ChangedByOwner }

var (
	// ErrUnknownProgress means the value is not in progressList.
	ErrUnknownProgress = errors.New("unknown progress")
	// ErrProgressRefused means AdvanceProgress may not make this change; the
	// error's text says why. Nothing was saved.
	ErrProgressRefused = errors.New("progress change refused")
)

// SetProgress saves what the owner chose at now: any value, from any other.
// The same value again is saved only with a note. An unknown value is
// ErrUnknownProgress, an unknown job ErrUnknownJob.
func SetProgress(ctx context.Context, db *sql.DB, jobID int64, to Progress, note string, now time.Time) error {
	if to.position() < 0 {
		return fmt.Errorf("set progress of job %d: %w %q", jobID, ErrUnknownProgress, to)
	}
	return changeProgress(ctx, db, jobID, to, ChangedByOwner, note, now)
}

// AddProgressNote saves a note of the owner and keeps the value the job has,
// whatever it is by now. "" adds nothing. An unknown job is ErrUnknownJob.
func AddProgressNote(ctx context.Context, db *sql.DB, jobID int64, note string, now time.Time) error {
	return changeProgress(ctx, db, jobID, keepProgress, ChangedByOwner, note, now)
}

// AdvanceProgress is how the tool itself sets a progress (Phases 4 and 5).
// It only moves a job forward, only to a value with ToolMaySet, and never
// away from a value the owner set by hand, also when that is none. Else the
// error is ErrProgressRefused. Errors of SetProgress apply too.
func AdvanceProgress(ctx context.Context, db *sql.DB, jobID int64, to Progress, note string, now time.Time) error {
	if to.position() < 0 {
		return fmt.Errorf("advance progress of job %d: %w %q", jobID, ErrUnknownProgress, to)
	}
	return changeProgress(ctx, db, jobID, to, ChangedByTool, note, now)
}

// keepProgress tells changeProgress to keep the value the job has.
const keepProgress Progress = ""

// changeProgress saves one change in one transaction: the value that counts
// and its history row.
func changeProgress(ctx context.Context, db *sql.DB, jobID int64, to Progress, changedBy, note string, now time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("change progress of job %d: %w", jobID, err)
	}
	defer tx.Rollback() // undoes everything on an early return; no-op after Commit

	from, setBy, err := lockProgress(ctx, tx, jobID)
	if err != nil {
		return fmt.Errorf("change progress of job %d: %w", jobID, err)
	}
	if changedBy == ChangedByTool {
		if err := checkToolMayChange(from, setBy, to); err != nil {
			return fmt.Errorf("change progress of job %d: %w", jobID, err)
		}
	}
	if to == keepProgress {
		to = from
	}
	if to == from && note == "" {
		return nil
	}

	change := ProgressChange{From: from, To: to, ChangedAt: now.UTC().Format(time.RFC3339), ChangedBy: changedBy, Note: note}
	if err := saveProgressChange(ctx, tx, jobID, change); err != nil {
		return fmt.Errorf("change progress of job %d: %w", jobID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("change progress of job %d: %w", jobID, err)
	}
	return nil
}

// lockProgress returns the value of job jobID and who set it. Until tx ends,
// no other process can change it.
func lockProgress(ctx context.Context, tx *sql.Tx, jobID int64) (progress Progress, setBy string, err error) {
	// First a write, then the read: a transaction that starts with a read
	// fails at its first write when another process has saved something in
	// between. The write gives a job without a row the start value.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO job_progress (job_id, progress, set_by)
		SELECT id, ?, ? FROM jobs WHERE id = ?
		ON CONFLICT (job_id) DO NOTHING`,
		ProgressNone, ChangedByTool, jobID); err != nil {
		return "", "", err
	}
	err = tx.QueryRowContext(ctx, `SELECT progress, set_by FROM job_progress WHERE job_id = ?`, jobID).Scan(&progress, &setBy)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrUnknownJob
	}
	return progress, setBy, err
}

// checkToolMayChange holds the rules of AdvanceProgress for a job that is at
// from, set by setBy.
func checkToolMayChange(from Progress, setBy string, to Progress) error {
	switch {
	case setBy == ChangedByOwner:
		return fmt.Errorf("%w: the owner set %q by hand", ErrProgressRefused, from)
	case !progressList[to.position()].ToolMaySet:
		return fmt.Errorf("%w: only the owner sets %q", ErrProgressRefused, to)
	case from.position() < 0, to.position() <= from.position(): // < 0: a newer version of the tool saved it
		return fmt.Errorf("%w: %q to %q is not forward", ErrProgressRefused, from, to)
	}
	return nil
}

// saveProgressChange writes change to both tables. A note alone leaves set_by
// as it is.
func saveProgressChange(ctx context.Context, tx *sql.Tx, jobID int64, change ProgressChange) error {
	if change.To != change.From {
		if _, err := tx.ExecContext(ctx, `
			UPDATE job_progress
			SET progress = ?, set_by = ?
			WHERE job_id = ?`, change.To, change.ChangedBy, jobID); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO progress_changes (job_id, from_progress, to_progress, changed_at, changed_by, note)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''))`,
		jobID, change.From, change.To, change.ChangedAt, change.ChangedBy, change.Note)
	return err
}

// LoadProgressChanges returns the history of job jobID, the change saved
// last first.
func LoadProgressChanges(ctx context.Context, db *sql.DB, jobID int64) ([]ProgressChange, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT from_progress, to_progress, changed_at, changed_by, COALESCE(note, '')
		FROM progress_changes
		WHERE job_id = ?
		ORDER BY id DESC`, jobID)
	if err != nil {
		return nil, fmt.Errorf("load progress changes of job %d: %w", jobID, err)
	}
	defer rows.Close()

	var changes []ProgressChange
	for rows.Next() {
		var change ProgressChange
		if err := rows.Scan(&change.From, &change.To, &change.ChangedAt, &change.ChangedBy, &change.Note); err != nil {
			return nil, fmt.Errorf("load progress changes of job %d: scan: %w", jobID, err)
		}
		changes = append(changes, change)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load progress changes of job %d: %w", jobID, err)
	}
	return changes, nil
}
