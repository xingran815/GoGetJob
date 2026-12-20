package main

// Smoke test of the binary for issues #100 and #101: `gogetjob discover` reads its files,
// vets a waiting board and prints the summary line; SIGTERM and Ctrl-C end it
// with exit code 0 and leave the row of the board as it was. An approved board
// becomes a company, but not with -no-add. With both Telegram variables it sends
// its messages (#102), with one of them it does not start.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"gogetjob/internal/store"
	"gogetjob/internal/telegram"
)

func TestBinary_DiscoverVetsAndStopsCleanly(t *testing.T) {
	// The proxy stands for every job board: it holds each request until the
	// test lets it go, then refuses it.
	requestArrived, letGo := make(chan struct{}, 10), make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestArrived <- struct{}{}
		<-letGo
		http.Error(w, "smoke test: no job board here", http.StatusBadGateway)
	}))
	defer proxy.Close()
	workDir := t.TempDir()
	gogetjob := buildGogetjob(t, workDir, proxy.URL)
	configPath, prefilterPath := writeVetFiles(t, "")
	dbPath, boardList := filepath.Join(workDir, "test.db"), filepath.Join(workDir, "boards.txt")
	if err := os.WriteFile(boardList, []byte("lever example-co\n"), 0o600); err != nil { // made up
		t.Fatal(err)
	}
	discoverArgs := []string{"-db", dbPath, "-config", configPath, "-prefilter", prefilterPath, "discover"}

	gogetjob.runWantExitZero(t, "-db", dbPath, "migrate")
	output, err := gogetjob.run(t, discoverArgs...)
	if err != nil || !strings.Contains(string(output), "discover: vetted=0 ") || len(requestArrived) != 0 {
		t.Errorf("without a candidate: %v and %d requests, want exit 0 and none; output:\n%s", err, len(requestArrived), output)
	}
	gogetjob.runWantExitZero(t, "-db", dbPath, "discover", "import", boardList)

	for _, signal := range []os.Signal{syscall.SIGTERM, os.Interrupt} {
		ctx, cancel := context.WithTimeout(t.Context(), smokeRunTimeout)
		defer cancel()
		var printed bytes.Buffer
		run := exec.CommandContext(ctx, gogetjob.path, discoverArgs...)
		run.Dir, run.Env, run.Stdout = gogetjob.workDir, gogetjob.env, &printed
		if err := run.Start(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-requestArrived:
		case <-ctx.Done():
			t.Fatal("discover sent no request")
		}
		if err := run.Process.Signal(signal); err != nil {
			t.Fatal(err)
		}
		if err := run.Wait(); err != nil {
			t.Errorf("discover after %v: %v, want exit 0", signal, err)
		}
		if want := "discover: vetted=0 approved=0 ask=0 no_match=0 incomplete=0 stopped_hosts=0 added=0 waiting=0\n"; printed.String() != want {
			t.Errorf("after %v it printed %q, want %q", signal, printed.String(), want)
		}
		if candidate := loadOnlyCandidate(t, dbPath); candidate.Status != store.CandidateNew || candidate.VettedAt != "" {
			t.Errorf("after %v the candidate is %+v, want it new and not vetted", signal, candidate)
		}
	}

	// Now the board answers, with an error: the vet ends and is saved.
	close(letGo)
	output, err = gogetjob.run(t, discoverArgs...)
	if err != nil || !strings.Contains(string(output), "discover: vetted=1 approved=0 ask=0 no_match=0 incomplete=1 ") {
		t.Errorf("discover: %v, want exit 0 and 1 incomplete board; output:\n%s", err, output)
	}
	if candidate := loadOnlyCandidate(t, dbPath); candidate.Status != store.CandidateIncomplete {
		t.Errorf("the candidate is %+v, want it incomplete", candidate)
	}

	approveOnlyCandidate(t, dbPath)
	for _, run := range []struct {
		args       []string
		wantCounts string
		wantStatus store.CandidateStatus
	}{
		{append(slices.Clone(discoverArgs), "-no-add"), " added=0 waiting=1\n", store.CandidateApproved},
		{discoverArgs, " added=1 waiting=0\n", store.CandidateAdded},
	} {
		output, err = gogetjob.run(t, run.args...)
		if err != nil || !strings.Contains(string(output), run.wantCounts) {
			t.Errorf("%q: %v, want exit 0 and %q; output:\n%s", run.args, err, run.wantCounts, output)
		}
		if candidate := loadOnlyCandidate(t, dbPath); candidate.Status != run.wantStatus {
			t.Errorf("after %q the candidate is %+v, want it %s", run.args, candidate, run.wantStatus)
		}
	}
}

// The proxy refuses the request to Telegram, so nothing leaves the machine: the
// run says that the message was not sent, and still exits 0.
func TestBinary_DiscoverSendsItsMessagesToTelegram(t *testing.T) {
	askedHosts := make(chan string, 10)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		askedHosts <- r.Host
		http.Error(w, "smoke test: no Telegram here", http.StatusBadGateway)
	}))
	defer proxy.Close()
	workDir := t.TempDir()
	gogetjob := buildGogetjob(t, workDir, proxy.URL)
	configPath, prefilterPath := writeVetFiles(t, "")
	dbPath, boardList := filepath.Join(workDir, "test.db"), filepath.Join(workDir, "boards.txt")
	if err := os.WriteFile(boardList, []byte("lever example-co\n"), 0o600); err != nil { // made up
		t.Fatal(err)
	}
	gogetjob.runWantExitZero(t, "-db", dbPath, "migrate")
	gogetjob.runWantExitZero(t, "-db", dbPath, "discover", "import", boardList)
	approveOnlyCandidate(t, dbPath)
	discoverArgs := []string{"-db", dbPath, "-config", configPath, "-prefilter", prefilterPath, "discover"}

	withTokenOnly, withBoth := gogetjob, gogetjob
	withTokenOnly.env = append(slices.Clone(gogetjob.env), telegram.TokenEnv+"="+testBotToken)
	withBoth.env = append(slices.Clone(withTokenOnly.env), telegram.ChatIDEnv+"="+testChatID)

	output, err := withTokenOnly.run(t, discoverArgs...)
	if want := telegram.ChatIDEnv + " is missing"; err == nil || !strings.Contains(string(output), want) {
		t.Errorf("with only the token: %v, want an error that says %q; output:\n%s", err, want, output)
	}
	if candidate := loadOnlyCandidate(t, dbPath); candidate.Status != store.CandidateApproved || len(askedHosts) != 0 {
		t.Errorf("with only the token: candidate %+v, %d requests; want nothing done", candidate, len(askedHosts))
	}

	output, err = withBoth.run(t, discoverArgs...)
	if want := "the message about the added boards was not sent: added=1: "; err != nil || !strings.Contains(string(output), want) {
		t.Errorf("with both: %v, want exit 0 and %q; output:\n%s", err, want, output)
	}
	if len(askedHosts) != 1 {
		t.Fatalf("%d requests, want 1: the message", len(askedHosts))
	}
	if host := <-askedHosts; host != "api.telegram.org:443" {
		t.Errorf("a request to %q, want it to Telegram", host)
	}
	if strings.Contains(string(output), "TEST-token") || strings.Contains(string(output), testChatID) {
		t.Errorf("the token or the chat ID is in the output:\n%s", output)
	}
}

// approveOnlyCandidate approves the candidate with id 1, as a vet does.
func approveOnlyCandidate(t *testing.T, dbPath string) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE candidates SET status = 'approved', next_vet_at = NULL WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
}

// loadOnlyCandidate returns the candidate with id 1 of the database at dbPath.
func loadOnlyCandidate(t *testing.T, dbPath string) store.Candidate {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	candidate, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}
