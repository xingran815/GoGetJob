package discover

// Rules of the messages at the end of a run (issue #102), checked here with a
// fake Messenger:
//   - One message about the added boards, with the reasons why others wait; none
//     when nothing was added.
//   - Then a question per board at `ask` that was not asked yet, most passes
//     first, then found first, at most MaxAsksPerRun. Not for a board that is a
//     company by now.
//   - asked_at is set only after a send that worked. A failed question is asked
//     again in the next run.
//   - A failed message is logged and never an error of the run. After one that
//     says the next would fail too (match.ErrNotifySystemic), none follows.
//   - Without a Messenger: one log line. After a stop: no message.
//   - NoAdd changes nothing about the questions.
//
// The texts are checked in internal/telegram/board_messages_test.go. All boards
// are made up.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gogetjob/internal/match"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// fakeMessenger notes what it is told to send.
type fakeMessenger struct {
	reports   []AddedReport
	questions []string         // slugs, also of failed sends
	errs      map[string]error // by slug; "report" = of SendAddedReport
	onSend    func()           // runs inside every send; nil = nothing
}

func (f *fakeMessenger) SendAddedReport(ctx context.Context, report AddedReport) error {
	f.reports = append(f.reports, report)
	return f.answer(ctx, "report")
}

func (f *fakeMessenger) SendQuestion(ctx context.Context, candidate store.Candidate) error {
	f.questions = append(f.questions, candidate.Slug)
	return f.answer(ctx, candidate.Slug)
}

func (f *fakeMessenger) answer(ctx context.Context, key string) error {
	if f.onSend != nil {
		f.onSend()
	}
	if ctx.Err() != nil {
		return ctx.Err() // as an HTTP request
	}
	return f.errs[key]
}

var (
	errTelegramDown = fmt.Errorf("made-up network error: %w", match.ErrNotifySystemic)
	errTextRefused  = errors.New("made-up refusal of this text")
)

// messagingConfig is a run that adds boards and sends messages with messenger.
func messagingConfig(messenger Messenger) Config {
	cfg := addingConfig(nil)
	cfg.Messenger, cfg.MaxAsksPerRun = messenger, 10
	return cfg
}

// addAsk adds boards that a vet left to the owner, with this many passes.
func addAsk(t *testing.T, db *sql.DB, passes int, boards ...string) {
	t.Helper()
	addApproved(t, db, passes, boards...)
	for _, board := range boards {
		mustExec(t, db, `UPDATE candidates SET status = 'ask' WHERE ats || '/' || slug = ?`, board)
	}
}

// wantAsked checks which boards have an asked_at, given in the order they were added.
func wantAsked(t *testing.T, db *sql.DB, want string) {
	t.Helper()
	var asked string
	if err := db.QueryRow(`SELECT COALESCE(GROUP_CONCAT(slug, ' '), '') FROM (SELECT slug FROM candidates WHERE asked_at IS NOT NULL ORDER BY id)`).Scan(&asked); err != nil {
		t.Fatal(err)
	}
	if asked != want {
		t.Errorf("boards with asked_at = %q, want %q", asked, want)
	}
}

// ---------------------------------------------------------------------------
// 1. The message about the added boards
// ---------------------------------------------------------------------------

func TestMessages_OneReportOfTheAddedBoards(t *testing.T) {
	db := newTestDB(t)
	addApproved(t, db, 9, "lever/nine")
	addApproved(t, db, 7, "ashby/seven")
	addApproved(t, db, 5, "lever/five", "lever/five-b")
	messenger := &fakeMessenger{}
	cfg := messagingConfig(messenger)
	cfg.MaxAddsPerDay = 2

	mustRun(t, t.Context(), db, cfg, runNow)
	mustRun(t, t.Context(), db, cfg, runNow) // adds nothing, so it says nothing

	if len(messenger.reports) != 1 {
		t.Fatalf("%d reports, want 1: one run added boards", len(messenger.reports))
	}
	report := messenger.reports[0]
	if len(report.Added) != 2 || report.Added[0].Slug != "nine" || report.Added[0].Passes != 9 || report.Added[1].Slug != "seven" {
		t.Errorf("added = %+v, want nine and seven", report.Added)
	}
	if want := []WaitReason{{Boards: 2, Reason: "2 added today"}}; !reflect.DeepEqual(report.WaitReasons, want) {
		t.Errorf("wait reasons = %+v, want %+v", report.WaitReasons, want)
	}
}

func TestMessages_EveryReasonToWaitIsInTheReport(t *testing.T) {
	db := newTestDB(t)
	addApproved(t, db, 10, "workday/no-site") // a bad slug
	addApproved(t, db, 9, "ashby/limited", "lever/added", "lever/late")
	cfg := messagingConfig(nil)
	cfg.MaxAddsPerDay = 1
	cfg.Vet.Sources = map[string]source.Source{"workday": source.NewWorkday(nil, 0, nil)}

	report, err := addApprovedBoards(t.Context(), db, cfg, map[string]bool{"ashby": true}, runNow)

	if err != nil {
		t.Fatal(err)
	}
	want := []WaitReason{{1, "ashby answered 429 in this run"}, {1, "1 added today"}, {1, "the slug or the ATS is refused"}}
	if !reflect.DeepEqual(report.WaitReasons, want) || report.Waiting != 3 || len(report.Added) != 1 {
		t.Errorf("report = %+v, want 1 board added, 3 waiting, and %+v", report, want)
	}
}

// ---------------------------------------------------------------------------
// 2. The questions
// ---------------------------------------------------------------------------

func TestMessages_AtMostMaxAsksPerRunMostPassesFirst(t *testing.T) {
	db := newTestDB(t)
	addAsk(t, db, 1, "lever/one")
	addAsk(t, db, 3, "lever/three-late", "lever/three-early")
	mustExec(t, db, `UPDATE candidates SET found_at = '2026-12-01T00:00:00Z' WHERE slug = 'three-early'`)
	addAsk(t, db, 4, "lever/by-hand")
	mustExec(t, db, `INSERT INTO companies (name, ats, ats_slug) VALUES ('By Hand', 'lever', 'by-hand')`)
	addCandidates(t, db, "personio/skipped", "jsonld/not-vetted")
	mustExec(t, db, `UPDATE candidates SET status = 'skipped', passes = 4 WHERE slug = 'skipped'`)
	messenger := &fakeMessenger{}
	cfg := messagingConfig(messenger)
	cfg.MaxBoardsPerRun, cfg.MaxAsksPerRun = 0, 2

	mustRun(t, t.Context(), db, cfg, runNow)
	if want := []string{"three-early", "three-late"}; !slices.Equal(messenger.questions, want) {
		t.Errorf("asked %q, want %q", messenger.questions, want)
	}
	wantAsked(t, db, "three-late three-early")

	cfg.NoAdd = true                         // is only about adding
	mustRun(t, t.Context(), db, cfg, runNow) // the one that waited
	mustRun(t, t.Context(), db, cfg, runNow) // nobody is left
	if want := []string{"three-early", "three-late", "one"}; !slices.Equal(messenger.questions, want) {
		t.Errorf("after three runs: asked %q, want %q", messenger.questions, want)
	}
	if len(messenger.reports) != 0 {
		t.Errorf("reports = %+v, want none: nothing was added", messenger.reports)
	}
}

func TestMessages_ZeroMaxAsksPerRunAsksNothing(t *testing.T) {
	db := newTestDB(t)
	addAsk(t, db, 1, "lever/one")
	messenger := &fakeMessenger{}
	cfg := messagingConfig(messenger)
	cfg.MaxAsksPerRun = 0

	mustRun(t, t.Context(), db, cfg, runNow)

	if len(messenger.questions) != 0 {
		t.Errorf("asked %q, want nothing", messenger.questions)
	}
}

// The vet of this run leaves the board to the owner: he is asked at once.
func TestMessages_ABoardVettedInThisRunIsAskedAbout(t *testing.T) {
	db := newTestDB(t)
	addCandidates(t, db, "lever/new")
	messenger := &fakeMessenger{}
	cfg := messagingConfig(messenger)
	cfg.Vet.Sources = map[string]source.Source{"lever": &fakeATS{titles: map[string][]string{"new": {"Zorb Engineer"}}}}

	mustRun(t, t.Context(), db, cfg, runNow)

	if want := []string{"new"}; !slices.Equal(messenger.questions, want) {
		t.Errorf("asked %q, want %q", messenger.questions, want)
	}
	candidate, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil || !strings.HasPrefix(candidate.AskedAt, "2026-12-20T10:00:") {
		t.Errorf("asked at %q, %v; want the time of the run", candidate.AskedAt, err)
	}
}

// He taps before the run has saved that he was asked.
func TestMessages_AnAnswerDuringTheSendIsKept(t *testing.T) {
	db := newTestDB(t)
	addAsk(t, db, 1, "lever/quick")
	messenger := &fakeMessenger{onSend: func() {
		if err := store.SkipCandidate(t.Context(), db, 1, runNow); err != nil {
			t.Error(err)
		}
	}}

	mustRun(t, t.Context(), db, messagingConfig(messenger), runNow)

	wantAsked(t, db, "quick")
	if status := candidateStatuses(t, db)["lever/quick"]; status != "skipped" {
		t.Errorf("status = %s, want skipped", status)
	}
}

// ---------------------------------------------------------------------------
// 3. What goes wrong
// ---------------------------------------------------------------------------

func TestMessages_AFailedSendIsLoggedAndAskedAgain(t *testing.T) {
	for _, test := range []struct {
		name          string
		errs          map[string]error
		wantQuestions []string // sent in the first run, also the failed ones
		wantAsked     string   // after the first run
	}{
		{"one text is refused: the next one goes out", map[string]error{"first": errTextRefused}, []string{"first", "second"}, "second"},
		{"Telegram is down: no more questions", map[string]error{"first": errTelegramDown}, []string{"first"}, ""},
		{"the report is refused: the questions go out", map[string]error{"report": errTextRefused}, []string{"first", "second"}, "first second"},
		{"Telegram is down at the report: no question", map[string]error{"report": errTelegramDown}, nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			logOutput := captureLog(t)
			db := newTestDB(t)
			addAsk(t, db, 2, "lever/first")
			addAsk(t, db, 1, "lever/second")
			addApproved(t, db, 5, "lever/added")
			messenger := &fakeMessenger{errs: test.errs}

			summary := mustRun(t, t.Context(), db, messagingConfig(messenger), runNow) // no error

			if !slices.Equal(messenger.questions, test.wantQuestions) || summary.Added != 1 {
				t.Errorf("asked %q, summary %v; want %q and added=1", messenger.questions, summary, test.wantQuestions)
			}
			wantAsked(t, db, test.wantAsked)
			if !strings.Contains(logOutput.String(), "not sent: ") {
				t.Errorf("the log does not say what was not sent:\n%s", logOutput)
			}

			messenger.errs = nil
			mustRun(t, t.Context(), db, messagingConfig(messenger), runNow)
			wantAsked(t, db, "first second")
		})
	}
}

func TestMessages_WithoutAMessengerOneLogLine(t *testing.T) {
	logOutput := captureLog(t)
	db := newTestDB(t)
	addAsk(t, db, 1, "lever/one", "lever/two")
	addApproved(t, db, 5, "lever/added")

	mustRun(t, t.Context(), db, messagingConfig(nil), runNow)

	if lines := strings.Count(logOutput.String(), "Telegram is not set up"); lines != 1 {
		t.Errorf("%d lines about Telegram, want 1:\n%s", lines, logOutput)
	}
	wantAsked(t, db, "")
}

// The question is on its way when the stop comes: it must not come a second time.
func TestMessages_AStopKeepsWhatWasAsked(t *testing.T) {
	db := newTestDB(t)
	addAsk(t, db, 2, "lever/first")
	addAsk(t, db, 1, "lever/second")
	ctx, stop := context.WithCancel(t.Context())
	messenger := &fakeMessenger{onSend: stop}

	mustRun(t, ctx, db, messagingConfig(messenger), runNow)

	if want := []string{"first"}; !slices.Equal(messenger.questions, want) {
		t.Errorf("asked %q, want %q: none after the stop", messenger.questions, want)
	}
	wantAsked(t, db, "first")
}

// He hears of the boards that were added before the error.
func TestMessages_AFailedAddDoesNotHoldUpTheReport(t *testing.T) {
	db := newTestDB(t)
	addApproved(t, db, 9, "lever/good")
	addApproved(t, db, 5, "lever/broken")
	mustExec(t, db, `CREATE TRIGGER break_one BEFORE UPDATE ON candidates WHEN NEW.slug = 'broken' BEGIN SELECT RAISE(ABORT, 'made-up error'); END`)
	messenger := &fakeMessenger{}

	_, err := Run(t.Context(), db, messagingConfig(messenger), runNow)

	if err == nil || len(messenger.reports) != 1 || len(messenger.reports[0].Added) != 1 {
		t.Errorf("err = %v, reports = %+v; want the database error and a report of one board", err, messenger.reports)
	}
}

func TestMessages_ADatabaseErrorIsAnError(t *testing.T) {
	db := newTestDB(t)
	addAsk(t, db, 2, "lever/first", "lever/second")
	mustExec(t, db, `CREATE TRIGGER broken BEFORE UPDATE OF asked_at ON candidates BEGIN SELECT RAISE(ABORT, 'made-up error'); END`)
	messenger := &fakeMessenger{}

	_, err := Run(t.Context(), db, messagingConfig(messenger), runNow)

	if err == nil || !strings.Contains(err.Error(), "made-up error") || len(messenger.questions) != 1 {
		t.Errorf("err = %v after %d questions, want the database error after the first", err, len(messenger.questions))
	}
}
