package match

// The debug run of the notify stage (issue #59): `gogetjob notify -job N`
// shows the alert one job would get, without a send. The rules and their
// tests are at the top of alert_sends_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
)

// RunNotifyDebug builds the alert for job jobID from its newest scores
// row, whatever the job's state, and prints to out the scores row's id and
// what describeAlert writes about it (telegram.DescribeAlert in gogetjob).
// It sends nothing and writes nothing. Of cfg it uses TopOverall and BaseURL.
// It shows this posting alone, not the other cities of the job (#68).
//
// An unknown job id is an error, and so is a job without a scores row.
func RunNotifyDebug(ctx context.Context, db *sql.DB, jobID int64, cfg NotifyConfig, describeAlert func(Alert) string, out io.Writer) error {
	scoresID, err := findNewestScoresID(ctx, db, jobID)
	if err != nil {
		return err
	}
	alert, err := loadAlert(ctx, db, jobID, scoresID, cfg)
	if err != nil {
		return err
	}

	printField(out, "job", fmt.Sprint(jobID))
	printField(out, "scores row", fmt.Sprint(scoresID))
	printPart(out, "message", describeAlert(alert))
	fmt.Fprintln(out, "\nnothing sent, nothing saved")
	return nil
}

// findNewestScoresID returns the id of the job's newest scores row (the
// highest, as newestScoreJoin). An unknown job and a job without a scores
// row are errors that say which.
func findNewestScoresID(ctx context.Context, db *sql.DB, jobID int64) (scoresID int64, err error) {
	var newest sql.NullInt64 // NULL = the job has no scores row
	err = db.QueryRowContext(ctx, `
		SELECT (SELECT MAX(s.id) FROM scores s WHERE s.job_id = j.id)
		FROM jobs j
		WHERE j.id = ?`, jobID).Scan(&newest)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("notify: job %d not found", jobID)
	}
	if err != nil {
		return 0, fmt.Errorf("notify: find scores row of job %d: %w", jobID, err)
	}
	if !newest.Valid {
		return 0, fmt.Errorf("notify: job %d has no scores row: the scoring stage has not scored it", jobID)
	}
	return newest.Int64, nil
}

// loadAlert reads the alert of job jobID built from scores row scoresID,
// the same columns the notify stage reads (alertColumns).
func loadAlert(ctx context.Context, db *sql.DB, jobID, scoresID int64, cfg NotifyConfig) (Alert, error) {
	var alert Alert
	var categoriesJSON string
	err := db.QueryRowContext(ctx, `
		SELECT `+alertColumns+`
		FROM jobs j
		JOIN companies c ON c.id = j.company_id
		JOIN scores s    ON s.id = ?
		WHERE j.id = ?`, scoresID, jobID).Scan(alertFields(&alert, &categoriesJSON)...)
	if err != nil {
		return Alert{}, fmt.Errorf("notify: load alert of job %d: %w", jobID, err)
	}
	if err := completeAlert(&alert, categoriesJSON, cfg); err != nil {
		return Alert{}, fmt.Errorf("notify: load alert: %w", err)
	}
	return alert, nil
}
