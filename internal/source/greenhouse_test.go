package source

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// newFakeGreenhouse starts a local HTTP server that plays the role of
// boards-api.greenhouse.io, and returns a Greenhouse client pointed at it.
// The handler decides what the "API" answers. The server is shut down
// automatically when the test ends (t.Cleanup).
func newFakeGreenhouse(t *testing.T, handler http.HandlerFunc) *Greenhouse {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	g := NewGreenhouse(srv.Client(), DefaultMaxBodyBytes)
	g.baseURL = srv.URL // possible because the test is in the same package
	return g
}

// serveFile returns a handler that answers every request with a file from testdata/.
func serveFile(t *testing.T, path string) http.HandlerFunc {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}
}

// ---------------------------------------------------------------------------
// Happy path: a small hand-written fixture, so we know every expected value.
// ---------------------------------------------------------------------------

func TestGreenhouseFetch_ParsesJobs(t *testing.T) {
	g := newFakeGreenhouse(t, serveFile(t, "testdata/greenhouse_small.json"))

	jobs, err := g.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("got %d jobs, want 2", len(jobs))
	}
	for i, j := range jobs {
		if j.Hidden {
			t.Errorf("jobs[%d] Hidden = true; the public board only has shown jobs", i)
		}
	}

	j := jobs[0]
	if j.SourceJobID != "101" {
		t.Errorf("SourceJobID = %q, want %q", j.SourceJobID, "101")
	}
	if j.Title != "GPU Infrastructure Engineer" {
		t.Errorf("Title = %q", j.Title)
	}
	if j.Location != "Amsterdam" { // fixture has a trailing space
		t.Errorf("Location = %q, want trimmed %q", j.Location, "Amsterdam")
	}
	if j.URL != "https://job-boards.greenhouse.io/acme/jobs/101" {
		t.Errorf("URL = %q", j.URL)
	}

	if !slices.Equal(j.Departments, []string{"Engineering"}) {
		t.Errorf("expect the first job's Departments to be Engineering, got %q", j.Departments)
	}
	if !slices.Equal(j.Offices, []string{"Amsterdam"}) {
		t.Errorf("expect the first job's Offices to be Amsterdam, got %q", j.Offices)
	}

	if j.PostedAt != "2026-11-01T10:00:00-05:00" {
		t.Errorf("PostedAt = %q, want %q", j.PostedAt, "2026-11-01T10:00:00-05:00")
	}

	// Tags removed, whitespace collapsed, entities fully decoded
	// (Greenhouse double-escapes, so "&" arrives as "&amp;amp;").
	wantDesc := "About the role Build & run GPU clusters."
	if j.Description != wantDesc {
		t.Errorf("Description = %q,\n                   want %q", j.Description, wantDesc)
	}
}

// ---------------------------------------------------------------------------
// The request we send: right path, right query.
// ---------------------------------------------------------------------------

func TestGreenhouseFetch_RequestURL(t *testing.T) {
	var gotPath, gotContent, gotUA string
	g := newFakeGreenhouse(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotContent = r.URL.Query().Get("content")
		gotUA = r.UserAgent()
		w.Write([]byte(`{"jobs":[],"meta":{"total":0}}`))
	})

	if _, err := g.Fetch(context.Background(), "acme"); err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if gotPath != "/v1/boards/acme/jobs" {
		t.Errorf("path = %q, want /v1/boards/acme/jobs", gotPath)
	}
	if gotContent != "true" {
		t.Errorf("content query = %q, want true", gotContent)
	}
	if gotUA != userAgent {
		t.Errorf("User-Agent = %q, want %q", gotUA, userAgent)
	}
}

// ---------------------------------------------------------------------------
// Failures must come back as errors, never as an empty list
// (otherwise the poller would mark every job as delisted).
// Table-driven: one row per scenario, one loop runs them all.
// ---------------------------------------------------------------------------

func TestGreenhouseFetch_Errors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "not found", status: http.StatusNotFound, body: `{}`},
		{name: "rate limited", status: http.StatusTooManyRequests, body: ``},
		{name: "server error", status: http.StatusInternalServerError, body: ``},
		{name: "broken json", status: http.StatusOK, body: `{"jobs": [`},
		{name: "service unavailable", status: http.StatusServiceUnavailable, body: ``},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGreenhouse(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			})

			jobs, err := g.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatalf("expected an error, got nil (jobs=%v)", jobs)
			}
			if jobs != nil {
				t.Errorf("expected nil jobs on error, got %d", len(jobs))
			}
			if !strings.Contains(err.Error(), "acme") {
				t.Errorf("error should mention the slug, got: %v", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Sentinel errors: the poller decides what to do by checking errors.Is,
// so 404 and 429 must carry ErrNotFound / ErrRateLimited, and other
// failures must carry neither.
// ---------------------------------------------------------------------------

func TestGreenhouseFetch_SentinelErrors(t *testing.T) {
	if ErrNotFound == nil || ErrRateLimited == nil {
		t.Fatal("ErrNotFound and ErrRateLimited must be set (see errors.go)")
	}
	if errors.Is(ErrNotFound, ErrRateLimited) {
		t.Fatal("ErrNotFound and ErrRateLimited must be different errors")
	}

	tests := []struct {
		name         string
		status       int
		wantNotFound bool
		wantLimited  bool
	}{
		{name: "404 is not found", status: http.StatusNotFound, wantNotFound: true},
		{name: "429 is rate limited", status: http.StatusTooManyRequests, wantLimited: true},
		{name: "500 is neither", status: http.StatusInternalServerError},
		{name: "503 is neither", status: http.StatusServiceUnavailable},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGreenhouse(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			})

			_, err := g.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if got := errors.Is(err, ErrNotFound); got != tc.wantNotFound {
				t.Errorf("errors.Is(err, ErrNotFound) = %v, want %v (err: %v)", got, tc.wantNotFound, err)
			}
			if got := errors.Is(err, ErrRateLimited); got != tc.wantLimited {
				t.Errorf("errors.Is(err, ErrRateLimited) = %v, want %v (err: %v)", got, tc.wantLimited, err)
			}
			// Wrapping must keep the context, not replace it.
			if !strings.Contains(err.Error(), "acme") {
				t.Errorf("error should still mention the slug, got: %v", err)
			}
		})
	}
}

// Greenhouse sometimes sends titles with spaces around them
// (" Knowledge Architect"); they must be trimmed.
func TestGreenhouseFetch_TrimsTitle(t *testing.T) {
	g := newFakeGreenhouse(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"jobs":[{"id":1,"title":"  Knowledge Architect ","location":{"name":"Remote"},
			"absolute_url":"https://example.com/1","content":""}],"meta":{"total":1}}`))
	})
	jobs, err := g.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(jobs) != 1 || jobs[0].Title != "Knowledge Architect" {
		t.Fatalf("jobs = %+v, want one job titled %q", jobs, "Knowledge Architect")
	}
}

// A board with zero open jobs is a success, not a failure: nil error, 0 jobs.
// The poller relies on this: it delists jobs only after a successful fetch.
func TestGreenhouseFetch_EmptyBoard(t *testing.T) {
	g := newFakeGreenhouse(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"jobs":[],"meta":{"total":0}}`))
	})

	jobs, err := g.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("empty board should not be an error, got: %v", err)
	}
	if len(jobs) != 0 {
		t.Errorf("got %d jobs, want 0", len(jobs))
	}
}

// ---------------------------------------------------------------------------
// Timeouts: a slow server must not hang Fetch forever.
// ---------------------------------------------------------------------------

func TestGreenhouseFetch_ContextTimeout(t *testing.T) {
	g := newFakeGreenhouse(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second): // pretend to be very slow
		case <-r.Context().Done(): // stop early once the client gives up
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := g.Fetch(ctx, "acme")
	if err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Fetch took %v; it should give up after ~50ms", elapsed)
	}
}

// ---------------------------------------------------------------------------
// Real data: the file you downloaded from Together AI. Values change whenever
// you re-download it, so only check things that must hold for every job.
// ---------------------------------------------------------------------------

func TestGreenhouseFetch_RealFixture(t *testing.T) {
	g := newFakeGreenhouse(t, serveFile(t, "testdata/greenhouse_togetherai.json"))

	jobs, err := g.Fetch(context.Background(), "togetherai")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) == 0 {
		t.Fatal("got 0 jobs from the real fixture")
	}
	for i, j := range jobs {
		if j.SourceJobID == "" || j.Title == "" || j.URL == "" {
			t.Errorf("job %d has an empty ID, title or URL: %+v", i, j)
		}
		if strings.Contains(j.Description, "<") {
			t.Errorf("job %d description still contains HTML: %.80q", i, j.Description)
		}
	}
}
