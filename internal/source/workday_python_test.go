package source

// Rules checked here (the Python worker of the Workday client, #35):
//
//	same request          the server sees Go's method, path and body
//	Chrome headers        User-Agent and Accept-Encoding come from Chrome (impersonate);
//	                      Go's other headers (Accept, Content-Type) still arrive
//	once                  no retry (429 too), no redirect: a 3xx goes back to Go
//	any failure = error   crash, exit code != 0, bad JSON, cancelled context
//	body limit            a body over the limit is still an error
//
// Tests that need curl_cffi look for a Python that has it: the one in
// GOGETJOB_TEST_WORKDAY_PYTHON, else python3. Without one they skip,
// unless GOGETJOB_TEST_WORKDAY_PYTHON is set: then they fail. CI's worker
// step sets it, so a missing curl_cffi fails CI. Tests with a fake
// "python" (a shell script) need no curl_cffi.
//
// With GOGETJOB_TEST_WORKDAY_PYTHON set, all other Workday tests send
// their requests through the worker too (see newWorkdayWith):
//
//	GOGETJOB_TEST_WORKDAY_PYTHON=python3 go test ./internal/source

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// wdPythonEnv names the Python (with curl_cffi) for the worker tests.
const wdPythonEnv = "GOGETJOB_TEST_WORKDAY_PYTHON"

// wdTestPython returns a Python with curl_cffi: the one in
// GOGETJOB_TEST_WORKDAY_PYTHON, else python3. Without one the test is
// skipped, or fails when GOGETJOB_TEST_WORKDAY_PYTHON is set.
func wdTestPython(t *testing.T) string {
	t.Helper()
	python := os.Getenv(wdPythonEnv)
	if python == "" {
		python = "python3"
	}
	err := CheckWorkdayPython(context.Background(), python)
	if err == nil {
		return python
	}
	if os.Getenv(wdPythonEnv) != "" {
		t.Fatalf("no Python with curl_cffi: %v", err)
	}
	t.Skipf("no Python with curl_cffi (%v): pip install -r requirements.txt, or set %s", err, wdPythonEnv)
	return ""
}

// wdForward is how the Workday test transport sends requests on: through
// the Python worker when GOGETJOB_TEST_WORKDAY_PYTHON is set (a Python
// without curl_cffi then fails the tests), else through Go's transport.
func wdForward(maxBodyBytes int64) http.RoundTripper {
	python := os.Getenv(wdPythonEnv)
	if python == "" {
		return http.DefaultTransport
	}
	return newPythonTransport(python, maxBodyBytes)
}

// fakePython writes a shell script that stands in for python3: it
// ignores its arguments and runs body.
func fakePython(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "python")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// --- with curl_cffi ---

// The server sees the same request through the worker as through Go,
// with Chrome's User-Agent: a list request (POST with a JSON body) and a
// detail request (GET).
func TestWorkdayWorker_ServerSeesGoRequestWithChromeHeaders(t *testing.T) {
	python := wdTestPython(t)

	run := func(forward http.RoundTripper) []wdSeen {
		serverLog := new(wdLog) // what the server received
		handler := func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			serverLog.add(wdSeen{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(body)})
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				w.Write([]byte(wdReadFile(t, "testdata/workday_small_detail.json")))
				return
			}
			w.Write([]byte(wdPage(1, []string{"JR1001"}, "")))
		}
		client, _ := newWorkdayThrough(t, handler, DefaultMaxBodyBytes, nil, forward)
		if _, err := client.Fetch(context.Background(), wdSlug); err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if _, err := client.FetchDetail(context.Background(), wdSlug, JobRef{URL: wdDetailURL}); err != nil {
			t.Fatalf("FetchDetail: %v", err)
		}
		return serverLog.all()
	}

	viaGo := run(http.DefaultTransport)
	viaPython := run(newPythonTransport(python, 0))

	if len(viaGo) != len(viaPython) {
		t.Fatalf("%d requests through Go, %d through the worker", len(viaGo), len(viaPython))
	}
	for i := range viaGo {
		goSaw, pySaw := viaGo[i], viaPython[i]
		if goSaw.method != pySaw.method || goSaw.path != pySaw.path || goSaw.body != pySaw.body {
			t.Errorf("request %d: Go sent %s %s %q, the worker %s %s %q",
				i, goSaw.method, goSaw.path, goSaw.body, pySaw.method, pySaw.path, pySaw.body)
		}
		for _, name := range []string{"Accept", "Content-Type"} { // Go's headers that arrive unchanged
			if !slices.Equal(goSaw.header[name], pySaw.header[name]) {
				t.Errorf("request %d %s: Go sent %q, the worker %q", i, name, goSaw.header[name], pySaw.header[name])
			}
		}
		if ua := pySaw.header.Get("User-Agent"); !strings.Contains(ua, "Chrome/") {
			t.Errorf("request %d User-Agent = %q, want Chrome's", i, ua)
		}
	}
}

// A 429 gives ErrRateLimited with Retry-After in the text, after one
// request: the worker does not retry.
func TestWorkdayWorker_RateLimitedOnceWithRetryAfter(t *testing.T) {
	python := wdTestPython(t)
	serverLog := new(wdLog) // what the worker really sent
	handler := func(w http.ResponseWriter, r *http.Request) {
		serverLog.add(wdSeen{method: r.Method, path: r.URL.Path})
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}
	client, _ := newWorkdayThrough(t, handler, 0, nil, newPythonTransport(python, 0))

	jobs, err := client.Fetch(context.Background(), wdSlug)
	if jobs != nil || !errors.Is(err, ErrRateLimited) {
		t.Fatalf("Fetch = %v, %v; want nil, ErrRateLimited", jobs, err)
	}
	if !strings.Contains(err.Error(), "Retry-After") || !strings.Contains(err.Error(), "120") {
		t.Errorf("error %q, want Retry-After 120 in it", err)
	}
	if serverLog.count() != 1 {
		t.Errorf("server saw %d requests, want 1 (no retry)", serverLog.count())
	}
}

// A 3xx goes back to Go unchanged: the worker follows no redirect.
func TestWorkdayWorker_RedirectGoesBackToGo(t *testing.T) {
	python := wdTestPython(t)
	serverLog := new(wdLog)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverLog.add(wdSeen{method: r.Method, path: r.URL.Path})
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	t.Cleanup(server.Close)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := newPythonTransport(python, 0).RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/elsewhere" {
		t.Errorf("got %d Location %q, want 302 Location /elsewhere", resp.StatusCode, resp.Header.Get("Location"))
	}
	if serverLog.count() != 1 {
		t.Errorf("server saw %d requests, want 1 (no redirect followed)", serverLog.count())
	}
}

// A gzip answer reaches Go decoded, without its old encoding and length.
func TestWorkdayWorker_GzipAnswerIsDecoded(t *testing.T) {
	python := wdTestPython(t)
	page := wdPage(1, []string{"JR1001"}, "")
	handler := func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			t.Errorf("Accept-Encoding = %q, want gzip in it", r.Header.Get("Accept-Encoding"))
		}
		var zipped bytes.Buffer
		zw := gzip.NewWriter(&zipped)
		zw.Write([]byte(page))
		zw.Close()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(zipped.Bytes())
	}
	client, _ := newWorkdayThrough(t, handler, 0, nil, newPythonTransport(python, 0))

	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(jobs) != 1 || jobs[0].SourceJobID != "JR1001" {
		t.Errorf("jobs = %+v, want one job JR1001", jobs)
	}
}

// A body over the limit is an error through the worker, as through Go.
func TestWorkdayWorker_BodyOverLimitIsAnError(t *testing.T) {
	python := wdTestPython(t)
	page := wdPage(1, []string{"JR1001"}, "")
	limit := int64(len(page) - 1)
	client, _ := newWorkdayThrough(t, wdServe(page), limit, nil, newPythonTransport(python, limit))

	jobs, err := client.Fetch(context.Background(), wdSlug)
	if jobs != nil || err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("Fetch = %v, %v; want nil and a \"larger than\" error", jobs, err)
	}
}

// --- with a fake python: no curl_cffi needed ---

// Each way the worker can fail is an error, and Fetch returns (nil, err),
// so nothing is delisted.
func TestWorkdayWorker_FailuresAreErrors(t *testing.T) {
	tests := []struct {
		name     string
		script   string // body of the fake python
		wantText string // part of the error
	}{
		{"exit code 1", `cat >/dev/null; echo "ConnectionError: boom" >&2; exit 1`, "ConnectionError: boom"},
		{"crash", `cat >/dev/null; kill -9 $$`, "killed"},
		{"exit 0, no output", `cat >/dev/null`, "not the expected JSON"},
		{"exit 0, wrong JSON", `cat >/dev/null; echo '{"code": 200}'`, "not the expected JSON"},
		{"exit 0, text after the JSON", `cat >/dev/null; echo '{"status": 200, "headers": [], "body": ""}garbage'`, "not the expected JSON"},
		{"exit 1, no stderr", `cat >/dev/null; exit 1`, "(no stderr)"},
		{"bad status", `cat >/dev/null; echo '{"status": 0, "headers": [], "body": ""}'`, "bad status"},
		{"body not base64", `cat >/dev/null; echo '{"status": 200, "headers": [], "body": "%%%"}'`, "base64"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			python := fakePython(t, test.script)
			client, _ := newWorkdayThrough(t, wdServe(wdPage(0, nil, "")), 0, nil, newPythonTransport(python, 0))

			jobs, err := client.Fetch(context.Background(), wdSlug)
			if jobs != nil || err == nil {
				t.Fatalf("Fetch = %v, %v; want nil and an error", jobs, err)
			}
			if !strings.Contains(err.Error(), test.wantText) {
				t.Errorf("error %q, want %q in it", err, test.wantText)
			}
		})
	}
}

// Go keeps at most its stdout limit of the worker's answer, even when
// the worker sends far more (a broken body limit in the script).
func TestWorkdayWorker_StdoutOverLimitIsAnError(t *testing.T) {
	python := fakePython(t, `cat >/dev/null; head -c 3000000 /dev/zero`) // 3 MB; limit ~1 MB + 4/3 of 10 bytes
	client, _ := newWorkdayThrough(t, wdServe(wdPage(0, nil, "")), 0, nil, newPythonTransport(python, 10))

	jobs, err := client.Fetch(context.Background(), wdSlug)
	if jobs != nil || err == nil || !strings.Contains(err.Error(), "answer over") {
		t.Fatalf("Fetch = %v, %v; want nil and an \"answer over\" error", jobs, err)
	}
}

// Only http and https reach the worker: curl would also open file:// and
// other schemes, for example after a redirect.
func TestWorkdayWorker_OnlyHTTPAndHTTPS(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	python := fakePython(t, `touch '`+started+`'; exit 1`)

	req, err := http.NewRequest(http.MethodGet, "file:///etc/hosts", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := newPythonTransport(python, 0).RoundTrip(req)
	if resp != nil || err == nil || !strings.Contains(err.Error(), "scheme") {
		t.Errorf("RoundTrip = %v, %v; want nil and a scheme error", resp, err)
	}
	if _, statErr := os.Stat(started); statErr == nil {
		t.Error("the worker was started for a file:// URL")
	}
}

// A cancelled context stops a worker that hangs.
func TestWorkdayWorker_CancelStopsTheWorker(t *testing.T) {
	python := fakePython(t, `exec sleep 30`)
	client, _ := newWorkdayThrough(t, wdServe(wdPage(0, nil, "")), 0, nil, newPythonTransport(python, 0))

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	jobs, err := client.Fetch(ctx, wdSlug)
	if jobs != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Fetch = %v, %v; want nil, context.DeadlineExceeded", jobs, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v, want the worker stopped at once", took)
	}
}

func TestCheckWorkdayPython(t *testing.T) {
	if err := CheckWorkdayPython(context.Background(), fakePython(t, `echo "Traceback..." >&2; echo "ModuleNotFoundError: no module xyz" >&2; exit 1`)); err == nil ||
		!strings.Contains(err.Error(), "ModuleNotFoundError: no module xyz") {
		t.Errorf("err = %v, want the last line of stderr in it", err)
	}
	if err := CheckWorkdayPython(context.Background(), fakePython(t, `exit 0`)); err != nil {
		t.Errorf("err = %v, want nil", err)
	}
}
