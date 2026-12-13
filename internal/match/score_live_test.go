package match

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSendMessage_Live sends sampleJobText twice to the real Anthropic API
// and logs the answers; the second call must read the prompt and profile from
// the cache. It is skipped unless ANTHROPIC_LIVE is set, because each run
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

	// The first call writes the system prompt into the cache (or reads it, if
	// a run in the last 5 minutes wrote it). The second call must read it.
	scoreSampleJob(t, client)
	second := scoreSampleJob(t, client)
	if second.CacheReadInputTokens == 0 {
		t.Errorf("second call read 0 tokens from the cache, want the prompt and profile: usage %+v", second)
	}
}

// scoreSampleJob sends sampleJobText once, logs the token usage and the
// score, and returns the usage.
func scoreSampleJob(t *testing.T, client *anthropicClient) TokenUsage {
	t.Helper()
	llmCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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
	return usage
}

// sampleJobText is a made-up posting for the live test. It has a location,
// a salary and one warning sign, so every part of the answer has something
// to quote.
const sampleJobText = `GPU Inference Engineer
Examplo Compute (made up)
Location: Toronto, Canada; Remote (Europe)
Employment type: Full-time
Salary: EUR 75,000 - 95,000 per year

What you will do:
- Write and tune CUDA kernels for large language model inference
- Profile GPU clusters with Nsight Systems and fix the slowest steps
- Keep our multi-node serving fast and stable
- Bring new models from the research team into production

What you bring:
- 4+ years of C++ and Python in production
- Hands-on experience with CUDA or Triton
- Good knowledge of Linux, containers and Kubernetes
- Clear written English

Nice to have:
- Experience with vLLM, TensorRT-LLM or SGLang
- RDMA networking

Please note: during product launches, unpaid overtime is expected.
`
