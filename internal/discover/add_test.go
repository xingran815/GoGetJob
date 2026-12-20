package discover

// Rules of the last step of a run, the add of approved boards to the company
// list (issue #101), checked here:
//   - Most passes first, then found first.
//   - At most MaxAddsPerDay per calendar day in UTC. The day is that of the
//     add, not of the start of the run. The rest waits.
//   - None while more than MaxBacklog listed jobs wait (kept or detailed).
//   - None of an ATS that had a 429 in this run.
//   - The company and the candidate change together, or not at all. One board
//     that cannot be added does not hold up the next one.
//   - A board that is a company already is linked to it and counts for no day.
//   - NoAdd changes nothing, and a stopped run adds nothing.
//   - The log says why boards wait.
//
// All boards are made up.

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// addingConfig is a run that adds boards; without sources it asks no board.
func addingConfig(sources map[string]source.Source) Config {
	cfg := testConfig(sources)
	cfg.MaxAddsPerDay, cfg.MaxBacklog = 15, 500
	return cfg
}

func mustExec(t *testing.T, db *sql.DB, statement string, args ...any) {
	t.Helper()
	if _, err := db.Exec(statement, args...); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

// addApproved adds boards like "lever/acme" that a vet approved with this many
// passes.
func addApproved(t *testing.T, db *sql.DB, passes int, boards ...string) {
	t.Helper()
	addCandidates(t, db, boards...)
	for _, board := range boards {
		mustExec(t, db, `UPDATE candidates SET status = 'approved', passes = ? WHERE ats || '/' || slug = ?`, passes, board)
	}
}

// numberedBoards returns count boards: "lever/co-01", "lever/co-02", ...
func numberedBoards(count int) []string {
	var boards []string
	for i := range count {
		boards = append(boards, fmt.Sprintf("lever/co-%02d", i+1))
	}
	return boards
}

// companyBoards returns the boards in the company list as "ats/slug", in the
// order they were added.
func companyBoards(t *testing.T, db *sql.DB) []string {
	t.Helper()
	companies, err := store.ListCompanies(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	var boards []string
	for _, company := range companies {
		boards = append(boards, company.ATS+"/"+company.Slug)
	}
	return boards
}

// addJobs adds count jobs in the given state; delistedAt nil = still listed.
func addJobs(t *testing.T, db *sql.DB, count int, state string, delistedAt any) {
	t.Helper()
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1000, 'Old Co', 'ashby', 'old-co') ON CONFLICT DO NOTHING`)
	for range count {
		mustExec(t, db, `INSERT INTO jobs (company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at, delisted_at)
			SELECT 1000, 'job-' || COUNT(*), 't', 'u', 'h', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z', ? FROM jobs`, delistedAt)
		mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at) SELECT MAX(id), ?, '2026-12-01T00:00:00Z' FROM jobs`, state)
	}
}

// ---------------------------------------------------------------------------
// 1. The order, and the limit per day
// ---------------------------------------------------------------------------

func TestAdd_MostPassesFirstThenOldest(t *testing.T) {
	db := newTestDB(t)
	addApproved(t, db, 5, "ashby/five-second", "lever/five-first")
	mustExec(t, db, `UPDATE candidates SET found_at = '2026-12-01T00:00:00Z' WHERE slug = 'five-first'`)
	addApproved(t, db, 9, "lever/nine")
	mustExec(t, db, `UPDATE candidates SET name = 'Nine GmbH' WHERE slug = 'nine'`)

	summary := mustRun(t, t.Context(), db, addingConfig(nil), runNow)

	if got, want := companyBoards(t, db), []string{"lever/nine", "lever/five-first", "ashby/five-second"}; !slices.Equal(got, want) {
		t.Errorf("added %q, want %q", got, want)
	}
	if summary.Added != 3 || summary.Waiting != 0 {
		t.Errorf("summary = %v, want added=3 waiting=0", summary)
	}
	companies, err := store.ListCompanies(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if companies[0].Name != "Nine GmbH" || companies[1].Name != "five-first" || !companies[0].Active {
		t.Errorf("companies = %+v, want the name, or the slug without one, and both on", companies[:2])
	}
}

// Two runs on one day share the limit, and the next day has its own.
func TestAdd_The16thBoardOfADayWaitsForTheNextDay(t *testing.T) {
	logOutput := captureLog(t)
	db := newTestDB(t)
	boards := numberedBoards(16)
	addApproved(t, db, 5, boards[0])
	addApproved(t, db, 7, boards[1:]...)
	lastBoard, firstOfDay := boards[0], boards[1:]

	for _, run := range []struct {
		now                    time.Time
		wantAdded, wantWaiting int
		wantCompanies          []string
	}{
		{time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), 15, 1, firstOfDay},
		{time.Date(2026, 12, 20, 23, 59, 0, 0, time.UTC), 0, 1, firstOfDay},
		// 00:30 on the 21st in this zone is still the 20th in UTC.
		{time.Date(2026, 12, 21, 0, 30, 0, 0, time.FixedZone("an hour ahead of UTC", 3600)), 0, 1, firstOfDay},
		{time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), 1, 0, append(slices.Clone(firstOfDay), lastBoard)},
	} {
		summary := mustRun(t, t.Context(), db, addingConfig(nil), run.now)
		if summary.Added != run.wantAdded || summary.Waiting != run.wantWaiting {
			t.Errorf("run at %v: %v, want added=%d waiting=%d", run.now, summary, run.wantAdded, run.wantWaiting)
		}
		if got := companyBoards(t, db); !slices.Equal(got, run.wantCompanies) {
			t.Errorf("run at %v: companies %q, want %q", run.now, got, run.wantCompanies)
		}
	}
	if want := "discover: 1 approved boards wait: 15 added today\n"; !strings.Contains(logOutput.String(), want) {
		t.Errorf("the log does not say %q:\n%s", want, logOutput)
	}
}

// The run starts at 23:00, and its one vet takes 2 hours.
func TestAdd_ALongRunCountsForTheDayOfTheAdd(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/slow")
	synctest.Test(t, func(t *testing.T) {
		lever := &fakeATS{answerTime: 2 * time.Hour, titles: map[string][]string{"slow": {"Zorb Lead", "Zorb Engineer"}}}

		summary := mustRun(t, t.Context(), db, addingConfig(map[string]source.Source{"lever": lever}), time.Date(2026, 12, 20, 23, 0, 0, 0, time.UTC))

		if summary.Approved != 1 || summary.Added != 1 {
			t.Errorf("summary = %v, want the board approved and added in one run", summary)
		}
	})
	candidate, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil || !strings.HasPrefix(candidate.AddedAt, "2026-12-21T01:00:") {
		t.Errorf("added at %q, %v; want 2 hours after the start", candidate.AddedAt, err)
	}
}

// The owner decided yesterday: his decision keeps its time, and the board
// counts for the day of the add.
func TestAdd_ABoardTheOwnerApprovedIsAddedLikeTheOthers(t *testing.T) {
	db := newTestDB(t)
	addApproved(t, db, 2, "lever/asked")
	addApproved(t, db, 5, "lever/strong", "lever/third")
	mustExec(t, db, `UPDATE candidates SET status = 'ask' WHERE slug = 'asked'`)
	if err := store.ApproveCandidate(t.Context(), db, 1, runNow.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE candidates SET passes = 1 WHERE slug = 'third'`)
	cfg := addingConfig(nil)
	cfg.MaxAddsPerDay = 2

	mustRun(t, t.Context(), db, cfg, runNow)
	if again := mustRun(t, t.Context(), db, cfg, runNow.Add(time.Hour)); again.Added != 0 {
		t.Errorf("the second run of the day: %v, want added=0", again)
	}

	if got, want := companyBoards(t, db), []string{"lever/strong", "lever/asked"}; !slices.Equal(got, want) {
		t.Errorf("companies = %q, want %q", got, want)
	}
	asked, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil || asked.Status != store.CandidateAdded || asked.CompanyID != 2 ||
		asked.DecidedAt != "2026-12-19T10:00:00Z" || !strings.HasPrefix(asked.AddedAt, "2026-12-20T10:00:") {
		t.Errorf("candidate = %+v, %v; want it added today as company 2, decided yesterday", asked, err)
	}
}

// ---------------------------------------------------------------------------
// 2. The backlog, and a 429
// ---------------------------------------------------------------------------

func TestAdd_NoBoardWhileTheBacklogIsAboveTheLimit(t *testing.T) {
	const delistedAt = "2026-12-10T00:00:00Z"
	for _, test := range []struct {
		name     string
		addJobs  func(t *testing.T, db *sql.DB)
		wantLine string // "" = the board is added
	}{
		{"as many as the limit", func(t *testing.T, db *sql.DB) {
			addJobs(t, db, 2, "kept", nil)
			addJobs(t, db, 1, "detailed", nil)
		}, ""},
		{"one more, in both states", func(t *testing.T, db *sql.DB) {
			addJobs(t, db, 2, "kept", nil)
			addJobs(t, db, 2, "detailed", nil)
		}, "discover: 1 approved boards wait: backlog of 4 jobs\n"},
		{"delisted jobs do not count", func(t *testing.T, db *sql.DB) {
			addJobs(t, db, 3, "kept", nil)
			addJobs(t, db, 5, "kept", delistedAt)
			addJobs(t, db, 5, "detailed", delistedAt)
		}, ""},
		{"jobs that wait for neither stage do not count", func(t *testing.T, db *sql.DB) {
			for _, state := range []string{"new", "filtered_out", "scored", "notified"} {
				addJobs(t, db, 5, state, nil)
			}
		}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			logOutput := captureLog(t)
			db := newTestDB(t)
			addApproved(t, db, 5, "lever/a")
			test.addJobs(t, db)
			cfg := addingConfig(nil)
			cfg.MaxBacklog = 3

			summary := mustRun(t, t.Context(), db, cfg, runNow)

			if isAdded := slices.Contains(companyBoards(t, db), "lever/a"); isAdded != (test.wantLine == "") || summary.Added+summary.Waiting != 1 || (summary.Added == 1) != isAdded {
				t.Errorf("added = %v, summary = %v; want added = %v", isAdded, summary, test.wantLine == "")
			}
			if !strings.Contains(logOutput.String(), test.wantLine) {
				t.Errorf("the log does not say %q:\n%s", test.wantLine, logOutput)
			}
		})
	}
}

// One Workday tenant answers 429. The other one would still be asked in this
// run, but no board of the ATS is added; the next run adds them.
func TestAdd_NoBoardOfAnATSWithA429InThisRun(t *testing.T) {
	logOutput := captureLog(t)
	db := newTestDB(t)
	addApproved(t, db, 9, "workday/acme/one", "workday/globex/one")
	addApproved(t, db, 5, "lever/a")
	addCandidates(t, db, "workday/acme/busy")
	workday := &hostPerBoardATS{fakeATS{errs: map[string]error{"acme/busy": errRateLimited}}}
	cfg := addingConfig(map[string]source.Source{"workday": workday})

	summary := mustRun(t, t.Context(), db, cfg, runNow)
	if got, want := companyBoards(t, db), []string{"lever/a"}; !slices.Equal(got, want) || summary.Added != 1 || summary.Waiting != 2 {
		t.Errorf("companies = %q, %v; want %q, added=1 waiting=2", got, summary, want)
	}
	if want := "discover: 2 approved boards wait: workday answered 429 in this run\n"; !strings.Contains(logOutput.String(), want) {
		t.Errorf("the log does not say %q:\n%s", want, logOutput)
	}

	if summary := mustRun(t, t.Context(), db, cfg, runNow.Add(time.Hour)); summary.Added != 2 {
		t.Errorf("the next run: %v, want added=2", summary)
	}
}

// ---------------------------------------------------------------------------
// 3. Boards that cannot be added, or are companies already
// ---------------------------------------------------------------------------

// The client refuses the slug of the first board, the database the change of
// the second candidate, after its company row was written.
func TestAdd_AFailedAddLeavesTheCandidateApproved(t *testing.T) {
	logOutput := captureLog(t)
	db := newTestDB(t)
	addApproved(t, db, 9, "workday/no-site")
	addApproved(t, db, 7, "lever/good")
	addApproved(t, db, 5, "lever/broken", "lever/after-broken")
	mustExec(t, db, `CREATE TRIGGER break_one BEFORE UPDATE ON candidates WHEN NEW.slug = 'broken' AND NEW.status = 'added'
		BEGIN SELECT RAISE(ABORT, 'made-up failure'); END`)
	cfg := addingConfig(map[string]source.Source{"workday": source.NewWorkday(nil, 0, nil)})

	summary, err := Run(t.Context(), db, cfg, runNow)

	if err == nil || !strings.Contains(err.Error(), "made-up failure") {
		t.Errorf("err = %v, want the database error", err)
	}
	if got, want := companyBoards(t, db), []string{"lever/good"}; !slices.Equal(got, want) {
		t.Errorf("companies = %q, want %q", got, want)
	}
	want := map[string]string{"workday/no-site": "approved", "lever/good": "added", "lever/broken": "approved", "lever/after-broken": "approved"}
	if got := candidateStatuses(t, db); !reflect.DeepEqual(got, want) {
		t.Errorf("statuses = %v, want %v", got, want)
	}
	if summary.Added != 1 || summary.Waiting != 3 {
		t.Errorf("summary = %v, want added=1 waiting=3", summary)
	}
	if want := `discover: workday "no-site" cannot be added: `; !strings.Contains(logOutput.String(), want) {
		t.Errorf("the log does not say %q:\n%s", want, logOutput)
	}
}

func TestAdd_ABoardThatIsACompanyAlreadyIsLinkedAndCountsForNoDay(t *testing.T) {
	db := newTestDB(t)
	addApproved(t, db, 9, "lever/by-hand")
	addApproved(t, db, 5, "lever/a", "lever/b")
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug, active) VALUES (7, 'By Hand', 'lever', 'by-hand', 0)`)
	cfg := addingConfig(nil)
	cfg.MaxAddsPerDay = 1

	summary := mustRun(t, t.Context(), db, cfg, runNow)

	if got, want := companyBoards(t, db), []string{"lever/by-hand", "lever/a"}; !slices.Equal(got, want) || summary.Added != 1 || summary.Waiting != 1 {
		t.Errorf("companies = %q, %v; want %q, added=1 waiting=1", got, summary, want)
	}
	linked, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil || linked.Status != store.CandidateAdded || linked.CompanyID != 7 || linked.AddedAt != "" {
		t.Errorf("candidate = %+v, %v; want it added as company 7 without added_at", linked, err)
	}
}

// While the first board is added, the owner adds the second one by hand and
// skips the third one.
func TestAdd_ABoardThatChangedSinceTheLoadIsPassedOver(t *testing.T) {
	db := newTestDB(t)
	addApproved(t, db, 5, "lever/a", "lever/by-hand", "lever/skipped", "lever/b")
	mustExec(t, db, `CREATE TRIGGER owner_acts AFTER INSERT ON companies WHEN NEW.ats_slug = 'a'
		BEGIN
		  INSERT INTO companies (name, ats, ats_slug) VALUES ('By Hand', 'lever', 'by-hand');
		  UPDATE candidates SET status = 'skipped' WHERE slug = 'skipped';
		END`)

	if summary := mustRun(t, t.Context(), db, addingConfig(nil), runNow); summary.Added != 2 || summary.Waiting != 0 {
		t.Errorf("summary = %v, want added=2 waiting=0", summary)
	}

	if got, want := companyBoards(t, db), []string{"lever/a", "lever/by-hand", "lever/b"}; !slices.Equal(got, want) {
		t.Errorf("companies = %q, want %q", got, want)
	}
	if got := candidateStatuses(t, db)["lever/skipped"]; got != "skipped" {
		t.Errorf("status = %q, want it still skipped", got)
	}
}

func TestAdd_OnlyApprovedBoardsAreLinkedToTheirCompany(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/ask", "lever/skipped", "lever/new")
	mustExec(t, db, `UPDATE candidates SET status = slug`)
	mustExec(t, db, `INSERT INTO companies (name, ats, ats_slug) SELECT slug, ats, slug FROM candidates`)

	mustRun(t, t.Context(), db, addingConfig(nil), runNow)

	want := map[string]string{"lever/ask": "ask", "lever/skipped": "skipped", "lever/new": "new"}
	if got := candidateStatuses(t, db); !reflect.DeepEqual(got, want) {
		t.Errorf("statuses = %v, want %v", got, want)
	}
}

// ---------------------------------------------------------------------------
// 4. -no-add, and a stop
// ---------------------------------------------------------------------------

func TestAdd_NoAddVetsAndAddsNothing(t *testing.T) {
	logOutput := captureLog(t)
	db := newTestDB(t)
	addApproved(t, db, 9, "lever/a", "lever/by-hand")
	mustExec(t, db, `INSERT INTO companies (name, ats, ats_slug) VALUES ('By Hand', 'lever', 'by-hand')`)
	addCandidates(t, db, "lever/new")
	cfg := addingConfig(map[string]source.Source{"lever": &fakeATS{}})
	cfg.NoAdd = true

	summary := mustRun(t, t.Context(), db, cfg, runNow)

	want := map[string]string{"lever/a": "approved", "lever/by-hand": "approved", "lever/new": "no_match"}
	if got := candidateStatuses(t, db); !reflect.DeepEqual(got, want) {
		t.Errorf("statuses = %v, want %v", got, want)
	}
	if got, want := companyBoards(t, db), []string{"lever/by-hand"}; !slices.Equal(got, want) {
		t.Errorf("companies = %q, want %q", got, want)
	}
	if summary.Vetted != 1 || summary.Added != 0 || summary.Waiting != 1 {
		t.Errorf("summary = %v, want vetted=1 added=0 waiting=1", summary)
	}
	if want := "discover: 1 approved boards wait: -no-add\n"; !strings.Contains(logOutput.String(), want) {
		t.Errorf("the log does not say %q:\n%s", want, logOutput)
	}
}

func TestAdd_AStoppedRunAddsNothing(t *testing.T) {
	db := newTestDB(t)
	addApproved(t, db, 9, "lever/a")
	addCandidates(t, db, "lever/new")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lever := &fakeATS{onRequest: func(string) { cancel() }}

	mustRun(t, ctx, db, addingConfig(map[string]source.Source{"lever": lever}), runNow)

	if got := companyBoards(t, db); len(got) != 0 {
		t.Errorf("companies = %q, want none", got)
	}
}
