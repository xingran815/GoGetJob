package match

// Rules of the progress of a job (issue #72) that the stages must keep:
//
//   - A job with progress gets no alert, and no number of the summary line
//     counts it. Back at none it gets one like any other job. Progress set
//     while the stage sends counts too.
//   - A new score leaves the progress and its history as they are.
//
// The rules of the progress itself are in internal/store/progress_test.go.
// All data here is made up.

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"gogetjob/internal/store"
)

func setProgress(t *testing.T, db *sql.DB, jobID int64, to store.Progress) {
	t.Helper()
	if err := store.SetProgress(t.Context(), db, jobID, to, "", notifyNow); err != nil {
		t.Fatal(err)
	}
}

func TestNotify_JobWithProgressIsNotSent(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	withoutProgress := addScoredJob(t, db, company, 1, notifyJob{overall: 7})
	var withProgress []int64
	for i, progress := range store.AllProgress() {
		if progress == store.ProgressNone {
			continue
		}
		jobID := addScoredJob(t, db, company, 10+i, notifyJob{overall: 9})
		setProgress(t, db, jobID, progress)
		withProgress = append(withProgress, jobID)
	}
	setProgress(t, db, addScoredJob(t, db, company, 2, notifyJob{overall: 5}), store.ProgressApplied)              // else counted as below
	setProgress(t, db, addScoredJob(t, db, company, 3, notifyJob{overall: 9, attempts: 3}), store.ProgressApplied) // else counted as stuck
	before := getScoreStateRow(t, db, withProgress[0])
	sender := newFakeSender()
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, withoutProgress)
	wantNotifySummary(t, logOutput, notifySummary{sent: 1})
	wantScoreState(t, "job with progress", getScoreStateRow(t, db, withProgress[0]), before)

	// A wrong click, undone: the next run sends the alert.
	setProgress(t, db, withProgress[0], store.ProgressNone)
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)
	wantSendsInOrder(t, sender, withoutProgress, withProgress[0])
}

func TestNotify_ProgressSetDuringTheRunStopsTheAlert(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	first := addScoredJob(t, db, company, 1, notifyJob{overall: 7})
	second := addScoredJob(t, db, company, 2, notifyJob{overall: 8})
	third := addScoredJob(t, db, company, 3, notifyJob{overall: 9})
	before := getScoreStateRow(t, db, second)
	sender := newFakeSender()
	sender.duringSend = func(_ context.Context, alert testAlert) {
		if alert.JobID == first {
			setProgress(t, db, second, store.ProgressApplied)
		}
	}
	logOutput := captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	wantSendsInOrder(t, sender, first, third)
	wantNotifySummary(t, logOutput, notifySummary{sent: 2})
	wantScoreState(t, "job with progress", getScoreStateRow(t, db, second), before)
}

func TestScore_NewScoreLeavesTheProgress(t *testing.T) {
	db := newTestDB(t)
	jobID := addScoreJob(t, db, addScoreCompany(t, db), 1, scoreJob{})
	setProgress(t, db, jobID, store.ProgressApplied)
	before := loadProgressRows(t, db, jobID)
	captureLog(t)

	runScoreStage(t, db, newFakeScorer(), defaultScoreConfig(), notifyNow)

	if state := getScoreStateRow(t, db, jobID).State; state != "scored" {
		t.Fatalf("state = %q, want scored: else this test checks nothing", state)
	}
	if after := loadProgressRows(t, db, jobID); !reflect.DeepEqual(after, before) {
		t.Errorf("progress = %+v, want %+v", after, before)
	}
}

// progressRows is what the database holds about the progress of one job.
type progressRows struct {
	current store.Progress
	setBy   string
	changes []store.ProgressChange
}

func loadProgressRows(t *testing.T, db *sql.DB, jobID int64) progressRows {
	t.Helper()
	var rows progressRows
	err := db.QueryRow(`SELECT progress, set_by FROM job_progress WHERE job_id = ?`, jobID).Scan(&rows.current, &rows.setBy)
	if err != nil {
		t.Fatal(err)
	}
	if rows.changes, err = store.LoadProgressChanges(t.Context(), db, jobID); err != nil {
		t.Fatal(err)
	}
	return rows
}
