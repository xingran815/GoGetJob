package main

// Smoke test of the binary for issue #59: `gogetjob notify -job N` prints
// the alert of a scored job and sends nothing, even with both Telegram
// variables set. No network: every request would reach the counting proxy.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"gogetjob/internal/store"
	"gogetjob/internal/telegram"
)

func TestBinary_NotifyDebugPrintsTheAlertAndSendsNoRequest(t *testing.T) {
	workDir := t.TempDir()
	proxy := startCountingProxy(t)
	gogetjob := buildGogetjob(t, workDir, proxy.url)
	dbPath := workDir + "/test.db"
	gogetjob.runWantExitZero(t, "-db", dbPath, "migrate")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	jobID := addJobToDebug(t, db)
	scoresID := addScoresRowToDebug(t, db, jobID)
	db.Close()

	withTelegram := gogetjob
	withTelegram.env = append(slices.Clone(gogetjob.env),
		telegram.TokenEnv+"="+testBotToken, telegram.ChatIDEnv+"="+testChatID)
	output, err := withTelegram.run(t, "-db", dbPath, "-config", workDir+"/no-config.yaml", "notify", "-job", fmt.Sprint(jobID))

	if err != nil {
		t.Fatalf("notify -job: %v\n%s", err, output)
	}
	for _, want := range []string{"HPC Engineer", fmt.Sprintf("scores row:     %d", scoresID)} {
		if !strings.Contains(string(output), want) {
			t.Errorf("output lacks %q:\n%s", want, output)
		}
	}
	if requests := proxy.requests.Load(); requests != 0 {
		t.Errorf("notify -job sent %d requests, want none", requests)
	}
}
