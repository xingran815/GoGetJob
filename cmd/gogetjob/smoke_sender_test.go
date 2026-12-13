package main

// Smoke test of the binary for issue #43: with only one of the two
// Telegram variables set, poll must stop at the start, before any fetch,
// and name the missing one. With neither
// (TestBinary_RunsOnAFreshDatabaseWithoutNetwork) poll runs as before. No
// network: every request would reach the counting proxy.

import (
	"slices"
	"strings"
	"testing"

	"gogetjob/internal/telegram"
)

func TestBinary_PollWithOnlyOneTelegramVariableStopsBeforeAnyFetch(t *testing.T) {
	workDir := t.TempDir()
	proxy := startCountingProxy(t)
	gogetjob := buildGogetjob(t, workDir, proxy.url)
	dbArgs := []string{"-db", workDir + "/test.db"}
	gogetjob.runWantExitZero(t, append(dbArgs, "migrate")...)
	gogetjob.runWantExitZero(t, append(dbArgs, "company", "add", "greenhouse", "example-co", "Example Co")...) // made up

	withTokenOnly := gogetjob
	withTokenOnly.env = append(slices.Clone(gogetjob.env), telegram.TokenEnv+"="+testBotToken)
	output, err := withTokenOnly.run(t, append(dbArgs, "-config", workDir+"/no-config.yaml", "-prefilter", workDir+"/no-prefilter.yaml", "poll")...)

	if err == nil {
		t.Errorf("poll exited 0, want an error: the token is set, the chat ID is not; output:\n%s", output)
	}
	if want := telegram.ChatIDEnv + " is missing"; !strings.Contains(string(output), want) {
		t.Errorf("output does not say %q:\n%s", want, output)
	}
	if strings.Contains(string(output), "TEST-token") {
		t.Errorf("the token is in the output:\n%s", output)
	}
	if requests := proxy.requests.Load(); requests != 0 {
		t.Errorf("poll sent %d requests, want none: it must stop before the first fetch", requests)
	}
}

// isTelegramVariable reports whether variable ("NAME=value") is one the
// Telegram sender reads.
func isTelegramVariable(variable string) bool {
	name, _, _ := strings.Cut(variable, "=")
	return name == telegram.TokenEnv || name == telegram.ChatIDEnv
}
