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
// GOGETJOB_TEST_WORKDAY_PYTHON, else python3. Without one they skip
// locally and fail in CI (CI=true). Tests with a fake "python" (a shell
// script) need no curl_cffi.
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
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// wdPythonEnv names the Python (with curl_cffi) for the worker tests.
const wdPythonEnv = "GOGETJOB_TEST_WORKDAY_PYTHON"

var (
	wdPythonOnce  sync.Once
	wdPythonPath  string
	wdPythonError error
)

// findTestPython returns a Python with curl_cffi, or why there is none.
// The check runs once per test binary.
func findTestPython() (string, error) {
	wdPythonOnce.Do(func() {
		python := os.Getenv(wdPythonEnv)
		if python == "" {
			python = "python3"
		}
		wdPythonPath = python
		wdPythonError = CheckWorkdayPython(context.Background(), python)
	})
	return wdPythonPath, wdPythonError
}

// wdTestPython returns a Python with curl_cffi. Without one the test is
// skipped, or fails in CI or when GOGETJOB_TEST_WORKDAY_PYTHON is set.
func wdTestPython(t *testing.T) string {
	t.Helper()
	python, err := findTestPython()
	if err == nil {
		return python
	}
	if os.Getenv("CI") == "true" || os.Getenv(wdPythonEnv) != "" {
		t.Fatalf("no Python with curl_cffi: %v", err)
	}
	t.Skipf("no Python with curl_cffi (%v): pip install -r requirements.txt, or set %s", err, wdPythonEnv)
	return ""
}

// wdForward is how the Workday test transport sends requests on: through
// the Python worker when GOGETJOB_TEST_WORKDAY_PYTHON is set, else
// through Go's transport.
func wdForward(t *testing.T, maxBodyBytes int64) http.RoundTripper {
	t.Helper()
	if os.Getenv(wdPythonEnv) == "" {
		return http.DefaultTransport
	}
	return newPythonTransport(wdTestPython(t), maxBodyBytes)
}

// fakePython writes a shell script that stands in for python3: it
// ignores its arguments and runs body.
func fakePython(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake python is a shell script")
	}
	path := filepath.Join(t.TempDir(), "python")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// --- the embedded script ---

func TestWorkdayWorker_ScriptIsEmbedded(t *testing.T) {
	onDisk, err := os.ReadFile("workday_worker.py")
	if err != nil {
		t.Fatal(err)
	}
	if workdayWorkerScript != string(onDisk) {
		t.Error("embedded script differs from workday_worker.py")
	}
}

// --- with curl_cffi ---

// serverSaw is one request as the test server received it.
type serverSaw struct {
	method string
	path   string
	header http.Header
	body   string
}

// The server sees the same request through the worker as through Go,
// with Chrome's User-Agent: a list request (POST with a JSON body) and a
// detail request (GET).
func TestWorkdayWorker_ServerSeesGoRequestWithChromeHeaders(t *testing.T) {
	python := wdTestPython(t)

	run := func(forward http.RoundTripper) []serverSaw {
		var mu sync.Mutex
		var saw []serverSaw
		handler := func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			saw = append(saw, serverSaw{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(body)})
			mu.Unlock()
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
		return saw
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
		if missing := headersMissing(goSaw.header, pySaw.header, chromeSetsHeaders); len(missing) > 0 {
			t.Errorf("request %d: Go's headers %v did not arrive through the worker\nGo:     %v\nworker: %v",
				i, missing, goSaw.header, pySaw.header)
		}
		if ua := pySaw.header.Get("User-Agent"); !strings.Contains(ua, "Chrome/") {
			t.Errorf("request %d User-Agent = %q, want Chrome's", i, ua)
		}
	}
}

// chromeSetsHeaders are the headers the worker leaves to curl_cffi's
// Chrome impersonation, so their value differs from Go's.
var chromeSetsHeaders = []string{"User-Agent", "Accept-Encoding"}

// headersMissing returns the names of headers in want that got lacks or
// has with other values, ignoring the order of the values and the
// headers named in skip.
func headersMissing(want, got http.Header, skip []string) []string {
	var missing []string
	for name, values := range want {
		if slices.Contains(skip, name) {
			continue
		}
		if !slices.Equal(slices.Sorted(slices.Values(values)), slices.Sorted(slices.Values(got[name]))) {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return missing
}

// A 429 gives ErrRateLimited with Retry-After in the text, after one
// request: the worker does not retry.
func TestWorkdayWorker_RateLimitedOnceWithRetryAfter(t *testing.T) {
	python := wdTestPython(t)
	var mu sync.Mutex
	var requests int // counted by the server: what the worker really sent
	handler := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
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
	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Errorf("server saw %d requests, want 1 (no retry)", requests)
	}
}

// A 3xx goes back to Go unchanged: the worker follows no redirect.
func TestWorkdayWorker_RedirectGoesBackToGo(t *testing.T) {
	python := wdTestPython(t)
	var requests int
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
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
	mu.Lock()
	defer mu.Unlock()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/elsewhere" {
		t.Errorf("got %d Location %q, want 302 Location /elsewhere", resp.StatusCode, resp.Header.Get("Location"))
	}
	if requests != 1 {
		t.Errorf("server saw %d requests, want 1 (no redirect followed)", requests)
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

// The client's timeout kills a worker whose server does not answer.
func TestWorkdayWorker_ClientTimeoutStopsTheWorker(t *testing.T) {
	python := wdTestPython(t)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	httpClient := &http.Client{Timeout: 2 * time.Second, Transport: newPythonTransport(python, 0)}
	start := time.Now()
	_, err := httpClient.Get(server.URL)
	if err == nil {
		t.Fatal("err = nil, want a timeout")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v, want about 2s", took)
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
		{"exit 0, not JSON", `cat >/dev/null; echo "hello"`, "not the expected JSON"},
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
