package telegram

// Rules of the tap receiver (issue #73), checked here against a fake
// Telegram (httptest) that keeps taps until they are confirmed, as the real
// one does:
//
//   - A tap adds one feedback row and redraws the buttons of its message:
//     the links stay, the row of like and dislike shows the newest answer.
//   - A dislike offers four reasons; a reason adds a row that holds both.
//   - A tap from another chat, with broken data or for an unknown job saves
//     nothing, and does not block the taps behind it.
//   - A tap is saved once, also when Telegram delivers it again after a
//     restart. A tap that could not be saved is delivered again.
//   - When a round fails, it is logged and tried again after a pause that
//     grows from 1 s to 5 min; a good round starts at 1 s again.
//   - The token is never in a log line, nor is a chat id.
//
// All jobs, chats and taps here are made up.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"gogetjob/internal/store"
)

const testChatNumber = 987654321 // testChatID as Telegram sends it

// fakeTapServer is a fake Bot API for taps. It keeps every update until a
// getUpdates call confirms it with a higher offset, and holds a getUpdates
// call open while there is none.
type fakeTapServer struct {
	url string

	mu           sync.Mutex
	updates      []map[string]any // not confirmed yet
	lastUpdateID int64
	arrived      chan struct{}    // closed when an update arrives, then replaced
	polls        []map[string]any // the bodies of the getUpdates calls
	edits        []map[string]any // ... of the editMessageReplyMarkup calls
	answers      []map[string]any // ... of the answerCallbackQuery calls
	refusal      string           // not "" = every edit and answer gets a 400 with this description
}

func newFakeTapServer(t *testing.T) *fakeTapServer {
	t.Helper()
	fake := &fakeTapServer{arrived: make(chan struct{}), lastUpdateID: 700}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	fake.url = server.URL
	return fake
}

func (f *fakeTapServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch r.URL.Path {
	case "/bot" + testToken + "/getUpdates":
		f.mu.Lock()
		f.polls = append(f.polls, body)
		if offset, ok := body["offset"].(float64); ok {
			f.updates = slices.DeleteFunc(f.updates, func(update map[string]any) bool {
				return update["update_id"].(int64) < int64(offset)
			})
		}
		waiting, arrived := slices.Clone(f.updates), f.arrived
		f.mu.Unlock()
		if len(waiting) == 0 {
			select {
			case <-arrived:
				f.mu.Lock()
				waiting = slices.Clone(f.updates)
				f.mu.Unlock()
			case <-r.Context().Done():
				return
			}
		}
		result, _ := json.Marshal(map[string]any{"ok": true, "result": waiting})
		_, _ = w.Write(result)
	case "/bot" + testToken + "/editMessageReplyMarkup":
		f.mu.Lock()
		defer f.mu.Unlock()
		f.edits = append(f.edits, body)
		f.acceptOrRefuse(w, r)
	case "/bot" + testToken + "/answerCallbackQuery":
		f.mu.Lock()
		defer f.mu.Unlock()
		f.answers = append(f.answers, body)
		f.acceptOrRefuse(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeTapServer) acceptOrRefuse(w http.ResponseWriter, r *http.Request) {
	if f.refusal != "" {
		answerError(http.StatusBadRequest, f.refusal)(w, r)
		return
	}
	_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
}

// add puts one update into the queue.
func (f *fakeTapServer) add(update map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastUpdateID++
	update["update_id"] = f.lastUpdateID
	f.updates = append(f.updates, update)
	close(f.arrived)
	f.arrived = make(chan struct{})
}

// openButtons are the buttons of an alert nobody has answered, as the tap
// brings them back.
func openButtons(jobID int64) [][]messageButton {
	alert := topFitAlert()
	alert.JobID = jobID
	return buildMessage(alert).buttonRows()
}

// tap is the update of one tap in the owner's chat, on message 50.
func tap(callbackID, data string) map[string]any {
	return map[string]any{"callback_query": map[string]any{
		"id":   callbackID,
		"data": data,
		"message": map[string]any{
			"message_id":   50,
			"chat":         map[string]any{"id": testChatNumber},
			"reply_markup": map[string]any{"inline_keyboard": openButtons(1)},
		},
	}}
}

// confirmedAll waits until the receiver has handled and confirmed every tap.
func (f *fakeTapServer) confirmedAll(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		left := len(f.updates)
		f.mu.Unlock()
		if left == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("after 10 s the taps are not confirmed")
}

// lastEdit returns the buttons of the last edit as rows of texts.
func (f *fakeTapServer) lastEdit(t *testing.T) (rows [][]string, body map[string]any) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.edits) == 0 {
		t.Fatal("no message was edited")
	}
	body = f.edits[len(f.edits)-1]
	for _, row := range body["reply_markup"].(map[string]any)["inline_keyboard"].([]any) {
		var texts []string
		for _, button := range row.([]any) {
			texts = append(texts, button.(map[string]any)["text"].(string))
		}
		rows = append(rows, texts)
	}
	return rows, body
}

// newTapTestDB returns a database with the jobs 1 and 2, and its path.
func newTapTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'ExampleChips', 'greenhouse', 'examplechips');
		INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (1, 1, 'a', 't', 'u', 'h', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
		       (2, 1, 'b', 't', 'u', 'h', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// feedbackRowsOf returns every feedback row, oldest first:
// "job 1 dislike wrong level tap-2".
func feedbackRowsOf(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`
		SELECT 'job ' || job_id || ' ' || verdict || COALESCE(' ' || reason, '') || COALESCE(' ' || telegram_callback_id, '')
		FROM feedback
		ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var texts []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		texts = append(texts, text)
	}
	return texts
}

func wantFeedbackRows(t *testing.T, db *sql.DB, want ...string) {
	t.Helper()
	if got := feedbackRowsOf(t, db); !slices.Equal(got, want) {
		t.Errorf("feedback rows:\n got  %q\n want %q", got, want)
	}
}

// newTestReceiver returns a receiver that asks the server at url, with
// short pauses.
func newTestReceiver(db *sql.DB, url string) *TapReceiver {
	receiver := NewTapReceiver(db, testToken, testChatID)
	receiver.baseURL = url
	receiver.firstPause, receiver.longestPause = time.Millisecond, 5*time.Millisecond
	return receiver
}

// startReceiver runs a receiver until stop is called (or the test ends).
// stop returns when Run has returned.
func startReceiver(t *testing.T, db *sql.DB, fake *fakeTapServer) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		newTestReceiver(db, fake.url).Run(ctx)
	}()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

// captureTapLog collects the log of a test. Read it only after the
// receiver has stopped.
func captureTapLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &logged
}

// ---------------------------------------------------------------------------
// 1. What a tap does
// ---------------------------------------------------------------------------

func TestTaps_LikeIsSavedAndShown(t *testing.T) {
	db, fake := newTapTestDB(t), newFakeTapServer(t)
	startReceiver(t, db, fake)

	fake.add(tap("tap-1", "like:1"))
	fake.confirmedAll(t)

	wantFeedbackRows(t, db, "job 1 like tap-1")
	_, body := fake.lastEdit(t)
	want := map[string]any{
		"chat_id":    testChatID,
		"message_id": 50.0,
		"reply_markup": map[string]any{"inline_keyboard": []any{
			[]any{ // the links stay
				map[string]any{"text": "Open posting", "url": topFitAlert().PostingURL},
				map[string]any{"text": "Details", "url": topFitAlert().JobPageURL},
			},
			[]any{
				map[string]any{"text": "👍 Liked", "callback_data": "like:1"},
				map[string]any{"text": "👎 Not for me", "callback_data": "dislike:1"},
			},
		}},
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("edit:\n got  %v\n want %v", body, want)
	}
	// The phone shows a clock on the button until the tap is answered.
	if want := []map[string]any{{"callback_query_id": "tap-1", "text": "Saved"}}; !reflect.DeepEqual(fake.answers, want) {
		t.Errorf("answers = %v, want %v", fake.answers, want)
	}
}

func TestTaps_DislikeOffersReasonsAndAReasonIsSavedWithIt(t *testing.T) {
	db, fake := newTapTestDB(t), newFakeTapServer(t)
	startReceiver(t, db, fake)
	links := []string{"Open posting", "Details"}

	fake.add(tap("tap-1", "dislike:1"))
	fake.confirmedAll(t)
	wantFeedbackRows(t, db, "job 1 dislike tap-1") // saved already: he may ignore the reasons
	wantRows := [][]string{links, {"👍 Like", "👎 Not for me ✓"}, {"Wrong work", "Wrong level"}, {"Wrong place", "Other"}}
	if rows, _ := fake.lastEdit(t); !reflect.DeepEqual(rows, wantRows) {
		t.Errorf("buttons after a dislike = %q, want %q", rows, wantRows)
	}

	fake.add(tap("tap-2", "wrong_level:1"))
	fake.confirmedAll(t)
	wantFeedbackRows(t, db, "job 1 dislike tap-1", "job 1 dislike wrong level tap-2")
	wantRows = [][]string{links, {"👍 Like", "👎 wrong level"}}
	if rows, _ := fake.lastEdit(t); !reflect.DeepEqual(rows, wantRows) {
		t.Errorf("buttons after a reason = %q, want %q", rows, wantRows)
	}
}

// He changes his mind, also between Telegram and the job page: the buttons
// show the newest answer, the one that counts.
func TestTaps_NewestAnswerCountsAndIsShown(t *testing.T) {
	db, fake := newTapTestDB(t), newFakeTapServer(t)
	stop := startReceiver(t, db, fake)
	fake.add(tap("tap-1", "like:1"))
	fake.add(tap("tap-2", "dislike:1"))
	fake.confirmedAll(t)
	if newest, err := store.LoadNewestFeedback(t.Context(), db, 1); err != nil || newest.Verdict != store.VerdictDislike {
		t.Errorf("newest = %+v, %v; want the dislike", newest, err)
	}
	stop()

	// On the job page since, then the old tap comes once more.
	ownWords := store.Feedback{JobID: 1, Verdict: store.VerdictDislike, Reason: "too much travel\nand far too many meetings"}
	if err := store.SaveFeedback(t.Context(), db, ownWords, time.Now()); err != nil {
		t.Fatal(err)
	}
	startReceiver(t, db, fake)
	fake.add(tap("tap-1", "like:1"))
	fake.confirmedAll(t)
	rows, _ := fake.lastEdit(t)
	if want := []string{"👍 Like", "👎 too much travel and far too m…"}; !slices.Equal(rows[len(rows)-1], want) {
		t.Errorf("last row = %q, want %q", rows[len(rows)-1], want)
	}
}

// The job page offers store.DislikeReasons (issue #116): the buttons must too.
func TestFeedbackRows_OfferTheReasonsOfDislikeReasons(t *testing.T) {
	var reasons []string
	for _, row := range feedbackRows(1, &store.Feedback{Verdict: store.VerdictDislike}) {
		for _, button := range row {
			answer, err := parseTapData(button.TapData)
			if err != nil {
				t.Fatalf("%s: %v", button.TapData, err)
			}
			if answer.Reason != "" {
				reasons = append(reasons, answer.Reason)
			}
		}
	}
	if want := store.DislikeReasons(); !slices.Equal(reasons, want) {
		t.Errorf("reasons of the buttons = %q, want %q", reasons, want)
	}
}

func TestParseTapData(t *testing.T) {
	// Each button's data, read back, gives the answer it stands for.
	want := map[string]store.Feedback{
		"like:4812":        {JobID: 4812, Verdict: "like"},
		"dislike:4812":     {JobID: 4812, Verdict: "dislike"},
		"wrong_work:4812":  {JobID: 4812, Verdict: "dislike", Reason: "wrong work"},
		"wrong_level:4812": {JobID: 4812, Verdict: "dislike", Reason: "wrong level"},
		"wrong_place:4812": {JobID: 4812, Verdict: "dislike", Reason: "wrong place"},
		"other:4812":       {JobID: 4812, Verdict: "dislike", Reason: "other"},
	}
	seen := 0
	for _, row := range feedbackRows(4812, &store.Feedback{Verdict: store.VerdictDislike}) {
		for _, button := range row {
			seen++
			if got, err := parseTapData(button.TapData); err != nil || got != want[button.TapData] {
				t.Errorf("%s: %+v, %v; want %+v", button.TapData, got, err, want[button.TapData])
			}
		}
	}
	if seen != len(want) {
		t.Errorf("%d buttons after a dislike, want %d", seen, len(want))
	}

	for _, broken := range []string{"", "like", "like:", ":4812", "love:4812", "LIKE:4812", "like:0", "like:-1", "like:+1", "like:01",
		"like:1 ", "like:abc", "like:1:2", "like:99999999999999999999"} {
		if got, err := parseTapData(broken); !errors.Is(err, errBrokenTapData) {
			t.Errorf("parseTapData(%q) = %+v, %v; want errBrokenTapData", broken, got, err)
		}
	}
}

// ---------------------------------------------------------------------------
// 2. Taps that do not count
// ---------------------------------------------------------------------------

func TestTaps_WhatDoesNotCountSavesNothingAndBlocksNothing(t *testing.T) {
	inCallback := func(change func(query map[string]any)) map[string]any {
		update := tap("tap-1", "like:1")
		change(update["callback_query"].(map[string]any))
		return update
	}
	otherChat := inCallback(func(query map[string]any) {
		query["message"].(map[string]any)["chat"] = map[string]any{"id": 1234500000}
	})
	tests := []struct {
		name       string
		update     map[string]any
		wantLog    string // "" = none
		wantAnswer bool   // the phone gets a note that nothing was saved
	}{
		{"another chat", otherChat, "not from your chat", false},
		{"no message, so no chat", inCallback(func(query map[string]any) { delete(query, "message") }), "not from your chat", false},
		{"unknown word", tap("tap-1", "love:1"), "broken tap data", true},
		{"no data", inCallback(func(query map[string]any) { delete(query, "data") }), "broken tap data", true},
		{"a job that is not there", tap("tap-1", "like:99"), "unknown job", true},
		{"no id, so it could be saved twice", tap("", "like:1"), "cannot be read", false},
		{"a field of another type", map[string]any{"callback_query": map[string]any{"id": 5}}, "cannot be read", false},
		{"no tap at all", map[string]any{"message": map[string]any{"text": "hello"}}, "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, fake := newTapTestDB(t), newFakeTapServer(t)
			logged := captureTapLog(t)
			stop := startReceiver(t, db, fake)
			fake.add(test.update)
			fake.confirmedAll(t) // alone: it must not come again and again
			fake.add(tap("tap-9", "dislike:2"))
			fake.confirmedAll(t)
			stop()

			wantFeedbackRows(t, db, "job 2 dislike tap-9")
			if len(fake.edits) != 1 {
				t.Errorf("%d messages edited, want 1: the one of the good tap", len(fake.edits))
			}
			wantAnswers := []map[string]any{{"callback_query_id": "tap-9", "text": "Saved"}}
			if test.wantAnswer {
				wantAnswers = append([]map[string]any{{"callback_query_id": "tap-1", "text": "Not saved: this button does not work"}}, wantAnswers...)
			}
			if !reflect.DeepEqual(fake.answers, wantAnswers) {
				t.Errorf("answers = %v, want %v", fake.answers, wantAnswers)
			}
			if gotLog := strings.Contains(logged.String(), "tap ignored"); gotLog != (test.wantLog != "") || !strings.Contains(logged.String(), test.wantLog) {
				t.Errorf("log = %q, want %q in it", logged, test.wantLog)
			}
			if strings.Contains(logged.String(), "1234500000") || strings.Contains(logged.String(), testChatID) {
				t.Errorf("a chat id is in the log: %s", logged)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. Once, not twice
// ---------------------------------------------------------------------------

func TestTaps_MadeWhileServeWasDownArriveOnce(t *testing.T) {
	db, fake := newTapTestDB(t), newFakeTapServer(t)
	stop := startReceiver(t, db, fake)
	fake.add(tap("tap-1", "like:1"))
	fake.confirmedAll(t)
	stop()

	fake.add(tap("tap-2", "dislike:1"))
	fake.add(tap("tap-3", "like:2"))
	startReceiver(t, db, fake)
	fake.confirmedAll(t)

	wantFeedbackRows(t, db, "job 1 like tap-1", "job 1 dislike tap-2", "job 2 like tap-3")
}

// serve dies after it saved the taps and before it confirmed them:
// Telegram delivers them again.
func TestTaps_DeliveredAgainAfterACrashAreSavedOnce(t *testing.T) {
	db, fake := newTapTestDB(t), newFakeTapServer(t)
	fake.add(tap("tap-1", "like:1"))
	fake.add(tap("tap-2", "dislike:1"))
	if err := newTestReceiver(db, fake.url).receiveTaps(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(fake.updates) != 2 {
		t.Fatalf("%d taps wait at Telegram, want 2: nothing is confirmed yet", len(fake.updates))
	}

	startReceiver(t, db, fake)
	fake.confirmedAll(t)

	wantFeedbackRows(t, db, "job 1 like tap-1", "job 1 dislike tap-2")
}

func TestTaps_OneThatCannotBeSavedComesAgain(t *testing.T) {
	db, fake := newTapTestDB(t), newFakeTapServer(t)
	captureTapLog(t)
	fake.add(tap("tap-1", "like:1"))
	fake.add(tap("tap-2", "like:2"))
	if _, err := db.Exec(`CREATE TRIGGER broken BEFORE INSERT ON feedback WHEN NEW.job_id = 2 BEGIN SELECT RAISE(ABORT, 'made-up error'); END`); err != nil {
		t.Fatal(err)
	}
	receiver := newTestReceiver(db, fake.url)

	for range 2 {
		if err := receiver.receiveTaps(t.Context()); err == nil || !strings.Contains(err.Error(), "made-up error") {
			t.Fatalf("err = %v, want the database error", err)
		}
	}
	if len(fake.updates) != 1 {
		t.Errorf("%d taps wait at Telegram, want 1: the one that is not saved", len(fake.updates))
	}

	if _, err := db.Exec(`DROP TRIGGER broken`); err != nil {
		t.Fatal(err)
	}
	if err := receiver.receiveTaps(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantFeedbackRows(t, db, "job 1 like tap-1", "job 2 like tap-2")
}

// After a quiet week the next update id is a random number. An old, higher
// offset would hide it, so each offset is sent once, to confirm.
func TestTaps_OffsetIsSentOnlyToConfirm(t *testing.T) {
	db := newTapTestDB(t)
	tapWithID := func(updateID int64, callbackID, data string) map[string]any {
		update := tap(callbackID, data)
		update["update_id"] = updateID
		return update
	}
	rounds := [][]map[string]any{{tapWithID(701, "tap-1", "like:1")}, {}, {tapWithID(6, "tap-2", "like:2")}, {}}
	var offsets []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var result any = true
		if strings.HasSuffix(r.URL.Path, "/getUpdates") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			result = rounds[len(offsets)]
			offsets = append(offsets, body["offset"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	}))
	defer server.Close()

	receiver := newTestReceiver(db, server.URL)
	for range rounds {
		if err := receiver.receiveTaps(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	wantFeedbackRows(t, db, "job 1 like tap-1", "job 2 like tap-2")
	if want := []any{nil, 702.0, nil, 7.0}; !reflect.DeepEqual(offsets, want) {
		t.Errorf("offsets = %v, want %v", offsets, want)
	}
}

// ---------------------------------------------------------------------------
// 4. Telegram says no, or nothing
// ---------------------------------------------------------------------------

func TestTaps_RequestForTapsIsALongPoll(t *testing.T) {
	db, fake := newTapTestDB(t), newFakeTapServer(t)
	fake.add(tap("tap-1", "like:1"))

	if err := newTestReceiver(db, fake.url).receiveTaps(t.Context()); err != nil {
		t.Fatal(err)
	}

	want := map[string]any{"limit": 20.0, "timeout": 50.0, "allowed_updates": []any{"callback_query"}}
	if !reflect.DeepEqual(fake.polls[0], want) {
		t.Errorf("getUpdates body = %v, want %v", fake.polls[0], want)
	}
}

// The tap is saved; only the message does not show it.
func TestTaps_RefusalAfterTheSaveKeepsTheTap(t *testing.T) {
	tests := []struct {
		refusal string
		wantLog bool
	}{
		{"Bad Request: message to edit not found", true},
		// Both are normal when a tap comes again after a restart.
		{"Bad Request: message is not modified: specified new message content is exactly the same", false},
		{"Bad Request: query is too old and response timeout expired or query ID is invalid", false},
	}
	for _, test := range tests {
		t.Run(test.refusal, func(t *testing.T) {
			db, fake := newTapTestDB(t), newFakeTapServer(t)
			logged := captureTapLog(t)
			fake.refusal = test.refusal
			fake.add(tap("tap-1", "like:1"))

			if err := newTestReceiver(db, fake.url).receiveTaps(t.Context()); err != nil {
				t.Errorf("receiveTaps: %v, want no error", err)
			}

			wantFeedbackRows(t, db, "job 1 like tap-1")
			if len(fake.answers) != 1 {
				t.Errorf("answers = %v, want one: the phone must not wait", fake.answers)
			}
			// Each of the two is normal for one of the requests only.
			wantLines := 1
			if test.wantLog {
				wantLines = 2
			}
			if lines := strings.Count(logged.String(), test.refusal); lines != wantLines {
				t.Errorf("the refusal is in the log %d times, want %d:\n%s", lines, wantLines, logged)
			}
		})
	}
}

// Telegram can send a tap on an old message without the message's content.
// An edit would then take the links away.
func TestTaps_MessageWithoutItsButtonsIsNotEdited(t *testing.T) {
	db, fake := newTapTestDB(t), newFakeTapServer(t)
	captureTapLog(t)
	update := tap("tap-1", "like:1")
	delete(update["callback_query"].(map[string]any)["message"].(map[string]any), "reply_markup")
	fake.add(update)

	if err := newTestReceiver(db, fake.url).receiveTaps(t.Context()); err != nil {
		t.Fatal(err)
	}

	wantFeedbackRows(t, db, "job 1 like tap-1")
	if len(fake.edits) != 0 || len(fake.answers) != 1 {
		t.Errorf("edits %v, answers %v; want no edit, and the note that it is saved", fake.edits, fake.answers)
	}
}

// roundTripFunc is an http.RoundTripper that is a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Telegram is down, then back, then down again. The clock is synctest's, so
// the pauses cost no time.
func TestTaps_TelegramDownIsTriedAgainWithGrowingPauses(t *testing.T) {
	logged := captureTapLog(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		answerOf := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		var pauses []time.Duration
		var longestWait time.Duration // of one request for an answer
		lastEnd := time.Now()
		receiver := NewTapReceiver(nil, testToken, testChatID)
		receiver.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			pauses = append(pauses, time.Since(lastEnd))
			defer func() { lastEnd = time.Now() }()
			switch call := len(pauses); call {
			case 1, 2, 3, 4, 5, 6, 7, 8, 9, 10:
				return nil, errors.New("made-up network error")
			case 11:
				return answerOf(http.StatusOK, `{"ok":true,"result":[]}`)
			case 12:
				return answerOf(http.StatusBadGateway, "<html>bad gateway</html>")
			case 13:
				return answerOf(http.StatusTooManyRequests, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 35","parameters":{"retry_after":35}}`)
			case 14:
				return answerOf(http.StatusConflict, `{"ok":false,"error_code":409,"description":"Conflict: terminated by other getUpdates request"}`)
			case 15: // no answer at all: the request's own deadline ends it
				start := time.Now()
				<-r.Context().Done()
				longestWait = time.Since(start)
				return nil, r.Context().Err()
			default:
				cancel()
				return nil, r.Context().Err()
			}
		})

		receiver.Run(ctx)

		var got []string
		for _, pause := range pauses {
			got = append(got, pause.String())
		}
		want := []string{"0s",
			"1s", "2s", "4s", "8s", "16s", "32s", "1m4s", "2m8s", "4m16s", "5m0s", // it grows, up to 5 min
			"0s",       // the good round: the next one starts at once
			"1s",       // and the pauses start at 1 s again
			"35s",      // Telegram asked for a longer pause
			"4s", "8s"} // and they go on growing
		if !slices.Equal(got, want) {
			t.Errorf("pauses:\n got  %q\n want %q", got, want)
		}
		// Telegram answers after 50 s when there is no tap: that is no error.
		if longestWait != time.Minute {
			t.Errorf("a request waits %s for its answer, want 1m0s: 10 s longer than the long poll", longestWait)
		}
	})
	for _, want := range []string{"made-up network error; trying again in 1s", "status 502", "retry after 35", "trying again in 35s",
		"Conflict: terminated by other getUpdates request", "deadline exceeded"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, logged)
		}
	}
	if strings.Contains(logged.String(), "TEST-token") {
		t.Errorf("the token is in the log:\n%s", logged)
	}
}

func TestTaps_StopEndsTheLongPollWithoutALogLine(t *testing.T) {
	db, fake := newTapTestDB(t), newFakeTapServer(t)
	logged := captureTapLog(t)
	stop := startReceiver(t, db, fake)
	fake.add(tap("tap-1", "like:1"))
	fake.confirmedAll(t) // the next long poll is open now

	start := time.Now()
	stop()

	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the stop took %s, want it at once", took)
	}
	if strings.Contains(logged.String(), "trying again") {
		t.Errorf("a stop is logged as an error: %s", logged)
	}
}

// The errors of a missing variable: TestNewSenderFromEnv.
func TestNewTapReceiverFromEnv_AsksTelegramWithTheTwoVariables(t *testing.T) {
	t.Setenv(TokenEnv, testToken)
	t.Setenv(ChatIDEnv, testChatID)

	receiver, err := NewTapReceiverFromEnv(nil)

	if err != nil {
		t.Fatal(err)
	}
	if receiver.baseURL != "https://api.telegram.org" || receiver.token != testToken || receiver.chatID != testChatID {
		t.Errorf("address %q, token %q, chat %q; want Telegram's address and the two values", receiver.baseURL, receiver.token, receiver.chatID)
	}
}
