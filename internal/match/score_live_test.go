package match

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRealScorer_Live sends sampleJob twice to the real Anthropic API
// through the real scorer and logs the answers; the second call must read
// the prompt and profile from the cache. It is skipped unless
// ANTHROPIC_LIVE is set, because each run costs money and needs
// credentials (ant auth login or ANTHROPIC_API_KEY). It uses
// claude-opus-5-5 at effort low.
//
//	ANTHROPIC_LIVE=1 go test ./internal/match -run TestRealScorer_Live -count=1 -v
func TestRealScorer_Live(t *testing.T) {
	if os.Getenv("ANTHROPIC_LIVE") == "" {
		t.Skip("set ANTHROPIC_LIVE=1 to call the real API (costs money)")
	}

	// go test runs inside internal/match, so the repo root is two folders up.
	profile, err := readScoreProfile(filepath.Join("..", "..", "profile", "score-profile.md"))
	if err != nil {
		t.Fatal(err)
	}
	scorer := newRealScorer(testRealScorerConfig{Model: "claude-opus-5-5", Effort: "low", Profile: profile})

	// The first call writes the system prompt into the cache (or reads it, if
	// a run in the last 5 minutes wrote it). The second call must read it.
	scoreSampleJob(t, scorer)
	second := scoreSampleJob(t, scorer)
	if second.CachedTokens == 0 {
		t.Errorf("second call read 0 tokens from the cache, want the prompt and profile: %+v", second)
	}
}

// scoreSampleJob sends sampleJob once, checks the answer as the stage
// does, logs it and returns it.
func scoreSampleJob(t *testing.T, scorer Scorer) ScoreAnswer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	answer, err := scorer.Score(ctx, sampleJob)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("model %s, prompt %s, tokens in=%d cached=%d out=%d",
		answer.Model, answer.PromptVersion, answer.InputTokens, answer.CachedTokens, answer.OutputTokens)

	checked, err := checkAnswer(answer, sampleJob.Text, DefaultScoreWeights)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("overall %.1f, quotes removed %d: %+v", checked.Overall, checked.QuotesRemoved, checked.Score)
	return answer
}

// sampleJob is the made-up job of the live test, around sampleJobText.
var sampleJob = JobToScore{
	Company:        "Examplo Compute",
	Title:          "GPU Inference Engineer",
	Location:       "Toronto, Canada; Remote (Europe)",
	EmploymentType: "Full-time",
	Hidden:         false,
	Text:           sampleJobText,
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
