package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// smokeRunTimeout is how long one run of the binary may take. Each run
// takes about a second; a hanging run fails here instead of holding CI
// until go test's own 10 minute limit.
const smokeRunTimeout = time.Minute

// TestBinary_RunsOnAFreshDatabaseWithoutNetwork builds the gogetjob binary
// and runs it the way cron and the owner do, on a fresh database in a temp
// folder (#38):
//
//	gogetjob -db <tmp>/test.db migrate        exits 0
//	gogetjob -db <tmp>/test.db migrate        exits 0 again: the schema is current
//	gogetjob -db <tmp>/test.db company list   exits 0 on the empty database
//	gogetjob -db <tmp>/test.db discover import <file>
//	                                          exits 0 with an invalid line in the file
//	gogetjob -db <tmp>/test.db -config <none> -prefilter <none> poll
//	                                          exits 0 and sends no request
//
// The other tests call runPoll and runCompany directly; only this one
// checks the flags and the wiring in main.go. It needs no network and no
// private profile/ files.
func TestBinary_RunsOnAFreshDatabaseWithoutNetwork(t *testing.T) {
	workDir := t.TempDir()
	proxy := startCountingProxy(t)
	gogetjob := buildGogetjob(t, workDir, proxy.url)

	dbPath := filepath.Join(workDir, "test.db")
	missingConfig := filepath.Join(workDir, "no-config.yaml")
	missingPrefilter := filepath.Join(workDir, "no-prefilter.yaml")
	pollArgs := []string{"-db", dbPath, "-config", missingConfig, "-prefilter", missingPrefilter, "poll"}

	boardList := filepath.Join(workDir, "boards.txt")
	if err := os.WriteFile(boardList, []byte("lever example-co\nworkday acme\n"), 0o600); err != nil { // made up
		t.Fatal(err)
	}

	gogetjob.runWantExitZero(t, "-db", dbPath, "migrate")
	gogetjob.runWantExitZero(t, "-db", dbPath, "migrate")
	gogetjob.runWantExitZero(t, "-db", dbPath, "company", "list")
	imported, err := gogetjob.run(t, "-db", dbPath, "discover", "import", boardList)
	if err != nil || !strings.Contains(string(imported), "added=1 ") || !strings.Contains(string(imported), `line 2: workday slug "acme"`) {
		t.Errorf("discover import: %v, want exit 0, 1 board added and line 2 invalid; output:\n%s", err, imported)
	}
	gogetjob.runWantExitZero(t, pollArgs...)
	if requests := proxy.requests.Load(); requests != 0 {
		t.Errorf("gogetjob sent %d requests, want none: the database has no companies", requests)
	}

	// Control: with one company, poll must send a request, and it must
	// reach the proxy. Else "no request" above proves nothing. The exit
	// code is not checked: the fetch fails at the proxy.
	gogetjob.runWantExitZero(t, "-db", dbPath, "company", "add", "greenhouse", "example-co", "Example Co") // made up
	gogetjob.run(t, pollArgs...)
	if proxy.requests.Load() == 0 {
		t.Error("a poll with one company sent no request through the proxy: " +
			"the proxy variables do not reach the binary, so the no-request check proves nothing")
	}
}

// countingProxy is a fake HTTP proxy that only counts. The binary gets
// its URL as HTTP_PROXY and HTTPS_PROXY, so every request Go's HTTP
// client sends to a job board arrives here instead of on the internet.
// The Workday worker is a Python process and is not counted; in the temp
// folder it cannot start (no venv/).
type countingProxy struct {
	url      string       // http://127.0.0.1:<port>
	requests atomic.Int64 // requests received; an HTTPS request arrives as one CONNECT
}

// startCountingProxy starts a countingProxy; the test stops it.
func startCountingProxy(t *testing.T) *countingProxy {
	proxy := &countingProxy{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.requests.Add(1)
		http.Error(w, "smoke test: gogetjob must not send requests", http.StatusBadGateway)
	}))
	t.Cleanup(server.Close)
	proxy.url = server.URL
	return proxy
}

// builtBinary is the gogetjob binary of one smoke test.
type builtBinary struct {
	path    string   // the binary, inside workDir
	workDir string   // working directory of every run: relative paths (venv/, data/) stay inside it
	env     []string // environment of every run (see buildGogetjob)
}

// buildGogetjob builds the binary into workDir with `go build`. Its runs
// get this process's environment without proxy variables, the Anthropic
// API key and the Telegram variables, then HTTP_PROXY and HTTPS_PROXY set
// to proxyURL. A NO_PROXY left from the caller's environment could let a
// request skip the proxy; a key or a bot token in the caller's shell would
// make poll build the scorer or the sender.
//
// "go" is the same Go that runs this test: go test puts its own bin
// folder first in PATH. -buildvcs=false: the build needs no git (the
// review bot's copy of the repo may have none); nothing here reads the
// version stamp.
func buildGogetjob(t *testing.T, workDir, proxyURL string) builtBinary {
	t.Helper()
	path := filepath.Join(workDir, "gogetjob")
	output, err := exec.Command("go", "build", "-buildvcs=false", "-o", path, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}

	env := slices.DeleteFunc(os.Environ(), func(variable string) bool {
		return isProxyVariable(variable) || isAnthropicVariable(variable) || isTelegramVariable(variable)
	})
	env = append(env, "HTTP_PROXY="+proxyURL, "HTTPS_PROXY="+proxyURL)
	return builtBinary{path: path, workDir: workDir, env: env}
}

// isProxyVariable reports whether variable ("NAME=value") is one that Go's
// HTTP client reads to pick a proxy, in upper or lower case.
func isProxyVariable(variable string) bool {
	name, _, _ := strings.Cut(variable, "=")
	switch strings.ToUpper(name) {
	case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY":
		return true
	}
	return false
}

// runWantExitZero runs the binary with args and fails the test unless it
// exits 0. The binary's log goes into the failure message.
func (binary builtBinary) runWantExitZero(t *testing.T, args ...string) {
	t.Helper()
	output, err := binary.run(t, args...)
	if err != nil {
		t.Fatalf("gogetjob %s: %v, want exit 0; output:\n%s", strings.Join(args, " "), err, output)
	}
}

// run runs the binary with args, for at most smokeRunTimeout, and returns
// its log and the error of a run that did not exit 0.
func (binary builtBinary) run(t *testing.T, args ...string) (output []byte, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), smokeRunTimeout)
	defer cancel()
	run := exec.CommandContext(ctx, binary.path, args...)
	run.Dir = binary.workDir
	run.Env = binary.env
	return run.CombinedOutput()
}
