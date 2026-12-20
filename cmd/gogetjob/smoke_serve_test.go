package main

// Smoke tests of the binary for issues #42, #73, #75 and #76: `gogetjob serve`
// listens on serve.addr, answers with a job page, the company list and the
// files of the profile, and exits 0 on Ctrl-C and SIGTERM, also while Telegram cannot be reached.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"

	"gogetjob/internal/store"
	"gogetjob/internal/telegram"
)

func TestBinary_ServeShowsAJobPageAndStopsCleanly(t *testing.T) {
	workDir := t.TempDir()
	gogetjob := buildGogetjob(t, workDir, startCountingProxy(t).url)
	dbPath, configPath := workDir+"/test.db", workDir+"/config.yaml"
	gogetjob.runWantExitZero(t, "-db", dbPath, "migrate")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	jobID := addJobToDebug(t, db)
	db.Close()
	// Port 0: the system picks a free port, and the log line names it.
	if err := os.WriteFile(configPath, []byte("serve:\n  addr: 127.0.0.1:0\nnotify:\n  base_url: http://jobs.example.test:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prefilterPath, profilePath := workDir+"/my-words.yaml", workDir+"/my-profile.md"
	for path, text := range map[string]string{prefilterPath: "title_drop: [zorbist]\n", profilePath: "I like zorbs.\n"} { // made up
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	telegramVariables := []string{telegram.TokenEnv + "=" + testBotToken, telegram.ChatIDEnv + "=" + testChatID}
	tests := []struct {
		name    string
		signal  os.Signal
		env     []string // on top of the binary's environment
		wantLog string   // the page must work after this line too
	}{
		{"no Telegram variables, Ctrl-C", os.Interrupt, nil, "no Telegram taps"},
		// Every request of the binary ends at the proxy, which refuses it.
		{"Telegram cannot be reached, SIGTERM", syscall.SIGTERM, telegramVariables, "trying again in 1s"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), smokeRunTimeout)
			defer cancel()
			serve := exec.CommandContext(ctx, gogetjob.path, "-db", dbPath, "-config", configPath,
				"-prefilter", prefilterPath, "-score-profile", profilePath, "serve")
			serve.Dir, serve.Env = gogetjob.workDir, append(slices.Clone(gogetjob.env), test.env...)
			logPipe, err := serve.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := serve.Start(); err != nil {
				t.Fatal(err)
			}
			serveLog := bufio.NewReader(logPipe)
			firstLine, err := serveLog.ReadString('\n')
			if err != nil {
				t.Fatalf("serve ended before it listened: %v; log: %q", err, firstLine)
			}
			_, baseURL, _ := strings.Cut(strings.TrimSpace(firstLine), "listening on ")
			for line := ""; !strings.Contains(line, test.wantLog); {
				if line, err = serveLog.ReadString('\n'); err != nil {
					t.Fatalf("serve ended without the log line %q", test.wantLog)
				}
				if strings.Contains(line, "TEST-token") {
					t.Errorf("the token is in the log: %s", line)
				}
			}

			status, page := getOverHTTP(t, fmt.Sprintf("%s/jobs/%d", baseURL, jobID))
			if status != http.StatusOK || !strings.Contains(page, "HPC Engineer") {
				t.Errorf("status = %d, want 200 and the job's title; page:\n%s", status, page)
			}

			status, page = getOverHTTP(t, baseURL+"/companies")
			if status != http.StatusOK || !strings.Contains(page, "Check the board") {
				t.Errorf("/companies: status = %d, want 200 and the add form; page:\n%s", status, page)
			}

			status, page = getOverHTTP(t, baseURL+"/profile")
			if status != http.StatusOK || !strings.Contains(page, "zorbist") || !strings.Contains(page, "I like zorbs.") {
				t.Errorf("/profile: status = %d, want 200 and the two files; page:\n%s", status, page)
			}

			// The name of notify.base_url opens the page, a foreign one does not.
			for host, wantStatus := range map[string]int{"jobs.example.test:8080": http.StatusOK, "evil.example.test:8080": http.StatusMisdirectedRequest} {
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/profile", nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Host = host
				answer, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				answer.Body.Close()
				if answer.StatusCode != wantStatus {
					t.Errorf("/profile as %s: status = %d, want %d", host, answer.StatusCode, wantStatus)
				}
			}

			if err := serve.Process.Signal(test.signal); err != nil {
				t.Fatal(err)
			}
			logRest, _ := io.ReadAll(serveLog) // before Wait, which closes the pipe
			if err := serve.Wait(); err != nil {
				t.Errorf("serve after %v: %v, want exit 0; log:\n%s", test.signal, err, logRest)
			}
		})
	}
}

// As poll: a half-done setup must not look like a tap receiver that works.
func TestBinary_ServeWithOnlyOneTelegramVariableDoesNotStart(t *testing.T) {
	workDir := t.TempDir()
	gogetjob := buildGogetjob(t, workDir, startCountingProxy(t).url)
	gogetjob.env = append(slices.Clone(gogetjob.env), telegram.TokenEnv+"="+testBotToken)

	output, err := gogetjob.run(t, "-db", workDir+"/test.db", "-config", workDir+"/no-config.yaml", "serve")

	if want := telegram.ChatIDEnv + " is missing"; err == nil || !strings.Contains(string(output), want) {
		t.Errorf("serve: %v, want an error that says %q; output:\n%s", err, want, output)
	}
	if strings.Contains(string(output), "listening") {
		t.Errorf("serve has started:\n%s", output)
	}
}

func getOverHTTP(t *testing.T, url string) (status int, body string) {
	t.Helper()
	answer, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	text, err := io.ReadAll(answer.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer.StatusCode, string(text)
}
