package telegram

// The tap receiver (issue #73): `gogetjob serve` asks Telegram for the taps
// on the buttons of the alerts and saves them as feedback. A tap below a
// question about a job board (#102) is saved by board_taps.go. The rules and
// their tests are in taps_test.go and board_taps_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gogetjob/internal/store"
)

const (
	longPollTime      = 50 * time.Second // how long Telegram holds a request for taps open while there is none
	maxUpdatesPerPoll = 20               // each holds a whole message, a few KB; together far below maxAnswerBytes
	firstTapPause     = time.Second      // after the first failed round; it doubles with each further one
	longestTapPause   = 5 * time.Minute
)

// TapReceiver saves the taps on the buttons of the alerts and of the questions
// about boards, and redraws the buttons. Only one may run per bot: Telegram
// answers a second one with 409 Conflict.
type TapReceiver struct {
	botClient
	chatID       string // only taps from this chat count
	db           *sql.DB
	firstPause   time.Duration // firstTapPause; shorter in tests
	longestPause time.Duration // longestTapPause

	// lastHandledID is the last update that is saved or ignored, but not yet
	// confirmed to Telegram. 0 = none.
	lastHandledID int64
}

// getUpdatesRequest asks for what happened to the bot since the last
// confirmed update.
type getUpdatesRequest struct {
	Offset         int64    `json:"offset,omitempty"` // confirms every update below it: Telegram forgets them
	Limit          int      `json:"limit"`
	TimeoutSeconds int      `json:"timeout"`         // longPollTime
	AllowedUpdates []string `json:"allowed_updates"` // only taps; Telegram keeps this setting for later requests
}

// botUpdate is one thing that happened to the bot.
type botUpdate struct {
	ID            int64           `json:"update_id"`
	CallbackQuery json.RawMessage `json:"callback_query"` // a tap (callbackQuery); nil = something else
}

// callbackQuery is one tap. Raw in botUpdate, so that one that cannot be read
// does not spoil the others.
type callbackQuery struct {
	ID      string `json:"id"`
	Data    string `json:"data"` // the button's TapData
	Message struct {
		ID   int64 `json:"message_id"`
		Chat struct {
			ID int64 `json:"id"` // 0 = the tap has no message
		} `json:"chat"`
		ReplyMarkup replyMarkup `json:"reply_markup"` // the buttons at the time of the tap
	} `json:"message"`
}

// editButtonsRequest replaces all buttons of one message.
type editButtonsRequest struct {
	ChatID      string      `json:"chat_id"`
	MessageID   int64       `json:"message_id"`
	ReplyMarkup replyMarkup `json:"reply_markup"`
}

// answerTapRequest ends the waiting clock on the tapped button and shows
// Text for a moment.
type answerTapRequest struct {
	CallbackQueryID string `json:"callback_query_id"`
	Text            string `json:"text"`
}

// apiError is an answer of Telegram that says no.
type apiError struct {
	status      int
	description string        // Telegram's, or what is wrong with the answer
	retryAfter  time.Duration // how long it asks to wait after a 429; 0 = it does not say
}

// Error gives the status and Telegram's words.
func (e apiError) Error() string {
	return fmt.Sprintf("status %d: %s", e.status, e.description)
}

// NewTapReceiver returns a receiver that saves the taps made in chat chatID
// in db. Neither token nor chatID may be empty (NewTapReceiverFromEnv
// checks that).
func NewTapReceiver(db *sql.DB, token, chatID string) *TapReceiver {
	return &TapReceiver{
		// No timeout here: a long poll takes longer than the other requests (postAndReadResult).
		botClient:    botClient{httpClient: &http.Client{}, baseURL: apiBaseURL, token: token},
		chatID:       chatID,
		db:           db,
		firstPause:   firstTapPause,
		longestPause: longestTapPause,
	}
}

// NewTapReceiverFromEnv returns a receiver set up by TokenEnv and
// ChatIDEnv, with the errors of NewSenderFromEnv.
func NewTapReceiverFromEnv(db *sql.DB) (*TapReceiver, error) {
	token, chatID, err := readEnv()
	if err != nil {
		return nil, err
	}
	return NewTapReceiver(db, token, chatID), nil
}

// Run receives taps until ctx ends. A failed round (Telegram or the
// database is down) is logged and tried again after a pause that grows from
// firstPause to longestPause. A tap that waits at Telegram meanwhile is not
// lost: Telegram keeps it up to 24 hours.
func (r *TapReceiver) Run(ctx context.Context) {
	pause := r.firstPause
	for {
		err := r.receiveTaps(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			pause = r.firstPause
			continue
		}

		wait := pause
		var refusal apiError
		if errors.As(err, &refusal) {
			wait = max(pause, refusal.retryAfter)
		}
		log.Printf("telegram: receive taps: %v; trying again in %s", err, wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		pause = min(2*pause, r.longestPause)
	}
}

// receiveTaps is one round: wait for updates (a long poll) and handle them
// one by one. The next round confirms them. It stops at a tap that cannot
// be saved now: not confirmed, that one comes again.
func (r *TapReceiver) receiveTaps(ctx context.Context) error {
	request := getUpdatesRequest{
		Limit:          maxUpdatesPerPoll,
		TimeoutSeconds: int(longPollTime / time.Second),
		AllowedUpdates: []string{"callback_query"},
	}
	if r.lastHandledID != 0 {
		request.Offset = r.lastHandledID + 1
	}
	result, err := r.postAndReadResult(ctx, longPollTime+defaultTimeout, "getUpdates", request)
	if err != nil {
		return err
	}
	// Confirmed, so send no offset until there is something new to confirm:
	// after a week without taps Telegram picks the next id at random, and a
	// lower one would stay unseen below the old offset.
	r.lastHandledID = 0

	var updates []botUpdate
	if err := json.Unmarshal(result, &updates); err != nil {
		return fmt.Errorf("getUpdates: decode updates: %w", err)
	}
	for _, update := range updates {
		if update.CallbackQuery != nil {
			if err := r.saveAndShowTap(ctx, update.CallbackQuery); err != nil {
				return err
			}
		}
		r.lastHandledID = update.ID
	}
	return nil
}

// saveAndShowTap saves one tap and shows the answer that counts now in its
// message. A tap that can never be saved is logged and ignored. An error
// means: not saved, try again later.
func (r *TapReceiver) saveAndShowTap(ctx context.Context, data json.RawMessage) error {
	var tap callbackQuery
	if err := json.Unmarshal(data, &tap); err != nil || tap.ID == "" {
		log.Printf("telegram: tap ignored: it cannot be read: id=%q err=%v", tap.ID, err)
		return nil
	}
	if strconv.FormatInt(tap.Message.Chat.ID, 10) != r.chatID {
		log.Printf("telegram: tap ignored: not from your chat (if it was you, check %s)", ChatIDEnv)
		return nil
	}

	if action, candidateID, ok := findBoardAction(tap.Data); ok {
		return r.saveAndShowBoardTap(ctx, tap, action, candidateID)
	}
	feedback, err := parseTapData(tap.Data)
	if err == nil {
		feedback.TelegramCallbackID = tap.ID
		err = store.SaveFeedback(ctx, r.db, feedback, time.Now())
	}
	if errors.Is(err, errBrokenTapData) || errors.Is(err, store.ErrUnknownJob) {
		r.refuseTap(ctx, tap, err)
		return nil
	}
	if err != nil {
		return err
	}
	// Not the tap itself: an old one can come again after a newer answer.
	newest, err := store.LoadNewestFeedback(ctx, r.db, feedback.JobID)
	if err != nil {
		return err
	}
	log.Printf("telegram: tap saved job=%d verdict=%s reason=%q", feedback.JobID, feedback.Verdict, feedback.Reason)

	r.redrawButtons(ctx, tap, feedback.JobID, newest)
	r.answerTap(ctx, tap, "Saved")
	return nil
}

// refuseTap logs a tap that can never be saved, and tells the phone.
func (r *TapReceiver) refuseTap(ctx context.Context, tap callbackQuery, reason error) {
	log.Printf("telegram: tap ignored: data=%q: %v", tap.Data, reason)
	r.answerTap(ctx, tap, "Not saved: this button does not work")
}

// redrawButtons shows the answer newest below the tapped alert: its links
// stay, the rows of like and dislike are new. A failure is only logged: the
// tap is saved.
func (r *TapReceiver) redrawButtons(ctx context.Context, tap callbackQuery, jobID int64, newest *store.Feedback) {
	oldRows := tap.Message.ReplyMarkup.InlineKeyboard
	if len(oldRows) == 0 {
		// Telegram can leave the content of an old message out. An edit
		// replaces all buttons, so it would take the links away.
		log.Printf("telegram: show the answer job=%d: Telegram did not send the message's buttons, so they stay as they are", jobID)
		return
	}
	var rows [][]messageButton
	for _, row := range oldRows {
		if len(row) > 0 && row[0].URL != "" {
			rows = append(rows, row)
		}
	}
	_, err := r.postAndReadResult(ctx, defaultTimeout, "editMessageReplyMarkup", editButtonsRequest{
		ChatID:      r.chatID,
		MessageID:   tap.Message.ID,
		ReplyMarkup: replyMarkup{InlineKeyboard: append(rows, feedbackRows(jobID, newest)...)},
	})
	// "not modified": the same button twice, or a tap that came again.
	if err != nil && !strings.Contains(err.Error(), "message is not modified") {
		log.Printf("telegram: show the answer job=%d: %v", jobID, err)
	}
}

// answerTap tells the phone that the tap has arrived. A failure is only
// logged: the tap is saved or ignored already.
func (r *TapReceiver) answerTap(ctx context.Context, tap callbackQuery, text string) {
	_, err := r.postAndReadResult(ctx, defaultTimeout, "answerCallbackQuery", answerTapRequest{CallbackQueryID: tap.ID, Text: text})
	// "query is too old": made while serve was down, nobody waits any more.
	if err != nil && !strings.Contains(err.Error(), "query is too old") {
		log.Printf("telegram: answer tap: %v", err)
	}
}

// postAndReadResult sends one request, waits at most timeout for the answer
// and returns its result. An answer that says no is an apiError.
func (r *TapReceiver) postAndReadResult(ctx context.Context, timeout time.Duration, method string, body any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := r.post(ctx, method, body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return nil, fmt.Errorf("%s: read answer: %w", method, err)
	}

	var answer apiAnswer
	if err := json.Unmarshal(data, &answer); err != nil {
		return nil, fmt.Errorf("%s: %w", method, apiError{status: resp.StatusCode, description: "the answer is not JSON"})
	}
	if !answer.OK {
		return nil, fmt.Errorf("%s: %w", method, apiError{
			status:      resp.StatusCode,
			description: answer.Description,
			retryAfter:  time.Duration(answer.Parameters.RetryAfter) * time.Second,
		})
	}
	return answer.Result, nil
}
