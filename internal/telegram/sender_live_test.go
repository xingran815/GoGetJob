package telegram

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestSend_Live sends one made-up alert to the real bot and chat. It is
// skipped unless TELEGRAM_LIVE is set, because it needs the bot token and
// chat ID and puts a message on the owner's phone. Run it from the repo
// root with the variables from .env, in a subshell, so the token is
// neither in the shell history nor left in the terminal (docs/deploy.md):
//
//	( set -a; . ./.env; set +a
//	  TELEGRAM_LIVE=1 go test ./internal/telegram -run TestSend_Live -count=1 -v )
func TestSend_Live(t *testing.T) {
	if os.Getenv("TELEGRAM_LIVE") == "" {
		t.Skip("set TELEGRAM_LIVE=1 to send one message to the real bot")
	}
	sender, err := NewSenderFromEnv(nil)
	if err != nil {
		t.Fatal(err)
	}

	alert := exampleAlert()
	alert.Company = "ExampleCloud (gogetjob live test, made up)"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sender.Send(ctx, alert); err != nil {
		t.Fatal(err)
	}
	t.Log("sent; check the chat")
}
