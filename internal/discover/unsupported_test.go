package discover

// Rules of the boards without a client in a run (issue #104):
//   - At the start, one whose address is a board address by now, or whose system
//     is a known ATS, becomes new and is vetted in the same run.
//   - One whose board is a candidate or a company already stays.
//   - All others are never vetted and never added, and the owner is not asked.

import (
	"maps"
	"strings"
	"testing"

	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

func TestRun_AnUnsupportedBoardWithAClientNowIsMovedAndVetted(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/known")
	mustExec(t, db, `INSERT INTO companies (name, ats, ats_slug) VALUES ('Followed', 'lever', 'followed')`)
	for _, row := range []struct{ system, address string }{
		{"lever.co", "https://jobs.lever.co/address-matches/17"},
		{"lever", "ats-matches"},
		{"custom", "https://jobs.lever.co/known"},
		{"lever.co", "https://jobs.lever.co/followed"},
		{"lever.co", "https://jobs.lever.co/"},
		{"example-ats.test", "https://jobs.example-ats.test/example-co"},
		{"custom", "https://www.example.com/careers"},
	} {
		board := store.NewCandidate{ATS: row.system, Slug: row.address, Website: "https://www.example.com/", Source: "manual", IsUnsupported: true}
		if _, err := store.AddCandidate(t.Context(), db, board, runNow); err != nil {
			t.Fatal(err)
		}
	}
	lever := &fakeATS{titles: map[string][]string{"address-matches": {"Zorb one", "Zorb two"}}}
	logged := captureLog(t)
	cfg := addingConfig(map[string]source.Source{"lever": lever})

	summary := mustRun(t, t.Context(), db, cfg, runNow)

	want := map[string]string{
		"lever/known":                                               "no_match",
		"lever/address-matches":                                     "added", // approved and added in this run
		"lever/ats-matches":                                         "no_match",
		"custom/https://jobs.lever.co/known":                        "unsupported",
		"lever.co/https://jobs.lever.co/followed":                   "unsupported",
		"lever.co/https://jobs.lever.co/":                           "unsupported",
		"example-ats.test/https://jobs.example-ats.test/example-co": "unsupported",
		"custom/https://www.example.com/careers":                    "unsupported",
	}
	if got := candidateStatuses(t, db); !maps.Equal(got, want) {
		t.Errorf("candidates = %v\n want %v", got, want)
	}
	if summary.Vetted != 3 || len(lever.slugs()) != 3 {
		t.Errorf("summary %v, requests for %q; want 3 boards vetted, with one request each", summary, lever.slugs())
	}
	if wantLine := "discover: 2 unsupported boards have a client now and are new; 2 stay,"; !strings.Contains(logged.String(), wantLine) {
		t.Errorf("log = %s\n want %q in it", logged, wantLine)
	}
}

func TestRun_AnUnsupportedBoardIsNeverVettedAndNeverAdded(t *testing.T) {
	db := newTestDB(t)
	board := store.NewCandidate{ATS: "example-ats.test", Slug: "https://jobs.example-ats.test/example-co", Website: "https://www.example.com/", Source: "manual", IsUnsupported: true}
	if _, err := store.AddCandidate(t.Context(), db, board, runNow); err != nil {
		t.Fatal(err)
	}
	// As good as a row can look: many passes, and a date that has come.
	mustExec(t, db, `UPDATE candidates SET passes = 99, next_vet_at = found_at`)
	// Even a client with the same name as the system gets no request for an address.
	client := &fakeATS{}
	logged := captureLog(t)
	messenger := &fakeMessenger{}
	cfg := messagingConfig(messenger)
	cfg.Vet.Sources = map[string]source.Source{"example-ats.test": client}

	summary := mustRun(t, t.Context(), db, cfg, runNow)

	if summary != (Summary{}) || len(client.slugs()) != 0 || len(companyBoards(t, db)) != 0 || len(messenger.questions) != 0 {
		t.Errorf("summary %v, requests %q, companies %q, questions %q; want nothing done", summary, client.slugs(), companyBoards(t, db), messenger.questions)
	}
	if got := candidateStatuses(t, db)["example-ats.test/"+board.Slug]; got != "unsupported" {
		t.Errorf("status = %q, want unsupported", got)
	}
	if strings.Contains(logged.String(), "have a client now") {
		t.Errorf("log = %s\n want no line about moved boards", logged)
	}
}

func TestRun_AnErrorOfTheMoveStopsTheRun(t *testing.T) {
	db := newTestDB(t)
	board := store.NewCandidate{ATS: "lever.co", Slug: "https://jobs.lever.co/example-co", Source: "manual", IsUnsupported: true}
	if _, err := store.AddCandidate(t.Context(), db, board, runNow); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TRIGGER refuse BEFORE UPDATE ON candidates BEGIN SELECT RAISE(ABORT, 'disk is full'); END`)
	if _, err := Run(t.Context(), db, testConfig(nil), runNow); err == nil || !strings.Contains(err.Error(), "disk is full") {
		t.Errorf("err = %v, want the database error", err)
	}
}
