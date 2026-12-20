package telegram

// The messages about job boards (issue #102), sent by `gogetjob discover`: which
// boards it added, and a question per board with few passes. The rules and
// their tests are in board_messages_test.go; what a tap on Add or Skip does is
// in board_taps.go.

import (
	"cmp"
	"context"
	"fmt"
	"net/url"

	"gogetjob/internal/discover"
	"gogetjob/internal/match"
	"gogetjob/internal/store"
)

// With these two limits every message stays below maxMessageLength.
const (
	maxBoardNameLength = 100
	maxBoardsListed    = 20 // in the message about the added boards
)

// compile-time interface check: Sender is a discover.Messenger.
var _ discover.Messenger = (*Sender)(nil)

// boardMessage is one message about boards. It is always silent.
type boardMessage struct {
	text    string          // plain text (no parse_mode): a board writes a part of it
	buttons []messageButton // one row; nil = none
}

// replyMarkup returns the buttons as Telegram wants them; nil = none.
func (message boardMessage) replyMarkup() *replyMarkup {
	if len(message.buttons) == 0 {
		return nil
	}
	return &replyMarkup{InlineKeyboard: [][]messageButton{message.buttons}}
}

// SendAddedReport sends the message about the boards a run added. Its errors are
// those of Send.
func (s *Sender) SendAddedReport(ctx context.Context, report discover.AddedReport) error {
	return s.sendBoardMessage(ctx, buildAddedReport(report))
}

// SendQuestion asks whether the board of candidate should be added. Its errors
// are those of Send.
func (s *Sender) SendQuestion(ctx context.Context, candidate store.Candidate) error {
	return s.sendBoardMessage(ctx, buildQuestion(candidate))
}

// sendBoardMessage sends one silent message.
func (s *Sender) sendBoardMessage(ctx context.Context, message boardMessage) error {
	resp, err := s.post(ctx, "sendMessage", sendMessageRequest{
		ChatID:      s.chatID,
		Text:        message.text,
		ReplyMarkup: message.replyMarkup(),
		IsSilent:    true,
		LinkPreview: linkPreviewOptions{IsDisabled: true},
	})
	if err != nil {
		return fmt.Errorf("telegram: %w: %w", match.ErrNotifySystemic, err)
	}
	defer resp.Body.Close()
	if _, err := sortAnswer(resp); err != nil {
		return fmt.Errorf("telegram: %w", err)
	}
	return nil
}

// buildAddedReport lays out the message about the added boards:
//
//	Discovery: 3 boards added
//	ExampleChips · workday · 12 of 640 jobs pass
//	ExampleCloud · greenhouse · 7 of 120
//	ExampleLabs · ashby · 5 of 31
//	4 more wait: 15 added today
func buildAddedReport(report discover.AddedReport) boardMessage {
	boards := "boards"
	if len(report.Added) == 1 {
		boards = "board"
	}
	lines := []string{fmt.Sprintf("Discovery: %d %s added", len(report.Added), boards)}
	for i, candidate := range report.Added {
		if i == maxBoardsListed {
			lines = append(lines, fmt.Sprintf("and %d more", len(report.Added)-maxBoardsListed))
			break
		}
		passes := fmt.Sprintf("%d of %d", candidate.Passes, candidate.JobsSeen)
		if i == 0 {
			passes += " jobs pass"
		}
		lines = append(lines, joinParts(boardName(candidate), candidate.ATS, passes))
	}
	for _, wait := range report.WaitReasons {
		lines = append(lines, fmt.Sprintf("%d more wait: %s", wait.Boards, wait.Reason))
	}
	return boardMessage{text: joinLines(lines...)}
}

// buildQuestion lays out the question about one board, and after a tap the
// choice, which he may change until the board is added:
//
//	New board? ExampleSoft · lever · 2 of 85 jobs pass
//	· Platform Engineer, Zorb Cluster — Oslo
//	· Site Reliability Engineer — Remote
//	[ Add ]  [ Skip ]
//
//	approved  … Added to the queue   [ Skip instead ]
//	skipped   … Skipped              [ Add instead ]
//
// When the vet stopped at the JD limit, the first line ends with
// "2 pass, 200 of 640 JDs read". A JSON-LD board gets a second line,
// "Site: jobs.example.com": it can be any website, and its name is only what the
// imported list claims.
func buildQuestion(candidate store.Candidate) boardMessage {
	passes := fmt.Sprintf("%d of %d jobs pass", candidate.Passes, candidate.JobsSeen)
	if candidate.IsStoppedAtJDLimit {
		passes = fmt.Sprintf("%d pass, %d of %d JDs read", candidate.Passes, candidate.JDsRead, candidate.JobsSeen)
	}
	lines := []string{"New board? " + joinParts(boardName(candidate), candidate.ATS, passes)}
	if site, err := url.Parse(candidate.Slug); err == nil && candidate.ATS == "jsonld" {
		lines = append(lines, labelLine("Site", toShortLine(site.Host, maxBoardNameLength)))
	}
	for _, example := range candidate.Examples {
		line := "· " + toShortLine(example.Title, maxTitleLength)
		if location := toShortLine(example.Location, maxLocationLength); location != "" {
			line += " — " + location
		}
		lines = append(lines, line)
	}
	lines = append(lines, choiceText(candidate.Status))
	return boardMessage{text: joinLines(lines...), buttons: boardButtons(candidate)}
}

// boardName is how a message names the board: as its company will be called.
func boardName(candidate store.Candidate) string {
	return toShortLine(cmp.Or(candidate.Name, candidate.Slug), maxBoardNameLength)
}
