package telegram

import (
	"context"
	"os"
	"testing"
	"time"

	"gogetjob/internal/match"
)

// TestSend_Live sends two made-up alerts to the real bot and chat: a
// silent one, then a top fit that rings. It is skipped unless TELEGRAM_LIVE
// is set, because it needs the bot token and chat ID and puts messages on
// the owner's phone. Run it from the repo
// root with the variables from .env, in a subshell, so the token is
// neither in the shell history nor left in the terminal (docs/deploy.md):
//
//	( set -a; . ./.env; set +a
//	  TELEGRAM_LIVE=1 go test ./internal/telegram -run TestSend_Live -count=1 -v )
func TestSend_Live(t *testing.T) {
	if os.Getenv("TELEGRAM_LIVE") == "" {
		t.Skip("set TELEGRAM_LIVE=1 to send two messages to the real bot")
	}
	sender, err := NewSenderFromEnv(nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, alert := range []match.Alert{normalAlert(), topFitAlert()} {
		alert.Company += " (gogetjob live test, made up)"
		alert.JobID = 999_999_999 // no such job: a tap on Like must not count for a real one
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		facts, err := sender.Send(ctx, alert)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("sent: silent %v, buttons %s, buttons refused %q", facts.IsSilent, facts.ButtonsJSON, facts.ButtonsRefused)
	}
	t.Log("check the chat")
}
