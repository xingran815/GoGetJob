package store

// Rules of the progress of a job (issue #72), checked here:
//
//   - The owner sets any value on any job, in any order, also back to none.
//   - Every change is one history row: from, to, when, by whom, note. The
//     same value again is a row only when it brings a note. A note alone
//     keeps the value the job has.
//   - The tool moves a job forward only, only to the values it may set, and
//     never away from a value the owner set. A note does not set a value.
//   - An unknown value or job saves nothing. A new value needs one line in
//     progressList and no migration.
//
// That a poll leaves the progress alone is checked in
// internal/poller/progress_test.go and internal/match/progress_test.go. All
// data here is made up.

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

var (
	changedAt      = time.Date(2026, 12, 19, 10, 30, 0, 0, time.FixedZone("an hour ahead of UTC", 3600))
	changedAtSaved = "2026-12-19T09:30:00Z"
)

func mustSetProgress(t *testing.T, db *sql.DB, jobID int64, to Progress, note string) {
	t.Helper()
	if err := SetProgress(t.Context(), db, jobID, to, note, changedAt); err != nil {
		t.Fatalf("SetProgress(job %d, %q): %v", jobID, to, err)
	}
}

func mustAdvanceProgress(t *testing.T, db *sql.DB, jobID int64, to Progress) {
	t.Helper()
	if err := AdvanceProgress(t.Context(), db, jobID, to, "", changedAt); err != nil {
		t.Fatalf("AdvanceProgress(job %d, %q): %v", jobID, to, err)
	}
}

// wantProgress checks the value that counts now and the history, newest first.
func wantProgress(t *testing.T, db *sql.DB, jobID int64, want Progress, wantChanges ...ProgressChange) {
	t.Helper()
	var got Progress
	err := db.QueryRow(`SELECT COALESCE((SELECT progress FROM job_progress WHERE job_id = ?), 'none')`, jobID).Scan(&got)
	if err != nil || got != want {
		t.Errorf("job %d: progress = %q, %v; want %q", jobID, got, err, want)
	}
	changes, err := LoadProgressChanges(t.Context(), db, jobID)
	if err != nil || !slices.Equal(changes, wantChanges) {
		t.Errorf("job %d: history = %+v, %v; want %+v", jobID, changes, err, wantChanges)
	}
}

// ---------------------------------------------------------------------------
// 1. The owner
// ---------------------------------------------------------------------------

func TestSetProgress_AnyValueInAnyOrder(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 2)
	wantProgress(t, db, 1, ProgressNone)

	// Backwards through all values, so down to none at the end.
	from := ProgressNone
	var changes []ProgressChange // newest first
	for _, to := range slices.Backward(AllProgress()) {
		mustSetProgress(t, db, 1, to, "")
		changes = slices.Insert(changes, 0, ProgressChange{From: from, To: to, ChangedAt: changedAtSaved, ChangedBy: ChangedByOwner})
		wantProgress(t, db, 1, to, changes...)
		from = to
	}
	if from != ProgressNone || len(changes) != 7 {
		t.Errorf("ended at %q after %d changes, want none after 7", from, len(changes))
	}
	var withoutNote int
	if err := db.QueryRow(`SELECT COUNT(*) FROM progress_changes WHERE note IS NULL`).Scan(&withoutNote); err != nil || withoutNote != 7 {
		t.Errorf("%d rows have note NULL, %v; want all 7", withoutNote, err)
	}
	wantProgress(t, db, 2, ProgressNone) // another job
}

func TestSetProgress_SameValueIsSavedOnlyWithANote(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 1)

	mustSetProgress(t, db, 1, ProgressNone, "")
	wantProgress(t, db, 1, ProgressNone)

	mustSetProgress(t, db, 1, ProgressApplied, "by mail")
	mustSetProgress(t, db, 1, ProgressApplied, "")
	mustSetProgress(t, db, 1, ProgressApplied, "call on Tuesday")
	wantProgress(t, db, 1, ProgressApplied,
		ProgressChange{From: ProgressApplied, To: ProgressApplied, ChangedAt: changedAtSaved, ChangedBy: ChangedByOwner, Note: "call on Tuesday"},
		ProgressChange{From: ProgressNone, To: ProgressApplied, ChangedAt: changedAtSaved, ChangedBy: ChangedByOwner, Note: "by mail"})
}

func TestAddProgressNote_KeepsTheValue(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 1)
	mustSetProgress(t, db, 1, ProgressOffer, "")

	for _, note := range []string{"call on Tuesday", ""} { // "" adds nothing
		if err := AddProgressNote(t.Context(), db, 1, note, changedAt); err != nil {
			t.Fatal(err)
		}
	}

	wantProgress(t, db, 1, ProgressOffer,
		ProgressChange{From: ProgressOffer, To: ProgressOffer, ChangedAt: changedAtSaved, ChangedBy: ChangedByOwner, Note: "call on Tuesday"},
		ProgressChange{From: ProgressNone, To: ProgressOffer, ChangedAt: changedAtSaved, ChangedBy: ChangedByOwner})
	if err := AddProgressNote(t.Context(), db, 99, "note", changedAt); !errors.Is(err, ErrUnknownJob) {
		t.Errorf("job 99: err = %v, want ErrUnknownJob", err)
	}
}

// ---------------------------------------------------------------------------
// 2. The tool
// ---------------------------------------------------------------------------

func TestAdvanceProgress_MovesForwardOnly(t *testing.T) {
	tests := []struct {
		name     string
		before   []Progress // set by the tool, in this order
		to       Progress
		wantMove bool
	}{
		{"one step", nil, ProgressDocumentsReady, true},
		{"over a step", nil, ProgressApplied, true},
		{"the next step", []Progress{ProgressDocumentsReady}, ProgressApplied, true},
		// --- refused ---
		{"back", []Progress{ProgressApplied}, ProgressDocumentsReady, false},
		{"back to none", []Progress{ProgressDocumentsReady}, ProgressNone, false},
		{"the same again", []Progress{ProgressApplied}, ProgressApplied, false},
		{"none to none", nil, ProgressNone, false},
		{"interviewing: only the owner sets it", []Progress{ProgressApplied}, ProgressInterviewing, false},
		{"offer: only the owner sets it", []Progress{ProgressApplied}, ProgressOffer, false},
		{"rejected: only the owner sets it", []Progress{ProgressApplied}, ProgressRejected, false},
		{"withdrawn: only the owner sets it", []Progress{ProgressApplied}, ProgressWithdrawn, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := openTestDB(t)
			addJobs(t, db, 1)
			from := ProgressNone
			for _, step := range test.before {
				mustAdvanceProgress(t, db, 1, step)
				from = step
			}
			changesBefore, err := LoadProgressChanges(t.Context(), db, 1)
			if err != nil {
				t.Fatal(err)
			}

			err = AdvanceProgress(t.Context(), db, 1, test.to, "cv-1.pdf", changedAt)

			if !test.wantMove {
				if !errors.Is(err, ErrProgressRefused) {
					t.Errorf("err = %v, want ErrProgressRefused", err)
				}
				wantProgress(t, db, 1, from, changesBefore...)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			move := ProgressChange{From: from, To: test.to, ChangedAt: changedAtSaved, ChangedBy: ChangedByTool, Note: "cv-1.pdf"}
			wantProgress(t, db, 1, test.to, slices.Insert(changesBefore, 0, move)...)
		})
	}
}

func TestAdvanceProgress_NeverOverwritesAValueSetByHand(t *testing.T) {
	for _, setByHand := range AllProgress() {
		t.Run(string(setByHand), func(t *testing.T) {
			db := openTestDB(t)
			addJobs(t, db, 1)
			mustAdvanceProgress(t, db, 1, ProgressDocumentsReady)
			mustSetProgress(t, db, 1, ProgressWithdrawn, "") // so that each value is a change
			if setByHand != ProgressWithdrawn {
				mustSetProgress(t, db, 1, setByHand, "")
			}
			changesBefore, err := LoadProgressChanges(t.Context(), db, 1)
			if err != nil {
				t.Fatal(err)
			}

			err = AdvanceProgress(t.Context(), db, 1, ProgressApplied, "", changedAt)

			if !errors.Is(err, ErrProgressRefused) {
				t.Errorf("err = %v, want ErrProgressRefused", err)
			}
			wantProgress(t, db, 1, setByHand, changesBefore...)
		})
	}
}

// After a roll back to an older binary: it cannot know what comes after.
func TestAdvanceProgress_NeverLeavesAValueItDoesNotKnow(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 1)
	mustExec(t, db, `INSERT INTO job_progress (job_id, progress, set_by) VALUES (1, 'from_a_newer_version', 'tool')`)

	if err := AdvanceProgress(t.Context(), db, 1, ProgressApplied, "", changedAt); !errors.Is(err, ErrProgressRefused) {
		t.Errorf("err = %v, want ErrProgressRefused", err)
	}
	wantProgress(t, db, 1, "from_a_newer_version")
}

// A note says something about the value, it does not set it.
func TestAdvanceProgress_GoesOnAfterANoteOfTheOwner(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 1)
	mustSetProgress(t, db, 1, ProgressNone, "looks good")
	mustAdvanceProgress(t, db, 1, ProgressDocumentsReady)
	mustSetProgress(t, db, 1, ProgressDocumentsReady, "shorten the letter")

	mustAdvanceProgress(t, db, 1, ProgressApplied)

	change := func(from, to Progress, by, note string) ProgressChange {
		return ProgressChange{From: from, To: to, ChangedAt: changedAtSaved, ChangedBy: by, Note: note}
	}
	wantProgress(t, db, 1, ProgressApplied,
		change(ProgressDocumentsReady, ProgressApplied, ChangedByTool, ""),
		change(ProgressDocumentsReady, ProgressDocumentsReady, ChangedByOwner, "shorten the letter"),
		change(ProgressNone, ProgressDocumentsReady, ChangedByTool, ""),
		change(ProgressNone, ProgressNone, ChangedByOwner, "looks good"))
}

// ---------------------------------------------------------------------------
// 3. Values
// ---------------------------------------------------------------------------

func TestProgress_UnknownValueOrJobSavesNothing(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 1)
	setters := map[string]func(jobID int64, to Progress) error{
		"SetProgress": func(jobID int64, to Progress) error {
			return SetProgress(t.Context(), db, jobID, to, "note", changedAt)
		},
		"AdvanceProgress": func(jobID int64, to Progress) error {
			return AdvanceProgress(t.Context(), db, jobID, to, "note", changedAt)
		},
	}
	for name, set := range setters {
		for _, unknown := range []Progress{"", "hired", "Applied", "documents ready"} {
			if err := set(1, unknown); !errors.Is(err, ErrUnknownProgress) {
				t.Errorf("%s(%q): err = %v, want ErrUnknownProgress", name, unknown, err)
			}
		}
		if err := set(99, ProgressApplied); !errors.Is(err, ErrUnknownJob) {
			t.Errorf("%s(job 99): err = %v, want ErrUnknownJob", name, err)
		}
	}
	for _, table := range []string{"job_progress", "progress_changes"} {
		if rows := dumpTables(t, db)[table]; len(rows) != 0 {
			t.Errorf("%s = %v, want no row", table, rows)
		}
	}
}

// One more line in progressList is enough: no migration, no table rebuild.
func TestProgress_ANewValueIsOneLine(t *testing.T) {
	const phoneScreen Progress = "phone_screen" // made up
	listBefore := progressList
	t.Cleanup(func() { progressList = listBefore })
	db := openTestDB(t)
	addJobs(t, db, 1)

	// Between applied and interviewing.
	progressList = slices.Insert(slices.Clone(progressList), 3, progressValue{phoneScreen, "phone screen", true})

	mustAdvanceProgress(t, db, 1, ProgressApplied)
	mustAdvanceProgress(t, db, 1, phoneScreen)
	mustSetProgress(t, db, 1, ProgressOffer, "")
	mustSetProgress(t, db, 1, phoneScreen, "")
	if label := phoneScreen.Label(); label != "phone screen" {
		t.Errorf("label = %q, want %q", label, "phone screen")
	}
	if want := []Progress{"none", "documents_ready", "applied", "phone_screen", "interviewing", "offer", "rejected", "withdrawn"}; !slices.Equal(AllProgress(), want) {
		t.Errorf("AllProgress() = %q, want %q", AllProgress(), want)
	}
}

// ---------------------------------------------------------------------------
// 4. Two writers, and the migration
// ---------------------------------------------------------------------------

// poll and serve are two processes: each has its own connection. No change
// may fail with "database is locked", and each one starts where the one
// before it ended.
func TestSetProgress_TwoWritersAtTheSameTime(t *testing.T) {
	const changesPerWriter = 40
	path := filepath.Join(t.TempDir(), "test.db")
	firstDB, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer firstDB.Close()
	if err := Migrate(firstDB); err != nil {
		t.Fatal(err)
	}
	addJobs(t, firstDB, 1)
	secondDB, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer secondDB.Close()

	writerErrs := make(chan error)
	for _, db := range []*sql.DB{firstDB, secondDB} {
		go func() {
			var errs []error
			for number := range changesPerWriter {
				to := AllProgress()[number%len(progressList)]
				errs = append(errs, SetProgress(t.Context(), db, 1, to, "note", changedAt))
			}
			writerErrs <- errors.Join(errs...)
		}()
	}
	for range 2 {
		if err := <-writerErrs; err != nil {
			t.Error(err)
		}
	}

	changes, err := LoadProgressChanges(t.Context(), firstDB, 1)
	if err != nil || len(changes) != 2*changesPerWriter {
		t.Fatalf("%d changes, %v; want %d", len(changes), err, 2*changesPerWriter)
	}
	for i, change := range changes[:len(changes)-1] {
		if change.From != changes[i+1].To {
			t.Errorf("a change starts at %q, but the one before it ended at %q", change.From, changes[i+1].To)
		}
	}
}

// dumpTables returns every row of every table as text, by table name.
func dumpTables(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	tables, err := queryTexts(db, `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	dump := map[string][]string{}
	for _, table := range tables {
		rows, err := queryTexts(db, `SELECT * FROM `+table+` ORDER BY rowid`)
		if err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		dump[table] = rows
	}
	return dump
}

// queryTexts returns one text per row of query: the columns, joined by "|".
func queryTexts(db *sql.DB, query string) ([]string, error) {
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var texts []string
	for rows.Next() {
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		text := fmt.Sprint(values[0])
		for _, value := range values[1:] {
			text += fmt.Sprintf("|%v", value)
		}
		texts = append(texts, text)
	}
	return texts, rows.Err()
}

// 014 on a database with a row in every table: each one stays as it is.
func TestMigrate014_KeepsEveryRow(t *testing.T) {
	db := openDBBefore(t, "migrations/014")
	addJobs(t, db, 2)
	mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at, reason) VALUES (1, 'notified', '2026-12-02T00:00:00Z', NULL), (2, 'filtered_out', '2026-12-02T00:00:00Z', 'location: made up')`)
	mustExec(t, db, `INSERT INTO scores (id, job_id, overall, categories, reasoning, model, prompt_version) VALUES (1, 1, 7.8, '{}', 'r', 'm', 'p')`)
	mustExec(t, db, `INSERT INTO score_prompts (prompt_version, system_prompt, first_used_at) VALUES ('p', 'text', '2026-12-02T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model, effort, max_tokens, duration_ms, scores_id)
		VALUES (1, '2026-12-02T00:00:00Z', 'p', 'u', 'm', 'low', 1, 1, 1)`)
	mustExec(t, db, `INSERT INTO unscored_calls (job_id, called_at) VALUES (1, '2026-12-02T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO alert_sends (job_id, sent_at, scores_id, message_text, duration_ms) VALUES (1, '2026-12-02T00:00:00Z', 1, 'text', 5)`)
	mustExec(t, db, `INSERT INTO feedback (job_id, verdict, reason, telegram_callback_id) VALUES (1, 'like', NULL, 'tap-1')`)
	mustExec(t, db, `INSERT INTO company_info (company_id, summary, fetched_at) VALUES (1, 'GPU cloud', '2026-12-02T00:00:00Z')`)
	before := dumpTables(t, db)
	for table, rows := range before {
		if len(rows) == 0 {
			t.Errorf("%s has no row: this test does not check it", table)
		}
	}

	// Not Migrate: a later migration may add a column to one of these tables.
	applyMigration(t, db, "migrations/014_progress.sql")

	after := dumpTables(t, db)
	delete(before, "schema_migrations") // gets one more row
	for table, rows := range before {
		if !reflect.DeepEqual(after[table], rows) {
			t.Errorf("%s = %v, want %v", table, after[table], rows)
		}
	}
	// 'Owner' would hide from the tool that the owner set the value.
	for _, insert := range []string{
		`INSERT INTO job_progress (job_id, progress, set_by) VALUES (1, 'applied', 'Owner')`,
		`INSERT INTO progress_changes (job_id, from_progress, to_progress, changed_at, changed_by) VALUES (1, 'none', 'applied', '2026-12-19T09:30:00Z', 'Owner')`,
	} {
		if _, err := db.Exec(insert); err == nil {
			t.Errorf("%s worked, want the CHECK to refuse it", insert)
		}
	}
	mustSetProgress(t, db, 1, ProgressApplied, "") // an old job takes a progress
	wantProgress(t, db, 1, ProgressApplied, ProgressChange{From: ProgressNone, To: ProgressApplied, ChangedAt: changedAtSaved, ChangedBy: ChangedByOwner})
}
