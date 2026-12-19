package telegram

// The sender: one Bot API request per alert, and a second one when Telegram
// refuses the buttons. Rules and their tests are at the top of
// sender_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"gogetjob/internal/match"
)

// The two environment variables the sender reads. They are never in
// config.yaml: config.yaml is copied around, the token is a password.
const (
	TokenEnv  = "TELEGRAM_BOT_TOKEN" // from BotFather, e.g. "123456:ABC-..."
	ChatIDEnv = "TELEGRAM_CHAT_ID"   // the owner's chat with the bot, e.g. "123456789"
)

// apiBaseURL is the Telegram Bot API; the tests use an httptest server.
const apiBaseURL = "https://api.telegram.org"

// defaultTimeout is the deadline of one request when the caller gives no
// http.Client. A sendMessage answer takes well under a second.
const defaultTimeout = 10 * time.Second

// maxAnswerBytes caps how much of Telegram's answer is read. A sendMessage
// answer repeats the message, so it is a few KB.
const maxAnswerBytes = 1 << 20 // 1 MiB

// ErrNotConfigured means neither TokenEnv nor ChatIDEnv is set: the owner
// has no bot yet, so there is nothing to send to.
var ErrNotConfigured = errors.New("telegram: " + TokenEnv + " and " + ChatIDEnv + " are not set")

// Sender sends alerts to one Telegram chat through a bot. It is the
// notify stage's match.Sender.
type Sender struct {
	httpClient *http.Client
	baseURL    string // apiBaseURL; a test server in tests
	token      string // the bot token: part of every request URL, so never in an error or a log line
	chatID     string // where the alerts go
}

// sendMessageRequest is the body of a sendMessage request. There is no
// parse_mode: the text is plain, so "<b>" or "*" from a job arrive as
// they are and cannot hide a link behind other text. Bold comes from
// entities. (Telegram still turns a bare URL into a link.)
type sendMessageRequest struct {
	ChatID      string             `json:"chat_id"` // a number as text is fine, e.g. "123456789"
	Text        string             `json:"text"`
	Entities    []messageEntity    `json:"entities,omitempty"`
	ReplyMarkup *replyMarkup       `json:"reply_markup,omitempty"` // nil = no buttons
	IsSilent    bool               `json:"disable_notification"`
	LinkPreview linkPreviewOptions `json:"link_preview_options"`
}

// replyMarkup holds the buttons below a message.
type replyMarkup struct {
	InlineKeyboard json.RawMessage `json:"inline_keyboard"` // a list of rows, each a list of buttons
}

// linkPreviewOptions turns off the card Telegram adds for the first URL:
// it repeats the first line, and Telegram's servers would fetch the URL.
type linkPreviewOptions struct {
	IsDisabled bool `json:"is_disabled"` // always true
}

// apiAnswer is Telegram's answer to any request:
//
//	{"ok":true,"result":{...}}
//	{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 35","parameters":{"retry_after":35}}
type apiAnswer struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`      // the sent Message; read only for its id (messageIDOf)
	Description string          `json:"description"` // why it failed, e.g. "Bad Request: chat not found"
	Parameters  struct {
		RetryAfter int `json:"retry_after"` // seconds to wait after a 429
	} `json:"parameters"`
}

// compile-time interface check: Sender is a match.Sender.
var _ match.Sender = (*Sender)(nil)

// NewSender returns a sender that posts to chatID with the bot token.
// Neither may be empty (NewSenderFromEnv checks that). A nil httpClient
// means one with defaultTimeout.
func NewSender(httpClient *http.Client, token, chatID string) *Sender {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	return &Sender{
		httpClient: httpClient,
		baseURL:    apiBaseURL,
		token:      token,
		chatID:     chatID,
	}
}

// NewSenderFromEnv returns a sender set up by TokenEnv and ChatIDEnv.
//
//	both set     → the sender
//	neither set  → ErrNotConfigured: no bot yet, no alerts
//	only one set → an error that names the missing one (never the value)
func NewSenderFromEnv(httpClient *http.Client) (*Sender, error) {
	token := strings.TrimSpace(os.Getenv(TokenEnv))
	chatID := strings.TrimSpace(os.Getenv(ChatIDEnv))
	switch {
	case token == "" && chatID == "":
		return nil, ErrNotConfigured
	case token == "":
		return nil, fmt.Errorf("telegram: %s is missing (%s is set): set both, or neither", TokenEnv, ChatIDEnv)
	case chatID == "":
		return nil, fmt.Errorf("telegram: %s is missing (%s is set): set both, or neither", ChatIDEnv, TokenEnv)
	}
	return NewSender(httpClient, token, chatID), nil
}

// Send sends one alert as one sendMessage request, within the HTTP
// client's timeout. When Telegram refuses it for a reason that may be a
// button, the alert goes out once more with the addresses as text: a button
// never costs an alert. A refused request delivered nothing, so there is no
// double alert.
//
// A rejected text is this alert's error; a 400 that may be the text or the
// chat wraps match.ErrNotifyUnclear; every other failure wraps
// match.ErrNotifySystemic (see sortAnswer), so an outage never uses up the
// tries of the best jobs. When ctx ends during the request, the error wraps
// it too: the stage checks ctx.Err() itself.
//
// The facts come back with an error too: text, sound and buttons always,
// the status when an answer came, the message id when the send worked (#59).
// They and the error are those of the last request.
func (s *Sender) Send(ctx context.Context, alert match.Alert) (match.AlertSendFacts, error) {
	message := buildMessage(alert)
	facts, err := s.sendMessage(ctx, alert.JobID, message)

	var refusal *badRequestError
	if len(message.buttons) == 0 || !errors.As(err, &refusal) {
		return facts, err
	}
	facts, err = s.sendMessage(ctx, alert.JobID, message.withAddressesAsText())
	var secondRefusal *badRequestError
	if errors.As(err, &secondRefusal) && secondRefusal.description == refusal.description {
		return facts, err // refused without buttons too: they were not the reason
	}
	facts.ButtonsRefused = refusal.description
	return facts, err
}

// sendMessage sends one sendMessage request with the alert of job jobID.
func (s *Sender) sendMessage(ctx context.Context, jobID int64, message alertMessage) (match.AlertSendFacts, error) {
	facts := match.AlertSendFacts{MessageText: message.text, IsSilent: message.isSilent}
	request := sendMessageRequest{
		ChatID:      s.chatID,
		Text:        message.text,
		Entities:    message.entities,
		IsSilent:    message.isSilent,
		LinkPreview: linkPreviewOptions{IsDisabled: true},
	}
	if len(message.buttons) > 0 {
		keyboard, err := json.Marshal([][]linkButton{message.buttons}) // one row
		if err != nil {
			return facts, fmt.Errorf("telegram: job %d: encode buttons: %w", jobID, err)
		}
		request.ReplyMarkup = &replyMarkup{InlineKeyboard: keyboard}
		facts.ButtonsJSON = string(keyboard)
	}
	body, err := json.Marshal(request)
	if err != nil {
		return facts, fmt.Errorf("telegram: job %d: encode request: %w", jobID, err)
	}
	requestURL := s.baseURL + "/bot" + s.token + "/sendMessage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, bytes.NewReader(body))
	if err != nil {
		// A bad character in the token: url.Parse's error holds the URL.
		return facts, fmt.Errorf("telegram: job %d: build request, check %s: %w: %w", jobID, TokenEnv, match.ErrNotifySystemic, withoutURL(err))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		// No answer: the network, DNS or Telegram is down, or the timeout.
		return facts, fmt.Errorf("telegram: job %d: send: %w: %w", jobID, match.ErrNotifySystemic, withoutURL(err))
	}
	defer resp.Body.Close()

	facts.HTTPStatus = resp.StatusCode
	facts.TelegramMessageID, err = sortAnswer(resp)
	if err != nil {
		return facts, fmt.Errorf("telegram: job %d: %w", jobID, err)
	}
	return facts, nil
}

// withoutURL drops the request URL, and with it the token, from an error of
// http.Client.Do: a *url.Error prints as `Post "https://.../bot<token>/...":
// <reason>`. Only the reason is kept, so errors.Is still finds a timeout
// (context.DeadlineExceeded) underneath.
func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// textRejections are the parts of a 400's description that say the text
// itself is wrong: "Bad Request: message is too long". Only these are
// surely one alert's fault. chatProblems surely blame the chat; any other
// 400 is unclear (badRequestError).
var textRejections = []string{
	"message is too long",
	"message text is empty",
	"text must be non-empty",
}

// chatProblems are the 400 descriptions that blame the chat, not the alert:
// every alert would get them, so they are systemic. Another 400 is unclear
// (badRequestError).
var chatProblems = []string{
	"chat not found",
	"group chat was upgraded to a supergroup chat",
	"not enough rights",
}

// badRequestError is a 400 that blames neither the text (textRejections)
// nor the chat (chatProblems). With buttons in the request it may be
// about them ("inline keyboard button URL '…' is invalid"): Send then tries
// once more without. It does not look for such words: a new wording must
// not cost an alert. Refused without buttons too, it is unclear whether the
// alert's text or the chat is at fault (match.ErrNotifyUnclear).
type badRequestError struct {
	description string // Telegram's, e.g. "Bad Request: BUTTON_URL_INVALID"
}

// Error says what to check when the buttons were not the reason.
func (e *badRequestError) Error() string {
	return fmt.Sprintf("bad request (400: %s): this job's text, or the chat if the next job gets it too (check %s)", e.description, ChatIDEnv)
}

// sortAnswer reads Telegram's answer: the sent message's id when it
// worked, else it puts the failure on one of three piles (the rule of the
// notify stage's Sender, #41):
//
//	400 with a textRejections description → this alert only: Telegram
//	                                        rejected its text
//	any other 400 but chatProblems       → unclear (badRequestError, wraps
//	                                        match.ErrNotifyUnclear): this alert's
//	                                        text or the chat; the stage lets the
//	                                        next send decide
//	anything else                         → systemic (wraps match.ErrNotifySystemic):
//	                                        chatProblems, 401, 403, 404, 429,
//	                                        5xx, an answer that is not JSON
func sortAnswer(resp *http.Response) (telegramMessageID int64, err error) {
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return 0, fmt.Errorf("status %d: read answer: %w: %w", resp.StatusCode, match.ErrNotifySystemic, err)
	}
	var answer apiAnswer
	decodeErr := json.Unmarshal(data, &answer)
	if answer.Description == "" {
		answer.Description = "no description"
	}

	switch status := resp.StatusCode; {
	case status == http.StatusOK && decodeErr == nil && answer.OK:
		return messageIDOf(answer.Result), nil
	case status == http.StatusBadRequest && containsAny(answer.Description, chatProblems):
		return 0, fmt.Errorf("the chat refused the message (400: %s), check %s: %w", answer.Description, ChatIDEnv, match.ErrNotifySystemic)
	case status == http.StatusBadRequest && isTextRejected(answer.Description):
		return 0, fmt.Errorf("rejected by Telegram (400: %s)", answer.Description)
	case status == http.StatusBadRequest:
		return 0, fmt.Errorf("%w: %w", &badRequestError{description: answer.Description}, match.ErrNotifyUnclear)
	case status == http.StatusTooManyRequests:
		return 0, fmt.Errorf("rate limited (429)%s: %w", retryAfterText(answer), match.ErrNotifySystemic)
	case status == http.StatusUnauthorized:
		return 0, fmt.Errorf("bad bot token (401), check %s: %w", TokenEnv, match.ErrNotifySystemic)
	case status == http.StatusForbidden:
		return 0, fmt.Errorf("bot may not write to the chat (403: %s): %w", answer.Description, match.ErrNotifySystemic)
	case status == http.StatusNotFound:
		return 0, fmt.Errorf("bot API not found (404), check %s: %w", TokenEnv, match.ErrNotifySystemic)
	case decodeErr != nil:
		return 0, fmt.Errorf("status %d: answer is not JSON: %w: %w", status, match.ErrNotifySystemic, decodeErr)
	default:
		return 0, fmt.Errorf("status %d: %s: %w", status, answer.Description, match.ErrNotifySystemic)
	}
}

// messageIDOf reads the message id out of a sendMessage answer's result,
// {"message_id":4711,...}. 0 when it holds none: the send still worked, so
// a strange result must not make it a failure (the job would be sent again).
func messageIDOf(result json.RawMessage) int64 {
	var message struct {
		MessageID int64 `json:"message_id"`
	}
	_ = json.Unmarshal(result, &message) // best effort: the id is only for alert_sends
	return message.MessageID
}

// isTextRejected reports whether a 400's description is one of
// textRejections.
func isTextRejected(description string) bool {
	return containsAny(description, textRejections)
}

// containsAny reports whether description contains one of phrases.
func containsAny(description string, phrases []string) bool {
	for _, phrase := range phrases {
		if strings.Contains(description, phrase) {
			return true
		}
	}
	return false
}

// retryAfterText says how long Telegram asks to wait after a 429:
// ", retry after 35 s", or "" when the answer does not say.
func retryAfterText(answer apiAnswer) string {
	if answer.Parameters.RetryAfter <= 0 {
		return ""
	}
	return fmt.Sprintf(", retry after %d s", answer.Parameters.RetryAfter)
}
