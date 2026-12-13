package main

// Smoke test of the binary for issue #39: with ANTHROPIC_API_KEY set,
// poll builds the real scorer at the start. Without the profile file it
// must stop there, before any fetch, and say which file is missing.
// Without the key (TestBinary_RunsOnAFreshDatabaseWithoutNetwork) poll
// runs as before. No network: every request would reach the counting
// proxy, the API's included.

import (
	"slices"
	"strings"
	"testing"
)

func TestBinary_PollWithAPIKeyButNoProfileStopsBeforeAnyFetch(t *testing.T) {
	workDir := t.TempDir() // has no profile/score-profile.md
	proxy := startCountingProxy(t)
	gogetjob := buildGogetjob(t, workDir, proxy.url)
	dbArgs := []string{"-db", workDir + "/test.db"}
	gogetjob.runWantExitZero(t, append(dbArgs, "migrate")...)
	gogetjob.runWantExitZero(t, append(dbArgs, "company", "add", "greenhouse", "example-co", "Example Co")...) // made up

	withKey := gogetjob
	withKey.env = append(slices.Clone(gogetjob.env),
		"ANTHROPIC_API_KEY=made-up-test-key",
		"ANTHROPIC_BASE_URL="+proxy.url, // a call to the API would be counted too
	)
	output, err := withKey.run(t, append(dbArgs, "-config", workDir+"/no-config.yaml", "-prefilter", workDir+"/no-prefilter.yaml", "poll")...)

	if err == nil {
		t.Errorf("poll exited 0, want an error: the key is set, the profile file is missing; output:\n%s", output)
	}
	if !strings.Contains(string(output), "score-profile.md") {
		t.Errorf("output does not name the missing profile file score-profile.md:\n%s", output)
	}
	if requests := proxy.requests.Load(); requests != 0 {
		t.Errorf("poll sent %d requests, want none: it must stop before the first fetch", requests)
	}
}

// isAnthropicVariable reports whether variable ("NAME=value") is one the
// Anthropic SDK reads for its key, token or address.
func isAnthropicVariable(variable string) bool {
	name, _, _ := strings.Cut(variable, "=")
	switch name {
	case "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL":
		return true
	}
	return false
}
