package telegram

// Rules of the sender (issue #43), checked here against a fake Telegram
// (httptest):
//
//   - One alert = one POST to /bot<token>/sendMessage with the chat ID and
//     the text of FormatAlert; no parse_mode; no link preview.
//   - For this alert only: a 400 that says the text is wrong ("message is
//     too long", an empty text).
//   - Systemic (wraps match.ErrNotifySystemic: the stage stops, no try is
//     counted): every other failure. 429 (the error says retry_after), 401,
//     403, 404, any other 400 (e.g. "chat not found"), a 5xx, an answer that
//     is not JSON, a timeout, no connection, a bad character in the token.
//   - The token is never in an error string or a log line; neither the
//     token nor the chat ID is in the facts Send returns.
//   - Send returns its facts also with an error (#59): the text always, the
//     status when an answer came, the message id when the send worked.
//   - Token and chat ID come from TokenEnv and ChatIDEnv.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gogetjob/internal/match"
)

const (
	testToken  = "123456:TEST-token-not-real" // made up
	testChatID = "987654321"                  // made up
)

// sentRequest is what the fake Telegram saw of one request.
type sentRequest struct {
	method      string
	path        string
	contentType string         // the Content-Type header
	body        map[string]any // the JSON body, decoded
}

// fakeTelegram is a fake Bot API that records each request.
type fakeTelegram struct {
	mu       sync.Mutex // the server's goroutine writes requests, the test reads them
	requests []sentRequest
}

// sent returns the requests so far.
func (f *fakeTelegram) sent() []sentRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// newFakeTelegram starts a fake Bot API that answers every request with
// handler. It returns a sender pointed at it, and the fake.
func newFakeTelegram(t *testing.T, handler http.HandlerFunc) (*Sender, *fakeTelegram) {
	t.Helper()
	fake := &fakeTelegram{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		fake.mu.Lock()
		fake.requests = append(fake.requests, sentRequest{
			method:      r.Method,
			path:        r.URL.Path,
			contentType: r.Header.Get("Content-Type"),
			body:        body,
		})
		fake.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(server.Close)

	sender := NewSender(&http.Client{Timeout: 2 * time.Second}, testToken, testChatID)
	sender.baseURL = server.URL
	return sender, fake
}

// answerWith answers every request with status and a JSON body.
func answerWith(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

const okAnswer = `{"ok":true,"result":{"message_id":1}}`

func TestSend_OneAlertIsOneSendMessage(t *testing.T) {
	sender, fake := newFakeTelegram(t, answerWith(http.StatusOK, okAnswer))
	alert := exampleAlert()

	if _, err := sender.Send(context.Background(), alert); err != nil {
		t.Fatalf("Send: %v", err)
	}

	requests := fake.sent()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	request := requests[0]
	if request.method != http.MethodPost {
		t.Errorf("method = %s, want POST", request.method)
	}
	if want := "/bot" + testToken + "/sendMessage"; request.path != want {
		t.Errorf("path = %q, want %q", request.path, want)
	}
	if request.contentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json: Telegram reads the body as JSON only then", request.contentType)
	}
	if request.body["chat_id"] != testChatID {
		t.Errorf("chat_id = %v, want %q", request.body["chat_id"], testChatID)
	}
	if request.body["text"] != FormatAlert(alert) {
		t.Errorf("text = %q, want FormatAlert's %q", request.body["text"], FormatAlert(alert))
	}
	if _, has := request.body["parse_mode"]; has {
		t.Errorf("body has parse_mode %v, want plain text", request.body["parse_mode"])
	}
	preview, _ := request.body["link_preview_options"].(map[string]any)
	if preview["is_disabled"] != true {
		t.Errorf("link_preview_options = %v, want is_disabled true", request.body["link_preview_options"])
	}
}

func TestSend_MarkupArrivesUnchanged(t *testing.T) {
	sender, fake := newFakeTelegram(t, answerWith(http.StatusOK, okAnswer))
	alert := exampleAlert()
	alert.Title = "<b>Staff</b> *GPU* Engineer" // made up

	if _, err := sender.Send(context.Background(), alert); err != nil {
		t.Fatalf("Send: %v", err)
	}

	text, _ := fake.sent()[0].body["text"].(string)
	if !strings.Contains(text, "<b>Staff</b> *GPU* Engineer") {
		t.Errorf("text = %q, want the title unchanged", text)
	}
}

// failures are the answers Send must turn into an error, and whether that
// error is systemic. Bodies are as Telegram sends them.
var failures = []struct {
	name         string
	handler      http.HandlerFunc
	wantSystemic bool
	wantInError  string // a part of the error text the owner needs
}{
	// --- this alert only: Telegram rejected its text ---
	{
		name:         "400 that rejects the text is for this alert only",
		handler:      answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`),
		wantSystemic: false,
		wantInError:  "message is too long",
	},
	{
		name:         "400 empty text is for this alert only",
		handler:      answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: message text is empty"}`),
		wantSystemic: false,
		wantInError:  "message text is empty",
	},
	{
		name:         "400 text must be non-empty is for this alert only",
		handler:      answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: text must be non-empty"}`),
		wantSystemic: false,
		wantInError:  "text must be non-empty",
	},

	// --- systemic: not this alert's fault, stop the run ---
	{
		name:         "429 is systemic and says retry_after",
		handler:      answerWith(http.StatusTooManyRequests, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 35","parameters":{"retry_after":35}}`),
		wantSystemic: true,
		wantInError:  "retry after 35 s",
	},
	{
		name:         "429 that does not say how long to wait is still systemic",
		handler:      answerWith(http.StatusTooManyRequests, `Too Many Requests`),
		wantSystemic: true,
		wantInError:  "rate limited (429): ",
	},
	{
		name:         "401 bad token is systemic",
		handler:      answerWith(http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized"}`),
		wantSystemic: true,
		wantInError:  TokenEnv,
	},
	{
		name:         "400 chat not found is systemic",
		handler:      answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`),
		wantSystemic: true,
		wantInError:  ChatIDEnv,
	},
	{
		name:         "400 group upgraded to a supergroup is systemic",
		handler:      answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-1001234567890}}`),
		wantSystemic: true,
		wantInError:  ChatIDEnv,
	},
	{
		name:         "400 not enough rights is systemic",
		handler:      answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: not enough rights to send text messages to the chat"}`),
		wantSystemic: true,
		wantInError:  "not enough rights",
	},
	{
		name:         "unknown 400 also points at the job's text",
		handler:      answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: some new reason"}`),
		wantSystemic: true,
		wantInError:  "this job's text",
	},
	{
		name:         "403 bot blocked by the owner is systemic",
		handler:      answerWith(http.StatusForbidden, `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`),
		wantSystemic: true,
		wantInError:  "bot was blocked",
	},
	{
		name:         "404 malformed token is systemic",
		handler:      answerWith(http.StatusNotFound, `{"ok":false,"error_code":404,"description":"Not Found"}`),
		wantSystemic: true,
		wantInError:  TokenEnv,
	},

	{
		name:         "500 Telegram down is systemic",
		handler:      answerWith(http.StatusInternalServerError, `{"ok":false,"error_code":500,"description":"Internal Server Error"}`),
		wantSystemic: true,
		wantInError:  "status 500",
	},
	{
		name:         "502 with an HTML page is systemic",
		handler:      answerWith(http.StatusBadGateway, `<html>Bad Gateway</html>`),
		wantSystemic: true,
		wantInError:  "status 502",
	},
	{
		name:         "200 that is not ok is systemic",
		handler:      answerWith(http.StatusOK, `{"ok":false}`),
		wantSystemic: true,
		wantInError:  "status 200: no description",
	},
}

func TestSend_Failures(t *testing.T) {
	for _, test := range failures {
		t.Run(test.name, func(t *testing.T) {
			sender, _ := newFakeTelegram(t, test.handler)

			_, err := sender.Send(context.Background(), exampleAlert())

			if err == nil {
				t.Fatal("Send: no error, want one")
			}
			if got := errors.Is(err, match.ErrNotifySystemic); got != test.wantSystemic {
				t.Errorf("systemic = %v, want %v: %v", got, test.wantSystemic, err)
			}
			if !strings.Contains(err.Error(), test.wantInError) {
				t.Errorf("error %q does not say %q", err, test.wantInError)
			}
			if !strings.Contains(err.Error(), "job 4812") {
				t.Errorf("error %q does not name the job", err)
			}
		})
	}
}

// newTimeoutSender returns a sender whose fake Telegram never answers, so
// every request runs into the client's timeout.
func newTimeoutSender(t *testing.T) *Sender {
	t.Helper()
	sender, _ := newFakeTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // never answer; the client gives up
	})
	sender.httpClient.Timeout = 50 * time.Millisecond
	return sender
}

// newNoConnectionSender returns a sender pointed at an address where
// nothing listens.
func newNoConnectionSender() *Sender {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	sender := NewSender(nil, testToken, testChatID)
	sender.baseURL = server.URL
	return sender
}

func TestSend_TimeoutIsSystemic(t *testing.T) {
	_, err := newTimeoutSender(t).Send(context.Background(), exampleAlert())

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send: %v, want a timeout (context.DeadlineExceeded)", err)
	}
	if !errors.Is(err, match.ErrNotifySystemic) {
		t.Errorf("timeout is for this alert only, want systemic: %v", err)
	}
	if !strings.Contains(err.Error(), "job 4812") {
		t.Errorf("error %q does not name the job", err)
	}
}

func TestSend_NoConnectionIsSystemic(t *testing.T) {
	_, err := newNoConnectionSender().Send(context.Background(), exampleAlert())

	if !errors.Is(err, match.ErrNotifySystemic) {
		t.Errorf("Send: %v, want a systemic error", err)
	}
}

func TestSend_BadCharacterInTheTokenIsSystemic(t *testing.T) {
	sender := NewSender(nil, testToken+"\x7f", testChatID) // a control character: the URL does not parse

	_, err := sender.Send(context.Background(), exampleAlert())

	if !errors.Is(err, match.ErrNotifySystemic) {
		t.Fatalf("Send: %v, want a systemic error", err)
	}
	if !strings.Contains(err.Error(), TokenEnv) {
		t.Errorf("error %q does not say to check %s", err, TokenEnv)
	}
}

// sendResult is what one Send returned.
type sendResult struct {
	facts match.AlertSendFacts
	err   error
}

// sendOnce sends exampleAlert once and keeps both results.
func sendOnce(sender *Sender) sendResult {
	facts, err := sender.Send(context.Background(), exampleAlert())
	return sendResult{facts: facts, err: err}
}

// TestSend_TokenAndChatIDAreNeverInAnErrorFactsOrALogLine sends one alert
// into every failure, plus a timeout, no connection and a token with a bad
// character, and checks each error string, the facts (they land in
// alert_sends, #59) and everything logged meanwhile. The package logs
// nothing today; the log check guards a log line added later.
func TestSend_TokenAndChatIDAreNeverInAnErrorFactsOrALogLine(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	var results []sendResult
	for _, test := range failures {
		sender, _ := newFakeTelegram(t, test.handler)
		results = append(results, sendOnce(sender))
	}

	results = append(results, sendOnce(newTimeoutSender(t)))
	results = append(results, sendOnce(newNoConnectionSender()))

	badToken := testToken + "\x7f" // a control character: the URL does not parse
	results = append(results, sendOnce(NewSender(nil, badToken, testChatID)))

	okSender, _ := newFakeTelegram(t, answerWith(http.StatusOK, okAnswer))
	okResult := sendOnce(okSender)

	for i, result := range results {
		if result.err == nil {
			t.Errorf("case %d: no error, want one", i)
			continue
		}
		if strings.Contains(result.err.Error(), testToken) || strings.Contains(result.err.Error(), "TEST-token") {
			t.Errorf("case %d: token in error: %v", i, result.err)
		}
		if strings.Contains(result.err.Error(), testChatID) {
			t.Errorf("case %d: chat ID in error: %v", i, result.err)
		}
	}
	for i, result := range append(results, okResult) {
		if facts := fmt.Sprintf("%+v", result.facts); strings.Contains(facts, "TEST-token") || strings.Contains(facts, testChatID) {
			t.Errorf("case %d: token or chat ID in the facts: %s", i, facts)
		}
	}
	if strings.Contains(logged.String(), "TEST-token") || strings.Contains(logged.String(), testChatID) {
		t.Errorf("token or chat ID in a log line: %s", logged.String())
	}
}

// --- the facts of a send, for alert_sends (#59) ---

func TestSend_FactsOfASendThatWorked(t *testing.T) {
	sender, _ := newFakeTelegram(t, answerWith(http.StatusOK, `{"ok":true,"result":{"message_id":4711}}`))

	facts, err := sender.Send(context.Background(), exampleAlert())

	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	want := match.AlertSendFacts{MessageText: FormatAlert(exampleAlert()), HTTPStatus: http.StatusOK, TelegramMessageID: 4711}
	if facts != want {
		t.Errorf("facts:\n got  %+v\n want %+v", facts, want)
	}
}

// A result without a message id still is a send that worked: only the id
// is missing.
func TestSend_ResultWithoutMessageIDStillWorks(t *testing.T) {
	sender, _ := newFakeTelegram(t, answerWith(http.StatusOK, `{"ok":true,"result":true}`))

	facts, err := sender.Send(context.Background(), exampleAlert())

	if err != nil || facts.HTTPStatus != http.StatusOK || facts.TelegramMessageID != 0 {
		t.Errorf("facts %+v, err %v; want status 200, message id 0, no error", facts, err)
	}
}

func TestSend_FactsComeBackWithAnError(t *testing.T) {
	text := FormatAlert(exampleAlert())
	tooLong := answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`)
	tests := []struct {
		name   string
		sender func(t *testing.T) *Sender
		want   match.AlertSendFacts
	}{
		{
			name:   "Telegram rejected the text: the text and the status, no message id",
			sender: func(t *testing.T) *Sender { s, _ := newFakeTelegram(t, tooLong); return s },
			want:   match.AlertSendFacts{MessageText: text, HTTPStatus: http.StatusBadRequest},
		},
		{
			name: "a systemic error with an answer: the status, no message id",
			sender: func(t *testing.T) *Sender {
				s, _ := newFakeTelegram(t, answerWith(http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized"}`))
				return s
			},
			want: match.AlertSendFacts{MessageText: text, HTTPStatus: http.StatusUnauthorized},
		},
		{
			name:   "no answer came: the text only, status 0",
			sender: func(*testing.T) *Sender { return newNoConnectionSender() },
			want:   match.AlertSendFacts{MessageText: text},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			facts, err := test.sender(t).Send(context.Background(), exampleAlert())

			if err == nil {
				t.Fatal("Send: no error, want one")
			}
			if facts != test.want {
				t.Errorf("facts:\n got  %+v\n want %+v", facts, test.want)
			}
		})
	}
}

func TestNewSenderFromEnv(t *testing.T) {
	tests := []struct {
		name              string
		token             string
		chatID            string
		wantSender        bool
		wantNotConfigured bool   // errors.Is(err, ErrNotConfigured)
		wantMissing       string // the variable the error must say is missing; "" = no such error
	}{
		{name: "both set: a sender", token: testToken, chatID: testChatID, wantSender: true},
		{name: "neither set: not configured", wantNotConfigured: true},
		{name: "spaces only count as not set", token: "  ", chatID: " ", wantNotConfigured: true},
		{name: "only the chat ID: the token is missing", chatID: testChatID, wantMissing: TokenEnv},
		{name: "only the token: the chat ID is missing", token: testToken, wantMissing: ChatIDEnv},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(TokenEnv, test.token)
			t.Setenv(ChatIDEnv, test.chatID)

			sender, err := NewSenderFromEnv(nil)

			if got := sender != nil; got != test.wantSender {
				t.Errorf("got a sender = %v, want %v (err %v)", got, test.wantSender, err)
			}
			if got := errors.Is(err, ErrNotConfigured); got != test.wantNotConfigured {
				t.Errorf("ErrNotConfigured = %v, want %v (err %v)", got, test.wantNotConfigured, err)
			}
			if want := test.wantMissing + " is missing"; test.wantMissing != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("error %v does not say %q", err, want)
			}
			if err != nil && strings.Contains(err.Error(), "TEST-token") {
				t.Errorf("token in error: %v", err)
			}
			if sender != nil && (sender.token != test.token || sender.chatID != test.chatID) {
				t.Errorf("sender has token/chat %q/%q, want the variables' values", sender.token, sender.chatID)
			}
		})
	}
}
