package match

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSendMessage_Live sends sampleJobText to the real Anthropic API and logs
// the answer. It is skipped unless ANTHROPIC_LIVE is set, because each run
// costs money and needs credentials (ant auth login or ANTHROPIC_API_KEY).
//
//	ANTHROPIC_LIVE=1 go test ./internal/match -run TestSendMessage_Live -count=1 -v

func TestSendMessage_Live(t *testing.T) {
	if os.Getenv("ANTHROPIC_LIVE") == "" {
		t.Skip("set ANTHROPIC_LIVE=1 to call the real API (costs money)")
	}

	// go test runs inside internal/match, so the repo root is two folders up.
	profile, err := readScoreProfile(filepath.Join("..", "..", "profile", "score-profile.md"))
	if err != nil {
		t.Fatal(err)
	}
	config := newAnthropicConfig(0, "", "")
	client := newAnthropicClient(config, profile)

	ctx := context.Background()
	llmCtx, cancel := context.WithTimeout(ctx, time.Duration(60)*time.Second)
	defer cancel()
	message, err := client.sendMessage(llmCtx, sampleJobText)
	if err != nil {
		t.Fatal(err)
	}

	usage := getTokenUsage(message)
	t.Logf("Token usage: %#v", usage)
	score, err := parseJobScore(message)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%#v", score)
}
