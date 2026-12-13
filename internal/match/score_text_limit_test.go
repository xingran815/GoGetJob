package match

// Test for issue #39, the owner's decision of 2026-12-13: every
// HTTP 400 stays systemic (it stops the run and blames no job). A job
// whose text is too long for one call would then stop every run. So the
// stage checks the length before the call:
//
//	job text over the limit → no call; an error for this job
//	                          (attempts + 1, error saved, no unscored_calls
//	                          row), the run goes on
//
// It also guards the money: one huge job text costs as much as many jobs.
// The limit is maxScoreTextLength (score_stage.go). This test only says
// that a long but real job text (50 000 characters) is sent, and one of
// 1 000 000 is not.
//
// All data here is made up.

import (
	"strings"
	"testing"
)

func TestScore_TooLongJobTextIsAJobErrorWithoutACall(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	long := addScoreJob(t, db, company, 1, scoreJob{text: str(jobTextOfLength(50_000))})
	tooLong := addScoreJob(t, db, company, 2, scoreJob{text: str(jobTextOfLength(1_000_000))})
	scorer := newFakeScorer()
	captureLog(t)
	before := getScoreStateRow(t, db, tooLong)

	runScoreStage(t, db, scorer, oneWorkerConfig(), scoreNow)

	t.Run("only the job under the limit is sent", func(t *testing.T) {
		wantCallsInOrder(t, scorer, 1)
	})

	t.Run("the too-long job: attempts + 1, error saved, still detailed", func(t *testing.T) {
		got := getScoreStateRow(t, db, tooLong)
		if !got.Error.Valid || got.Error.String == "" {
			t.Errorf("error = %v, want a text that says why the job was not sent", got.Error)
		}
		got.Error = before.Error // checked above; compare the rest
		want := before           // state and state_changed_at stay
		want.Attempts = 1
		wantScoreState(t, "the too-long job", got, want)
		if n := len(getStoredScores(t, db, tooLong)); n != 0 {
			t.Errorf("%d scores rows for the too-long job, want 0", n)
		}
	})

	t.Run("no call was made, so the cap per day counts none", func(t *testing.T) {
		var calls int
		err := db.QueryRow(`SELECT COUNT(*) FROM unscored_calls WHERE job_id = ?`, tooLong).Scan(&calls)
		if err != nil {
			t.Fatal(err)
		}
		if calls != 0 {
			t.Errorf("%d unscored_calls rows for the too-long job, want 0", calls)
		}
	})

	t.Run("the long job is scored: the run goes on", func(t *testing.T) {
		wantScoreState(t, "the long job", getScoreStateRow(t, db, long), scoredRow(scoreNow))
	})
}

// jobTextOfLength is a made-up job text of exactly n characters (ASCII, so
// also n bytes).
func jobTextOfLength(n int) string {
	const line = "Tune NCCL and InfiniBand on large GPU clusters.\n"
	return strings.Repeat(line, n/len(line)+1)[:n]
}
