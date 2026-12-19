package main

// Tests for issue #43: poll builds the Telegram sender (buildSender,
// config.go) and the notify stage sends through it.
//
// Rules these tests check:
//
//   - TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID both set → a sender.
//   - Neither set → no sender (a plain nil) and no error. The notify stage
//     then logs "no sender" and the poll ends without an error, as before
//     #43.
//   - Only one set → an error that names the missing one; poll stops at
//     the start. The token is never in the error.
//   - One poll run with the Telegram sender sends one message for a good
//     job, also when it is posted in four cities (#68); Telegram being down fails the poll and counts no try.
//   - No alert_sends row and no log line holds the bot token or the chat
//     ID (#59), whether the send worked, failed for the alert or failed for
//     every job.
//
// The fake Telegram is an httptest server; the helpers of poll_test.go and
// poll_notify_test.go do the rest. All jobs here are made up. No network.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/source"
	"gogetjob/internal/telegram"
)

const (
	testBotToken = "123456:TEST-token-not-real" // made up
	testChatID   = "987654321"                  // made up
)

func TestBuildSender(t *testing.T) {
	tests := []struct {
		name        string
		token       string
		chatID      string
		wantSender  bool
		wantMissing string // the variable the error must say is missing; "" = no error
	}{
		{name: "both set: a sender", token: testBotToken, chatID: testChatID, wantSender: true},
		{name: "neither set: no sender, no error"},
		{name: "only the chat ID: the token is missing", chatID: testChatID, wantMissing: telegram.TokenEnv},
		{name: "only the token: the chat ID is missing", token: testBotToken, wantMissing: telegram.ChatIDEnv},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(telegram.TokenEnv, test.token)
			t.Setenv(telegram.ChatIDEnv, test.chatID)

			sender, err := buildSender(nil)

			// sender == nil is the stage's own check: a nil *telegram.Sender
			// inside the interface would fail it.
			if got := sender != nil; got != test.wantSender {
				t.Errorf("got a sender = %v, want %v (sender %#v, err %v)", got, test.wantSender, sender, err)
			}
			if test.wantMissing == "" && err != nil {
				t.Errorf("err = %v, want none", err)
			}
			if want := test.wantMissing + " is missing"; test.wantMissing != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("err = %v, want one that says %q", err, want)
			}
			if err != nil && strings.Contains(err.Error(), "TEST-token") {
				t.Errorf("token in error: %v", err)
			}
		})
	}
}

// newTelegramSender sets the two variables, starts a fake Telegram that
// answers every request with status and body, and returns the sender
// buildSender makes. Its requests go to the fake instead of
// api.telegram.org, through toServer (sources_test.go), which keeps their
// bodies.
func newTelegramSender(t *testing.T, status int, body string) (match.Sender, *toServer) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	transport := &toServer{serverHost: strings.TrimPrefix(server.URL, "http://")}

	t.Setenv(telegram.TokenEnv, testBotToken)
	t.Setenv(telegram.ChatIDEnv, testChatID)
	sender, err := buildSender(&http.Client{Timeout: 2 * time.Second, Transport: transport})
	if err != nil {
		t.Fatalf("buildSender: %v", err)
	}
	return sender, transport
}

// sentTexts returns the text of each sendMessage request the transport
// carried.
func sentTexts(t *testing.T, transport *toServer) []string {
	t.Helper()
	var texts []string
	for _, body := range transport.bodies {
		var request struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(body), &request); err != nil {
			t.Fatalf("request body is not JSON: %v: %s", err, body)
		}
		texts = append(texts, request.Text)
	}
	return texts
}

func TestRunPoll_TelegramSendsOneMessagePerGoodJob(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	sender, transport := newTelegramSender(t, http.StatusOK, `{"ok":true,"result":{"message_id":1}}`)
	captureLog(t)

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake),
		testScoreConfig(), testNotifyConfig(sender))

	if err != nil {
		t.Fatalf("runPoll: %v", err)
	}
	texts := sentTexts(t, transport)
	if len(texts) != 1 {
		t.Fatalf("Telegram got %d messages, want 1", len(texts))
	}
	for _, want := range []string{"🟢 TOP FIT 9.0\n", keptJob.Title, "\nFits: made-up fits\nGap: made-up gap\n"} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("message does not say %q:\n%s", want, texts[0])
		}
	}
	if want := `{"text":"Open posting","url":"` + keptJob.URL + `"}`; !strings.Contains(transport.bodies[0], want) {
		t.Errorf("request lacks the button %s:\n%s", want, transport.bodies[0])
	}
	if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateNotified {
		t.Errorf("state = %q, want %q", row.State, stateNotified)
	}
}

// One job in four cities, from the board to the message (#68). All four get
// the same score, so the order of the places is open.
func TestRunPoll_TelegramSendsOneMessageForAJobInFourCities(t *testing.T) {
	db := newTestDB(t)
	addCompany(t, db, "exampleco")
	cities := []string{"Oslo", "Exampleby", "Sampleton", "Testville"}
	var postings []source.Job
	for i, city := range cities {
		posting := keptJob
		posting.SourceJobID, posting.Location = fmt.Sprint(i), city
		postings = append(postings, posting)
	}
	fake := newFakeSource()
	fake.setJobs("exampleco", postings...)
	sender, transport := newTelegramSender(t, http.StatusOK, `{"ok":true,"result":{"message_id":1}}`)
	scoreConfig := testScoreConfig()
	scoreConfig.MaxPerRun, scoreConfig.MaxPerDay = len(cities), len(cities)
	captureLog(t)

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake),
		scoreConfig, testNotifyConfig(sender))

	if err != nil {
		t.Fatalf("runPoll: %v", err)
	}
	texts := sentTexts(t, transport)
	if len(texts) != 1 {
		t.Fatalf("Telegram got %d messages, want 1:\n%q", len(texts), texts)
	}
	placeLine := strings.Split(texts[0], "\n")[2]
	for _, city := range cities {
		if !strings.Contains(placeLine, city) {
			t.Errorf("the line with the places lacks %s: %s", city, placeLine)
		}
	}
	var notified, withReason int
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(reason) FROM applications WHERE state = 'notified'`).Scan(&notified, &withReason); err != nil {
		t.Fatal(err)
	}
	if notified != 4 || withReason != 3 {
		t.Errorf("%d postings notified, %d with a reason; want 4 and 3", notified, withReason)
	}
}

func TestRunPoll_TelegramDownFailsThePollAndCountsNoTry(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob)
	sender, _ := newTelegramSender(t, http.StatusInternalServerError, `{"ok":false,"error_code":500,"description":"Internal Server Error"}`)
	captureLog(t)

	err := runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake),
		testScoreConfig(), testNotifyConfig(sender))

	if !errors.Is(err, match.ErrNotifySystemic) {
		t.Errorf("runPoll: err = %v, want one that wraps match.ErrNotifySystemic", err)
	}
	if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateScored {
		t.Errorf("state = %q, want %q", row.State, stateScored)
	}
	var attempts int
	if err := db.QueryRow(`SELECT attempts FROM applications`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 {
		t.Errorf("attempts = %d, want 0: an outage uses up no try", attempts)
	}
}

func TestRunPoll_TokenAndChatIDAreInNoAlertSendsRowAndNoLogLine(t *testing.T) {
	answers := []struct {
		name   string
		status int
		body   string
	}{
		{"the send worked", http.StatusOK, `{"ok":true,"result":{"message_id":1}}`},
		{"Telegram rejected the text", http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`},
		{"a bad token, systemic", http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized"}`},
	}
	for _, answer := range answers {
		t.Run(answer.name, func(t *testing.T) {
			db := newTestDB(t)
			addCompany(t, db, "exampleco")
			fake := newFakeSource()
			fake.setJobs("exampleco", keptJob)
			sender, _ := newTelegramSender(t, answer.status, answer.body)
			logOutput := captureLog(t)

			_ = runPoll(context.Background(), db, newTestPoller(db, fake), writeWordLists(t, wordLists), testDetailConfig(fake),
				testScoreConfig(), testNotifyConfig(sender)) // a systemic error fails the poll: allowed here

			var rows, rowsWithSecret int
			err := db.QueryRow(`
				SELECT COUNT(*),
				       COUNT(*) FILTER (WHERE instr(message_text || COALESCE(error, '') || COALESCE(http_status, '')
				                                    || COALESCE(telegram_message_id, ''), ?) > 0
				                           OR instr(message_text || COALESCE(error, ''), ?) > 0)
				FROM alert_sends`, testChatID, "TEST-token").Scan(&rows, &rowsWithSecret)
			if err != nil {
				t.Fatal(err)
			}
			if rows != 1 || rowsWithSecret != 0 {
				t.Errorf("%d alert_sends rows, %d with the token or the chat ID; want 1 and 0", rows, rowsWithSecret)
			}
			if log := logOutput.String(); strings.Contains(log, "TEST-token") || strings.Contains(log, testChatID) {
				t.Errorf("token or chat ID in the log:\n%s", log)
			}
		})
	}
}
