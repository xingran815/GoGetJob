package telegram

// Rules of the taps on Add and Skip (issue #102), checked here against the fake
// Telegram of taps_test.go:
//
//   - Add makes the candidate approved, Skip makes it skipped. The message then
//     says so and has one button for the other choice.
//   - He may change his mind until the board is added. After that, also when he
//     added it by hand, a tap answers "Already added" and changes nothing.
//   - A tap from another chat, with broken data, for an unknown candidate or for
//     one without a question saves nothing and does not block the next taps.
//   - A tap that could not be saved is delivered again.
//   - Like and dislike work as before, next to these taps.
//
// All boards, chats and taps are made up.

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/store"
)

// newBoardTapTestDB is newTapTestDB with candidate 1, whose status is ask.
func newBoardTapTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db := newTapTestDB(t)
	_, err := db.Exec(`
		INSERT INTO candidates (id, ats, slug, name, source, status, passes, jobs_seen, examples, found_at)
		VALUES (1, 'lever', 'examplesoft', 'ExampleSoft', 'manual', 'ask', 2, 85, '[{"title":"Platform Engineer","location":"Oslo"}]', '2026-12-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// wantCandidateStatus checks the status of candidate 1, and whether the owner
// decided it.
func wantCandidateStatus(t *testing.T, db *sql.DB, want store.CandidateStatus, wantDecided bool) {
	t.Helper()
	candidate, err := store.LoadCandidate(context.Background(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Status != want || (candidate.DecidedAt != "") != wantDecided {
		t.Errorf("candidate: status %s, decided at %q; want %s, decided = %v", candidate.Status, candidate.DecidedAt, want, wantDecided)
	}
}

// boardEdit is the body of the edit after a tap.
func boardEdit(choice, button, tapData string) map[string]any {
	return map[string]any{
		"chat_id":              testChatID,
		"message_id":           50.0,
		"text":                 "New board? ExampleSoft · lever · 2 of 85 jobs pass\n· Platform Engineer — Oslo\n" + choice,
		"link_preview_options": map[string]any{"is_disabled": true},
		"reply_markup":         map[string]any{"inline_keyboard": []any{[]any{map[string]any{"text": button, "callback_data": tapData}}}},
	}
}

func TestBoardTaps_AddSkipAndAChangeOfMind(t *testing.T) {
	db, fake := newBoardTapTestDB(t), newFakeTapServer(t)
	startReceiver(t, db, fake)
	afterAdd := boardEdit("Added to the queue", "Skip instead", "skip_board:1")
	afterSkip := boardEdit("Skipped", "Add instead", "add_board:1")

	for i, step := range []struct {
		data       string
		wantStatus store.CandidateStatus
		wantEdit   map[string]any
		wantAnswer string
	}{
		{"add_board:1", store.CandidateApproved, afterAdd, "Added to the queue"},
		{"skip_board:1", store.CandidateSkipped, afterSkip, "Skipped"},
		{"add_board:1", store.CandidateApproved, afterAdd, "Added to the queue"},
		{"add_board:1", store.CandidateApproved, afterAdd, "Added to the queue"}, // the same button twice
	} {
		fake.add(tap("tap", step.data))
		fake.confirmedAll(t)

		wantCandidateStatus(t, db, step.wantStatus, true)
		if len(fake.textEdits) != i+1 || !reflect.DeepEqual(fake.textEdits[i], step.wantEdit) {
			t.Errorf("after tap %d (%s) the edits are\n %v, want as the last one\n %v", i+1, step.data, fake.textEdits, step.wantEdit)
		}
		if answer := fake.answers[len(fake.answers)-1]["text"]; answer != step.wantAnswer {
			t.Errorf("after tap %d (%s) the phone shows %q, want %q", i+1, step.data, answer, step.wantAnswer)
		}
	}
	wantFeedbackRows(t, db) // candidate 1 is not job 1
}

func TestBoardTaps_AfterTheAddNothingChanges(t *testing.T) {
	for _, test := range []struct {
		name string
		add  func(ctx context.Context, db *sql.DB) error
	}{
		{"added by a discovery run", func(ctx context.Context, db *sql.DB) error {
			if err := store.ApproveCandidate(ctx, db, 1, time.Now()); err != nil {
				return err
			}
			_, err := store.AddApprovedCandidate(ctx, db, store.Candidate{ID: 1, ATS: "lever", Slug: "examplesoft"}, time.Now())
			return err
		}},
		{"added by hand, so the status is still ask", func(ctx context.Context, db *sql.DB) error {
			_, err := store.AddCompany(ctx, db, "ExampleSoft", "lever", "examplesoft")
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, fake := newBoardTapTestDB(t), newFakeTapServer(t)
			if err := test.add(t.Context(), db); err != nil {
				t.Fatal(err)
			}
			before, err := store.LoadCandidate(t.Context(), db, 1)
			if err != nil {
				t.Fatal(err)
			}
			startReceiver(t, db, fake)

			fake.add(tap("tap-1", "skip_board:1"))
			fake.add(tap("tap-2", "add_board:1"))
			fake.confirmedAll(t)

			if after, err := store.LoadCandidate(t.Context(), db, 1); err != nil || !reflect.DeepEqual(after, before) {
				t.Errorf("candidate = %+v, %v\nwant it unchanged: %+v", after, err, before)
			}
			want := []map[string]any{{"callback_query_id": "tap-1", "text": "Already added"}, {"callback_query_id": "tap-2", "text": "Already added"}}
			if !reflect.DeepEqual(fake.answers, want) || len(fake.textEdits) != 0 {
				t.Errorf("answers = %v, edits = %v; want %v and no edit", fake.answers, fake.textEdits, want)
			}
		})
	}
}

func TestBoardTaps_WhatDoesNotCountSavesNothingAndBlocksNothing(t *testing.T) {
	otherChat := tap("tap-1", "add_board:1")
	otherChat["callback_query"].(map[string]any)["message"].(map[string]any)["chat"] = map[string]any{"id": 1234500000}
	for _, test := range []struct {
		name       string
		update     map[string]any
		status     store.CandidateStatus
		wantLog    string
		wantAnswer bool // the phone gets a note that nothing was saved
	}{
		{"another chat", otherChat, store.CandidateAsk, "not from your chat", false},
		{"no id", tap("tap-1", "add_board:"), store.CandidateAsk, "broken tap data", true},
		{"an id written in another way", tap("tap-1", "add_board:01"), store.CandidateAsk, "broken tap data", true},
		{"an unknown word", tap("tap-1", "drop_board:1"), store.CandidateAsk, "broken tap data", true},
		{"a candidate that is not there", tap("tap-1", "add_board:99"), store.CandidateAsk, "unknown candidate", true},
		{"a board nobody asked about", tap("tap-1", "add_board:1"), store.CandidateNew, "its status is new", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, fake := newBoardTapTestDB(t), newFakeTapServer(t)
			if _, err := db.Exec(`UPDATE candidates SET status = ?`, test.status); err != nil {
				t.Fatal(err)
			}
			logged := captureTapLog(t)
			stop := startReceiver(t, db, fake)
			fake.add(test.update)
			fake.confirmedAll(t) // alone: it must not come again and again
			fake.add(tap("tap-9", "dislike:2"))
			fake.confirmedAll(t)
			stop()

			wantCandidateStatus(t, db, test.status, false)
			wantFeedbackRows(t, db, "job 2 dislike tap-9")
			if len(fake.textEdits) != 0 {
				t.Errorf("edits = %v, want none", fake.textEdits)
			}
			if gotNote := fake.answers[0]["text"] == "Not saved: this button does not work"; gotNote != test.wantAnswer {
				t.Errorf("answers = %v, want a note that nothing was saved = %v", fake.answers, test.wantAnswer)
			}
			if !strings.Contains(logged.String(), test.wantLog) || strings.Contains(logged.String(), "1234500000") || strings.Contains(logged.String(), testChatID) {
				t.Errorf("log = %q, want %q in it and no chat id", logged, test.wantLog)
			}
		})
	}
}

func TestBoardTaps_OneThatCannotBeSavedComesAgain(t *testing.T) {
	db, fake := newBoardTapTestDB(t), newFakeTapServer(t)
	if _, err := db.Exec(`CREATE TRIGGER broken BEFORE UPDATE ON candidates BEGIN SELECT RAISE(ABORT, 'made-up error'); END`); err != nil {
		t.Fatal(err)
	}
	fake.add(tap("tap-1", "add_board:1"))
	receiver := newTestReceiver(db, fake.url)
	if err := receiver.receiveTaps(t.Context()); err == nil || !strings.Contains(err.Error(), "made-up error") {
		t.Fatalf("err = %v, want the database error", err)
	}

	if _, err := db.Exec(`DROP TRIGGER broken`); err != nil {
		t.Fatal(err)
	}
	if err := receiver.receiveTaps(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantCandidateStatus(t, db, store.CandidateApproved, true)
}

// The tap is saved; only the message does not show it.
func TestBoardTaps_ARefusedEditKeepsTheTap(t *testing.T) {
	for refusal, wantLogged := range map[string]bool{
		"Bad Request: message to edit not found":                 true,
		"Bad Request: message is not modified: exactly the same": false, // the same button twice
	} {
		db, fake := newBoardTapTestDB(t), newFakeTapServer(t)
		logged := captureTapLog(t)
		fake.refusal = refusal
		fake.add(tap("tap-1", "skip_board:1"))

		if err := newTestReceiver(db, fake.url).receiveTaps(t.Context()); err != nil {
			t.Errorf("receiveTaps: %v, want no error", err)
		}

		wantCandidateStatus(t, db, store.CandidateSkipped, true)
		if got := strings.Contains(logged.String(), "show the choice candidate=1: "); got != wantLogged {
			t.Errorf("%s: logged = %v, want %v:\n%s", refusal, got, wantLogged, logged)
		}
	}
}

// Job 1 and candidate 1 have the same number.
func TestBoardTaps_LikeAndDislikeStillWork(t *testing.T) {
	db, fake := newBoardTapTestDB(t), newFakeTapServer(t)
	startReceiver(t, db, fake)

	fake.add(tap("tap-1", "like:1"))
	fake.add(tap("tap-2", "skip_board:1"))
	fake.add(tap("tap-3", "dislike:1"))
	fake.add(tap("tap-4", "wrong_level:1"))
	fake.confirmedAll(t)

	wantFeedbackRows(t, db, "job 1 like tap-1", "job 1 dislike tap-3", "job 1 dislike wrong level tap-4")
	wantCandidateStatus(t, db, store.CandidateSkipped, true)
	if len(fake.edits) != 3 || len(fake.textEdits) != 1 {
		t.Errorf("%d edits of buttons and %d of texts, want 3 and 1", len(fake.edits), len(fake.textEdits))
	}
}
