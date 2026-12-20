package telegram

// Add and Skip below a question about a job board (issue #102): the buttons, and
// what a tap does. The rules and their tests are in board_taps_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"

	"gogetjob/internal/store"
)

// boardAction is one button below a question.
type boardAction struct {
	word   string // stands in the tap data, with the rule of tapAction.word
	label  string
	choice store.CandidateStatus // what the candidate becomes
	save   func(ctx context.Context, db *sql.DB, candidateID int64, now time.Time) error
}

var (
	addBoardAction  = boardAction{word: "add_board", label: "Add", choice: store.CandidateApproved, save: store.ApproveCandidate}
	skipBoardAction = boardAction{word: "skip_board", label: "Skip", choice: store.CandidateSkipped, save: store.SkipCandidate}
)

// findBoardAction reads the tap on a button of a question: "add_board:17" is
// Add for candidate 17. Any other data is not ok.
func findBoardAction(data string) (action boardAction, candidateID int64, ok bool) {
	word, candidateID, err := splitTapData(data)
	if err != nil {
		return boardAction{}, 0, false
	}
	for _, action := range []boardAction{addBoardAction, skipBoardAction} {
		if word == action.word {
			return action, candidateID, true
		}
	}
	return boardAction{}, 0, false
}

// boardButtons are the buttons below the question about candidate: both, or
// after a choice only the other one.
func boardButtons(candidate store.Candidate) []messageButton {
	button := func(action boardAction, label string) messageButton {
		return messageButton{Text: label, TapData: tapData(action.word, candidate.ID)}
	}
	switch candidate.Status {
	case store.CandidateApproved:
		return []messageButton{button(skipBoardAction, skipBoardAction.label+" instead")}
	case store.CandidateSkipped:
		return []messageButton{button(addBoardAction, addBoardAction.label+" instead")}
	}
	return []messageButton{button(addBoardAction, addBoardAction.label), button(skipBoardAction, skipBoardAction.label)}
}

// choiceText says what the owner chose; "" = nothing yet.
func choiceText(status store.CandidateStatus) string {
	switch status {
	case store.CandidateApproved:
		return "Added to the queue"
	case store.CandidateSkipped:
		return "Skipped"
	}
	return ""
}

// saveAndShowBoardTap saves the choice of one tap and shows it in the message.
// Once the board is in the company list, also by hand, a tap changes nothing. A
// tap that can never be saved is logged and ignored. An error means: try again
// later. A tap that comes again is harmless: its word names the choice, not a
// change.
func (r *TapReceiver) saveAndShowBoardTap(ctx context.Context, tap callbackQuery, action boardAction, candidateID int64) error {
	candidate, err := store.LoadCandidate(ctx, r.db, candidateID)
	if errors.Is(err, store.ErrUnknownCandidate) {
		r.refuseTap(ctx, tap, err)
		return nil
	}
	if err != nil {
		return err
	}
	company, err := store.FindCompany(ctx, r.db, candidate.ATS, candidate.Slug)
	if err != nil {
		return err
	}
	if company != nil {
		log.Printf("telegram: tap changes nothing: candidate=%d is a company already", candidateID)
		r.answerTap(ctx, tap, "Already added")
		return nil
	}

	err = action.save(ctx, r.db, candidateID, time.Now())
	if errors.Is(err, store.ErrCandidateRefused) {
		r.refuseTap(ctx, tap, err)
		return nil
	}
	if err != nil {
		return err
	}
	log.Printf("telegram: tap saved candidate=%d status=%s", candidateID, action.choice)

	candidate.Status = action.choice
	r.showChoice(ctx, tap, candidate)
	r.answerTap(ctx, tap, choiceText(action.choice))
	return nil
}

// editMessageRequest replaces the text and all buttons of one message.
type editMessageRequest struct {
	ChatID      string             `json:"chat_id"`
	MessageID   int64              `json:"message_id"`
	Text        string             `json:"text"` // plain, as in sendMessageRequest
	ReplyMarkup *replyMarkup       `json:"reply_markup,omitempty"`
	LinkPreview linkPreviewOptions `json:"link_preview_options"`
}

// showChoice writes the question again, now with the choice. The text comes
// from the row of candidate, not from the tap: Telegram can leave the content
// of an old message out. A failure is only logged: the tap is saved.
func (r *TapReceiver) showChoice(ctx context.Context, tap callbackQuery, candidate store.Candidate) {
	message := buildQuestion(candidate)
	_, err := r.postAndReadResult(ctx, defaultTimeout, "editMessageText", editMessageRequest{
		ChatID:      r.chatID,
		MessageID:   tap.Message.ID,
		Text:        message.text,
		ReplyMarkup: message.replyMarkup(),
		LinkPreview: linkPreviewOptions{IsDisabled: true},
	})
	// "not modified": the same button twice, or a tap that came again.
	if err != nil && !strings.Contains(err.Error(), "message is not modified") {
		log.Printf("telegram: show the choice candidate=%d: %v", candidate.ID, err)
	}
}
