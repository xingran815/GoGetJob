package discover

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/store"
)

// Messenger tells the owner about boards. The Telegram sender is the real one;
// tests use a fake. An error that wraps match.ErrNotifySystemic means that the
// next message would fail too.
type Messenger interface {
	// SendAddedReport tells which boards were added and why others wait.
	SendAddedReport(ctx context.Context, report AddedReport) error
	// SendQuestion asks whether the board of candidate should be added.
	SendQuestion(ctx context.Context, candidate store.Candidate) error
}

// sendMessages is the last step of a run (issue #102): one message about the
// boards added, if any, then a question per board that a vet left to the owner.
// A message that fails is only logged: a question is asked again in the next
// run, the message about the added boards is not repeated. So an error is always
// about the database.
func sendMessages(ctx context.Context, db *sql.DB, cfg Config, report AddedReport, now time.Time) error {
	if cfg.Messenger == nil {
		log.Print("discover: no messages are sent: Telegram is not set up")
		return nil
	}
	if ctx.Err() != nil {
		return nil // the run was stopped
	}
	// A stop does not cut off a message on its way: it may have arrived already,
	// and the question would come twice. The sender has its own deadline.
	sendCtx := context.WithoutCancel(ctx)
	if len(report.Added) > 0 {
		if err := cfg.Messenger.SendAddedReport(sendCtx, report); err != nil {
			log.Printf("discover: the message about the added boards was not sent: added=%d: %v", len(report.Added), err)
			if errors.Is(err, match.ErrNotifySystemic) {
				return nil
			}
		}
	}

	toAsk, err := store.LoadCandidatesToAsk(ctx, db, cfg.MaxAsksPerRun)
	if err != nil {
		return err
	}
	for _, candidate := range toAsk {
		if ctx.Err() != nil {
			return nil
		}
		if err := cfg.Messenger.SendQuestion(sendCtx, candidate); err != nil {
			log.Printf("discover: %s %q: the question was not sent: %v", candidate.ATS, candidate.Slug, err)
			if errors.Is(err, match.ErrNotifySystemic) {
				return nil
			}
			continue
		}
		if err := store.MarkCandidateAsked(sendCtx, db, candidate.ID, now); err != nil {
			return err
		}
		log.Printf("discover: %s %q: the owner is asked, passes=%d", candidate.ATS, candidate.Slug, candidate.Passes)
	}
	return nil
}
