package source

import (
	"context"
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

	g := NewGreenhouse(srv.Client())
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

	// TODO(owner): check Departments == ["Engineering"] and Offices == ["Amsterdam"].
	//   Hint: slices can't be compared with ==. Look up slices.Equal (package "slices").
	if !slices.Equal(j.Departments, []strings{"Engineering"}) {
		t.Errorf("expect the first job's Departments to be Engineering, got %q", j.Departments)
	}
	if !slices.Equal(j.Offices, []strings{"Amsterdam"}) {
		t.Errorf("expect the first job's Offices to be Amsterdam, got %q", j.Offices)
	}

	// TODO(owner): check PostedAt.

	// EXPECTED TO FAIL until you strip HTML tags in Fetch. Make it pass.
	// Spec: tags removed, runs of whitespace collapsed to one space, trimmed,
	// and entities fully decoded. Watch out: Greenhouse escapes the HTML, so a
	// literal "&" arrives as "&amp;amp;" — one UnescapeString is not enough.
	wantDesc := "About the role Build & run GPU clusters."
	if j.Description != wantDesc {
		t.Errorf("Description = %q,\n                   want %q", j.Description, wantDesc)
	}
}

// ---------------------------------------------------------------------------
// The request we send: right path, right query.
// ---------------------------------------------------------------------------

func TestGreenhouseFetch_RequestURL(t *testing.T) {
	var gotPath, gotContent string
	g := newFakeGreenhouse(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotContent = r.URL.Query().Get("content")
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
		// TODO(owner): add a row for a 503 Service Unavailable.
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

// TODO(owner): TestGreenhouseFetch_EmptyBoard
//   A company with zero open jobs answers 200 with {"jobs":[],"meta":{"total":0}}.
//   This is NOT a failure: expect err == nil and len(jobs) == 0.
//   Why it matters: the poller delists jobs only after a successful fetch.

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
		// TODO(owner): once tags are stripped, also check that
		// j.Description contains no "<" characters.
	}
}
