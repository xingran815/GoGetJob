package poller

import (
	"reflect"
	"testing"

	"gogetjob/internal/store"
)

// The progress of a job (issue #72) belongs to the owner: a changed posting,
// the delisting, the return of the job and a company switched off leave it
// and its history alone.
func TestRun_LeavesTheProgress(t *testing.T) {
	db := newTestDB(t)
	acme := addCompany(t, db, "acme", "greenhouse", true)
	src := newFakeSource()
	src.set("acme", job("1", "Engineer"))
	run(t, db, src, t1)
	var jobID int64
	if err := db.QueryRow(`SELECT id FROM jobs`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetProgress(t.Context(), db, jobID, store.ProgressApplied, "made up", t1); err != nil {
		t.Fatal(err)
	}
	wantSameProgress := func(after string) {
		t.Helper()
		var progress, setBy string
		if err := db.QueryRow(`SELECT progress, set_by FROM job_progress WHERE job_id = ?`, jobID).Scan(&progress, &setBy); err != nil {
			t.Fatal(err)
		}
		changes, err := store.LoadProgressChanges(t.Context(), db, jobID)
		want := []store.ProgressChange{{From: store.ProgressNone, To: store.ProgressApplied, ChangedAt: ts(t1), ChangedBy: store.ChangedByOwner, Note: "made up"}}
		if progress != "applied" || setBy != "owner" || err != nil || !reflect.DeepEqual(changes, want) {
			t.Errorf("after %s: progress %q set by %q, history %+v, %v; want applied by the owner and %+v", after, progress, setBy, changes, err, want)
		}
	}

	src.set("acme", job("1", "Senior Engineer"))
	run(t, db, src, t2)
	if title := getJob(t, db, acme, "1").Title; title != "Senior Engineer" {
		t.Fatalf("title = %q: the change was not saved", title)
	}
	wantSameProgress("a changed posting")

	src.set("acme")
	run(t, db, src, t3)
	if !getJob(t, db, acme, "1").DelistedAt.Valid {
		t.Fatal("the job was not delisted")
	}
	wantSameProgress("the delisting")

	src.set("acme", job("1", "Senior Engineer"))
	run(t, db, src, t3.Add(t3.Sub(t2)))
	wantSameProgress("the return")

	if _, err := store.DeactivateCompany(t.Context(), db, acme, t3); err != nil {
		t.Fatal(err)
	}
	wantSameProgress("company deactivate")
}
