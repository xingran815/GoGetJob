package telegram

// Rules of the sender (issue #43), checked here against a fake Telegram
// (httptest):
//
//   - One alert = one POST to /bot<token>/sendMessage with the chat ID and
//     the message of buildMessage: text, bold title (entities), sound,
//     buttons; no parse_mode; no link preview.
//   - Refused buttons (#71): a 400 that blames neither the text nor the
//     chat ID. The alert then goes out again with the addresses as text,
//     and if that is refused too, also without like and dislike (#73). Only
//     the last answer decides how the send ended.
//   - For this alert only: a 400 that says the text is wrong ("message is
//     too long", an empty text).
//   - Unclear (wraps match.ErrNotifyUnclear: the stage lets the next send
//     decide): any other 400, refused without buttons too. It may be this
//     alert's text or a chat problem nobody has seen yet.
//   - Systemic (wraps match.ErrNotifySystemic: the stage stops, no try is
//     counted): every other failure. 429 (the error says retry_after), 401,
//     403, 404, a 400 that blames the chat ("chat not found", "not enough
//     rights", a group upgraded to a supergroup), a 5xx, an answer that is
//     not JSON, a timeout, no connection, a bad character in the token.
//   - The token is never in an error string or a log line; neither the
//     token nor the chat ID is in the facts Send returns.
//   - Send returns its facts also with an error (#59): text, sound and
//     buttons always, the status when an answer came, the message id when
//     the send worked. They are those of the last request.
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
	"reflect"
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
	return newFakeTelegramByBody(t, func(map[string]any) http.HandlerFunc { return handler })
}

// newFakeTelegramByBody is newFakeTelegram with an answer that depends on
// the request's JSON body: chooseHandler picks it.
func newFakeTelegramByBody(t *testing.T, chooseHandler func(body map[string]any) http.HandlerFunc) (*Sender, *fakeTelegram) {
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
		chooseHandler(body)(w, r)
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

// sendOK sends one alert to a fake Telegram that takes it, and returns the
// body of the one request.
func sendOK(t *testing.T, alert match.Alert) map[string]any {
	t.Helper()
	sender, fake := newFakeTelegram(t, answerWith(http.StatusOK, okAnswer))
	if _, err := sender.Send(context.Background(), alert); err != nil {
		t.Fatalf("Send: %v", err)
	}
	requests := fake.sent()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	return requests[0].body
}

func TestSend_OneAlertIsOneSendMessage(t *testing.T) {
	sender, fake := newFakeTelegram(t, answerWith(http.StatusOK, okAnswer))

	if _, err := sender.Send(context.Background(), topFitAlert()); err != nil {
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
}

// The whole body, with the field names of the Bot API. The title is bold:
// it starts after "🟢 TOP FIT 8.6" (🟢 counts as 2) and the line break.
func TestSend_BodyOfATopFit(t *testing.T) {
	alert := topFitAlert()
	want := map[string]any{
		"chat_id":  testChatID,
		"text":     buildMessage(alert).text,
		"entities": []any{map[string]any{"type": "bold", "offset": 15.0, "length": float64(len(alert.Title))}},
		"reply_markup": map[string]any{"inline_keyboard": []any{
			[]any{
				map[string]any{"text": "Open posting", "url": alert.PostingURL},
				map[string]any{"text": "Details", "url": alert.JobPageURL},
			},
			[]any{
				map[string]any{"text": "👍 Like", "callback_data": "like:4812"},
				map[string]any{"text": "👎 Not for me", "callback_data": "dislike:4812"},
			},
		}},
		"disable_notification": false, // it rings
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if got := sendOK(t, alert); !reflect.DeepEqual(got, want) {
		t.Errorf("body:\n got  %v\n want %v", got, want)
	}
}

func TestSend_BodyOfAnotherAlertIsSilentAndHasNoEmptyFields(t *testing.T) {
	alert := normalAlert()
	alert.PostingURL, alert.JobPageURL = "", ""
	want := map[string]any{
		"chat_id": testChatID,
		"text":    buildMessage(alert).text,
		"reply_markup": map[string]any{"inline_keyboard": []any{[]any{ // no empty row for the addresses
			map[string]any{"text": "👍 Like", "callback_data": "like:4813"},
			map[string]any{"text": "👎 Not for me", "callback_data": "dislike:4813"},
		}}},
		"disable_notification": true,
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if got := sendOK(t, alert); !reflect.DeepEqual(got, want) {
		t.Errorf("body:\n got  %v\n want %v", got, want)
	}
}

func TestSend_MarkupArrivesUnchanged(t *testing.T) {
	alert := topFitAlert()
	alert.Title = "<b>Staff</b> *GPU* Engineer" // made up

	text, _ := sendOK(t, alert)["text"].(string)

	if !strings.Contains(text, "<b>Staff</b> *GPU* Engineer") {
		t.Errorf("text = %q, want the title unchanged", text)
	}
}

// --- refused buttons (#71) ---

// wrongHTTPURL is what Telegram says about a button whose host name has no dot.
const wrongHTTPURL = "Bad Request: inline keyboard button URL 'http://examplehost:8080/jobs/4812' is invalid: Wrong HTTP URL"

// answerError answers every request with an error the way Telegram writes it.
func answerError(status int, description string) http.HandlerFunc {
	return answerWith(status, fmt.Sprintf(`{"ok":false,"error_code":%d,"description":%q}`, status, description))
}

// refuseButtons answers a request that has a button with key ("url" or
// "callback_data") with a 400 that says refusal, and every other one with
// next.
func refuseButtons(key, refusal string, next http.HandlerFunc) func(body map[string]any) http.HandlerFunc {
	return func(body map[string]any) http.HandlerFunc {
		if buttons, _ := json.Marshal(body["reply_markup"]); strings.Contains(string(buttons), `"`+key+`":`) {
			return answerError(http.StatusBadRequest, refusal)
		}
		return next
	}
}

func TestSend_RefusedButtonsLeadToOneAlertWithTheAddressesAsText(t *testing.T) {
	tests := []struct {
		name    string
		refusal string // Telegram's description
	}{
		{"a host name without a dot", wrongHTTPURL},
		{"the short wording", "Bad Request: BUTTON_URL_INVALID"},
		{"a wording nobody has seen yet", "Bad Request: some new reason"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sender, fake := newFakeTelegramByBody(t, refuseButtons("url", test.refusal, answerWith(http.StatusOK, `{"ok":true,"result":{"message_id":4711}}`)))
			alert := topFitAlert()

			facts, err := sender.Send(context.Background(), alert)

			if err != nil {
				t.Fatalf("Send: %v, want no error: a button never costs an alert", err)
			}
			requests := fake.sent()
			if len(requests) != 2 {
				t.Fatalf("requests = %d, want 2: the refused one and one more", len(requests))
			}
			second := requests[1].body
			wantText := buildMessage(alert).withAddressesAsText().text
			if second["text"] != wantText {
				t.Errorf("second text:\n got:\n%v\nwant:\n%s", second["text"], wantText)
			}
			if !reflect.DeepEqual(second["entities"], requests[0].body["entities"]) || second["disable_notification"] != false {
				t.Errorf("second request: entities %v, disable_notification %v; want bold and sound as in the first", second["entities"], second["disable_notification"])
			}
			wantFacts := match.AlertSendFacts{MessageText: wantText, ButtonsJSON: topFitFeedbackRow, ButtonsRefused: test.refusal, HTTPStatus: http.StatusOK, TelegramMessageID: 4711}
			if facts != wantFacts {
				t.Errorf("facts:\n got  %+v\n want %+v", facts, wantFacts)
			}
		})
	}
}

func TestSend_RefusedLikeAndDislikeStillLeadToOneAlert(t *testing.T) {
	const refusal = "Bad Request: BUTTON_DATA_INVALID"
	noLinks := topFitAlert()
	noLinks.PostingURL, noLinks.JobPageURL = "", ""
	tests := []struct {
		name         string
		alert        match.Alert
		wantRequests int
	}{
		{"the third request has no buttons", topFitAlert(), 3},
		{"without links the second one has none", noLinks, 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sender, fake := newFakeTelegramByBody(t, refuseButtons("callback_data", refusal, answerWith(http.StatusOK, okAnswer)))

			facts, err := sender.Send(context.Background(), test.alert)

			if err != nil || len(fake.sent()) != test.wantRequests {
				t.Fatalf("err = %v after %d requests, want none after %d", err, len(fake.sent()), test.wantRequests)
			}
			wantFacts := match.AlertSendFacts{MessageText: buildMessage(test.alert).withAddressesAsText().text,
				ButtonsRefused: refusal, HTTPStatus: http.StatusOK, TelegramMessageID: 1}
			if facts != wantFacts {
				t.Errorf("facts:\n got  %+v\n want %+v", facts, wantFacts)
			}
		})
	}
}

// Not the buttons' fault, as the next request shows: the last answer decides.
func TestSend_LastRequestThatFailsDecidesTheError(t *testing.T) {
	tests := []struct {
		name         string
		next         http.HandlerFunc // the answer to every request without links
		wantStatus   int
		wantSystemic bool
		wantUnclear  bool
		wantButtons  string // of the last request
		wantRequests int
	}{
		{"the chat is the problem", answerError(http.StatusBadRequest, "Bad Request: not enough rights"), http.StatusBadRequest, true, false, topFitFeedbackRow, 2},
		{"another unknown 400", answerError(http.StatusBadRequest, "Bad Request: some new reason"), http.StatusBadRequest, false, true, "", 3},
		{"the text is too long with the addresses", answerError(http.StatusBadRequest, "Bad Request: message is too long"), http.StatusBadRequest, false, false, topFitFeedbackRow, 2},
		{"Telegram is down", answerError(http.StatusInternalServerError, "Internal Server Error"), http.StatusInternalServerError, true, false, topFitFeedbackRow, 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sender, fake := newFakeTelegramByBody(t, refuseButtons("url", wrongHTTPURL, test.next))

			facts, err := sender.Send(context.Background(), topFitAlert())

			if err == nil || errors.Is(err, match.ErrNotifySystemic) != test.wantSystemic || errors.Is(err, match.ErrNotifyUnclear) != test.wantUnclear {
				t.Errorf("err = %v, want one with systemic = %v, unclear = %v", err, test.wantSystemic, test.wantUnclear)
			}
			if n := len(fake.sent()); n != test.wantRequests {
				t.Errorf("requests = %d, want %d", n, test.wantRequests)
			}
			if facts.HTTPStatus != test.wantStatus || !strings.Contains(facts.ButtonsRefused, "Wrong HTTP URL") || facts.ButtonsJSON != test.wantButtons {
				t.Errorf("facts %+v, want status %d, why the buttons were refused, and the buttons %q", facts, test.wantStatus, test.wantButtons)
			}
		})
	}
}

func TestSend_SameRefusalWithoutButtonsDoesNotBlameTheButtons(t *testing.T) {
	sender, fake := newFakeTelegram(t, answerError(http.StatusBadRequest, "Bad Request: some new reason"))

	facts, err := sender.Send(context.Background(), topFitAlert())

	if !errors.Is(err, match.ErrNotifyUnclear) || errors.Is(err, match.ErrNotifySystemic) || len(fake.sent()) != 3 {
		t.Errorf("err = %v after %d requests, want an unclear (not systemic) error after 3", err, len(fake.sent()))
	}
	if facts.ButtonsRefused != "" {
		t.Errorf("ButtonsRefused = %q, want it empty: Telegram said the same without buttons", facts.ButtonsRefused)
	}
}

func TestSend_NoSecondRequestWhenTheButtonsCannotBeTheReason(t *testing.T) {
	tests := []struct {
		name    string
		alert   match.Alert
		handler http.HandlerFunc
	}{
		{"Telegram rejected the text", topFitAlert(), answerError(http.StatusBadRequest, "Bad Request: message is too long")},
		{"wrong chat ID", topFitAlert(), answerError(http.StatusBadRequest, "Bad Request: chat not found")},
		{"bad token", topFitAlert(), answerError(http.StatusUnauthorized, "Unauthorized")},
		{"rate limit", topFitAlert(), answerError(http.StatusTooManyRequests, "Too Many Requests")},
		{"Telegram is down: the alert may be out", topFitAlert(), answerError(http.StatusInternalServerError, "Internal Server Error")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sender, fake := newFakeTelegram(t, test.handler)

			facts, err := sender.Send(context.Background(), test.alert)

			if err == nil || facts.ButtonsRefused != "" {
				t.Errorf("err %v, ButtonsRefused %q; want an error and no refused buttons", err, facts.ButtonsRefused)
			}
			if n := len(fake.sent()); n != 1 {
				t.Errorf("requests = %d, want 1", n)
			}
		})
	}
}

// failures are the answers Send must turn into an error, and whether that
// error is systemic. Bodies are as Telegram sends them.
var failures = []struct {
	name         string
	handler      http.HandlerFunc
	wantSystemic bool
	wantUnclear  bool   // wraps match.ErrNotifyUnclear: the next send decides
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
		name:        "unknown 400 is unclear and points at the job's text",
		handler:     answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: some new reason"}`),
		wantUnclear: true,
		wantInError: "this message's text",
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

			_, err := sender.Send(context.Background(), topFitAlert())

			if err == nil {
				t.Fatal("Send: no error, want one")
			}
			if got := errors.Is(err, match.ErrNotifySystemic); got != test.wantSystemic {
				t.Errorf("systemic = %v, want %v: %v", got, test.wantSystemic, err)
			}
			if got := errors.Is(err, match.ErrNotifyUnclear); got != test.wantUnclear {
				t.Errorf("unclear = %v, want %v: %v", got, test.wantUnclear, err)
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
	_, err := newTimeoutSender(t).Send(context.Background(), topFitAlert())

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
	_, err := newNoConnectionSender().Send(context.Background(), topFitAlert())

	if !errors.Is(err, match.ErrNotifySystemic) {
		t.Errorf("Send: %v, want a systemic error", err)
	}
}

func TestSend_BadCharacterInTheTokenIsSystemic(t *testing.T) {
	sender := NewSender(nil, testToken+"\x7f", testChatID) // a control character: the URL does not parse

	_, err := sender.Send(context.Background(), topFitAlert())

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

// sendOnce sends topFitAlert once and keeps both results.
func sendOnce(sender *Sender) sendResult {
	facts, err := sender.Send(context.Background(), topFitAlert())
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

	facts, err := sender.Send(context.Background(), topFitAlert())

	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	want := match.AlertSendFacts{
		MessageText:       buildMessage(topFitAlert()).text,
		ButtonsJSON:       topFitButtonsJSON,
		HTTPStatus:        http.StatusOK,
		TelegramMessageID: 4711,
	}
	if facts != want {
		t.Errorf("facts:\n got  %+v\n want %+v", facts, want)
	}
}

// The buttons of topFitAlert as Telegram gets them: the links, then like
// and dislike. Without the links only the second row is left.
const (
	topFitButtonsJSON = `[[{"text":"Open posting","url":"https://jobs.example.com/4812"},` +
		`{"text":"Details","url":"http://gogetjob.example:8080/jobs/4812"}],` +
		`[{"text":"👍 Like","callback_data":"like:4812"},{"text":"👎 Not for me","callback_data":"dislike:4812"}]]`
	topFitFeedbackRow = `[[{"text":"👍 Like","callback_data":"like:4812"},{"text":"👎 Not for me","callback_data":"dislike:4812"}]]`
)

func TestSend_FactsSayThatAnAlertWasSilent(t *testing.T) {
	sender, _ := newFakeTelegram(t, answerWith(http.StatusOK, okAnswer))

	facts, err := sender.Send(context.Background(), normalAlert())

	if err != nil || !facts.IsSilent {
		t.Errorf("facts %+v, err %v; want IsSilent, no error", facts, err)
	}
}

// A result without a message id still is a send that worked: only the id
// is missing.
func TestSend_ResultWithoutMessageIDStillWorks(t *testing.T) {
	sender, _ := newFakeTelegram(t, answerWith(http.StatusOK, `{"ok":true,"result":true}`))

	facts, err := sender.Send(context.Background(), topFitAlert())

	if err != nil || facts.HTTPStatus != http.StatusOK || facts.TelegramMessageID != 0 {
		t.Errorf("facts %+v, err %v; want status 200, message id 0, no error", facts, err)
	}
}

func TestSend_FactsComeBackWithAnError(t *testing.T) {
	text := buildMessage(topFitAlert()).text
	tooLong := answerWith(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`)
	tests := []struct {
		name   string
		sender func(t *testing.T) *Sender
		want   match.AlertSendFacts
	}{
		{
			name:   "Telegram rejected the text: the text and the status, no message id",
			sender: func(t *testing.T) *Sender { s, _ := newFakeTelegram(t, tooLong); return s },
			want:   match.AlertSendFacts{MessageText: text, ButtonsJSON: topFitButtonsJSON, HTTPStatus: http.StatusBadRequest},
		},
		{
			name: "a systemic error with an answer: the status, no message id",
			sender: func(t *testing.T) *Sender {
				s, _ := newFakeTelegram(t, answerWith(http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized"}`))
				return s
			},
			want: match.AlertSendFacts{MessageText: text, ButtonsJSON: topFitButtonsJSON, HTTPStatus: http.StatusUnauthorized},
		},
		{
			name:   "no answer came: text and buttons, status 0",
			sender: func(*testing.T) *Sender { return newNoConnectionSender() },
			want:   match.AlertSendFacts{MessageText: text, ButtonsJSON: topFitButtonsJSON},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			facts, err := test.sender(t).Send(context.Background(), topFitAlert())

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
