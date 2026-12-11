package match

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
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

	config := newAnthropicConfig(0, "", "")
	client := newAnthropicClient(config)

	ctx := context.Background()
	llmCtx, cancel := context.WithTimeout(ctx, time.Duration(60)*time.Second)
	defer cancel()
	message, err := client.sendMessage(llmCtx, sampleJobText)
	if err != nil {
		t.Fatal(err)
	}

	t.Log("usage: ", message.Usage.RawJSON())
	switch message.StopReason {
	case anthropic.StopReasonEndTurn:
		for _, block := range message.Content {
			if textBlock, ok := block.AsAny().(anthropic.TextBlock); ok {
				t.Log(textBlock.Text)
			}
		}
	case anthropic.StopReasonMaxTokens:
		// Response was truncated
		t.Log("Response was cut off at token limit")
	case anthropic.StopReasonRefusal:
		// model declined
		t.Log("Model refused to answer")
	default:
		// print message.StopReason, so nothing is silent
		t.Log("StopReason: ", message.StopReason)
	}
}
