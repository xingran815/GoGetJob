package main

// Smoke test of the binary for issue #42: `gogetjob serve` listens on
// serve.addr, answers with a job page, and exits 0 on Ctrl-C and SIGTERM.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"gogetjob/internal/store"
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
	if err := os.WriteFile(configPath, []byte("serve:\n  addr: 127.0.0.1:0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, signal := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), smokeRunTimeout)
			defer cancel()
			serve := exec.CommandContext(ctx, gogetjob.path, "-db", dbPath, "-config", configPath, "serve")
			serve.Dir, serve.Env = gogetjob.workDir, gogetjob.env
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

			status, page := getOverHTTP(t, fmt.Sprintf("%s/jobs/%d", baseURL, jobID))
			if status != http.StatusOK || !strings.Contains(page, "HPC Engineer") {
				t.Errorf("status = %d, want 200 and the job's title; page:\n%s", status, page)
			}

			if err := serve.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			logRest, _ := io.ReadAll(serveLog) // before Wait, which closes the pipe
			if err := serve.Wait(); err != nil {
				t.Errorf("serve after %v: %v, want exit 0; log:\n%s", signal, err, logRest)
			}
		})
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
