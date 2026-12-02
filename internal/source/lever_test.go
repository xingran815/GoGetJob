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

// newFakeLever starts a local HTTP server that plays the role of
// api.lever.co, and returns a Lever client pointed at it. The EU host is a
// second server that answers 404 (board not there), unless a test changes it.
func newFakeLever(t *testing.T, handler http.HandlerFunc) *Lever {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	eu := httptest.NewServer(http.HandlerFunc(leverNotFound))
	t.Cleanup(eu.Close)

	l := NewLever(srv.Client(), DefaultMaxBodyBytes)
	l.baseURL = srv.URL
	l.euBaseURL = eu.URL
	return l
}

// leverNotFound answers like Lever does for an unknown board.
func leverNotFound(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotFound)
	w.Write([]byte(`{"ok":false,"error":"Document not found"}`))
}

func TestLeverName(t *testing.T) {
	// Must match companies.ats in the database and the key in initSources.
	if got := NewLever(nil, 0).Name(); got != "lever" {
		t.Errorf("Name() = %q, want %q", got, "lever")
	}
}

// ---------------------------------------------------------------------------
// Deadline: a large board answers slowly (issue #22, part D).
// ---------------------------------------------------------------------------

// pollDefaultFetchTimeout is poller.DefaultFetchTimeout; that package
// imports this one, so it cannot be imported here.
const pollDefaultFetchTimeout = 8 * time.Second

// Lever names its own deadline (SlowSource), longer than the poll's
// default, and its default HTTP client must not cut in before it.
func TestLeverFetchTimeout(t *testing.T) {
	l := NewLever(nil, 0)

	if got := l.FetchTimeout(); got != 30*time.Second {
		t.Errorf("FetchTimeout() = %v, want 30s (a large board takes up to ~9s)", got)
	}
	if got := l.httpClient.Timeout; got < l.FetchTimeout() {
		t.Errorf("default HTTP client timeout = %v, want at least FetchTimeout() = %v", got, l.FetchTimeout())
	}
}

// A board that answers after 11 s (longer than the poll's 8 s default and
// the old 10 s HTTP timeout) is read, with the real default HTTP client
// and the deadline the poller gives a SlowSource. It waits 11 s, so
// `go test -short` skips it.
func TestLeverFetch_SlowBoardSucceeds(t *testing.T) {
	if testing.Short() {
		t.Skip("waits 11 s for a slow fake server")
	}
	t.Parallel()

	const answerAfter = 11 * time.Second
	body, err := os.ReadFile("testdata/lever_small.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(answerAfter):
		case <-r.Context().Done(): // the client gave up: stop waiting
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}))
	t.Cleanup(srv.Close)

	l := NewLever(nil, 0) // the real default HTTP client, with its own timeout
	l.baseURL = srv.URL
	if l.FetchTimeout() <= answerAfter || answerAfter <= pollDefaultFetchTimeout {
		t.Fatalf("test setup: want poll default %v < answer after %v < FetchTimeout %v",
			pollDefaultFetchTimeout, answerAfter, l.FetchTimeout())
	}

	// The deadline the poller sets for a SlowSource.
	ctx, cancel := context.WithTimeout(context.Background(), l.FetchTimeout())
	defer cancel()

	jobs, err := l.Fetch(ctx, "acme")
	if err != nil {
		t.Fatalf("Fetch returned error: %v (a slow board must fit in the deadline)", err)
	}
	if len(jobs) != 2 {
		t.Errorf("got %d jobs, want 2", len(jobs))
	}
}

// ---------------------------------------------------------------------------
// Happy path: hand-written fixture, so every expected value is known.
// ---------------------------------------------------------------------------

func TestLeverFetch_ParsesJobs(t *testing.T) {
	l := newFakeLever(t, serveFile(t, "testdata/lever_small.json"))

	jobs, err := l.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("got %d jobs, want 2", len(jobs))
	}

	j := jobs[0]
	if j.SourceJobID != "aaaa-1111" {
		t.Errorf("SourceJobID = %q", j.SourceJobID)
	}
	if j.Title != "GPU Cluster Engineer" {
		t.Errorf("Title = %q, want it trimmed", j.Title)
	}
	if j.URL != "https://jobs.lever.co/acme/aaaa-1111" {
		t.Errorf("URL = %q, want the hostedUrl (not the applyUrl)", j.URL)
	}
	// allLocations: repeats and blanks dropped; the country code is added
	// to the primary location only; workplaceType "hybrid" adds "Hybrid".
	if want := []string{"Munich, DE", "Berlin"}; !slices.Equal(j.Offices, want) {
		t.Errorf("Offices = %q, want %q", j.Offices, want)
	}
	if want := "Munich, DE; Berlin; Hybrid"; j.Location != want {
		t.Errorf("Location = %q, want %q", j.Location, want)
	}
	if want := []string{"Infrastructure", "HPC"}; !slices.Equal(j.Departments, want) {
		t.Errorf("Departments = %q, want %q", j.Departments, want)
	}
	// createdAt 1788447503954 ms = 2026-09-03T14:58:23Z (UTC, seconds).
	if want := "2026-09-03T14:58:23Z"; j.PostedAt != want {
		t.Errorf("PostedAt = %q, want %q", j.PostedAt, want)
	}
	if j.Hidden {
		t.Error("Hidden = true; Lever only returns published jobs")
	}
	if j.EmploymentType != "Full-time" {
		t.Errorf("EmploymentType = %q, want categories.commitment as sent", j.EmploymentType)
	}
	// Description = descriptionPlain + each list (heading + bullets) +
	// additionalPlain, sections separated by a blank line. The lists are
	// not in descriptionPlain, so they must be added. "&lt;1ms" stays text.
	wantDesc := "About us\nWe build GPU clusters.\n\n" +
		"What You'll Do\n• Run NCCL tests\n• Tune InfiniBand & RoCE\n\n" +
		"What We Require\n• <1ms tail latency mindset\n\n" +
		"Equal opportunity employer."
	if j.Description != wantDesc {
		t.Errorf("Description =\n%s\n--- want ---\n%s", j.Description, wantDesc)
	}

	r := jobs[1]
	// Empty allLocations: fall back to location. "US" is already a word
	// in "Remote - US", so it is not added; "Remote" is not added twice.
	if want := "Remote - US"; r.Location != want {
		t.Errorf("remote Location = %q, want %q", r.Location, want)
	}
	// Same department and team: listed once.
	if want := []string{"Infrastructure"}; !slices.Equal(r.Departments, want) {
		t.Errorf("Departments = %q, want %q", r.Departments, want)
	}
	// Empty descriptionPlain: fall back to the HTML, unescaped once.
	if want := "Keep <b> things running & on call."; r.Description != want {
		t.Errorf("Description = %q, want %q", r.Description, want)
	}
}

func TestLeverToJob_Location(t *testing.T) {
	tests := []struct {
		name         string
		location     string
		all          []string
		country      string
		workplace    string
		wantLocation string
	}{
		{name: "onsite", all: []string{"Paris"}, country: "FR", workplace: "onsite", wantLocation: "Paris, FR; Onsite"},
		{name: "remote", all: []string{"Warsaw"}, country: "PL", workplace: "remote", wantLocation: "Warsaw, PL; Remote"},
		{name: "unspecified adds nothing", all: []string{"Paris"}, country: "FR", workplace: "unspecified", wantLocation: "Paris, FR"},
		{name: "no country", all: []string{"Paris"}, workplace: "hybrid", wantLocation: "Paris; Hybrid"},
		{name: "code is not a substring match", all: []string{"Austin, TX"}, country: "US", wantLocation: "Austin, TX, US"},
		{name: "code already a word", all: []string{"New York, NY, US"}, country: "US", wantLocation: "New York, NY, US"},
		{name: "remote already in name", all: []string{"Remote, Europe"}, workplace: "remote", wantLocation: "Remote, Europe"},
		{name: "nothing but workplace", workplace: "remote", wantLocation: "Remote"},
		{name: "nothing at all", wantLocation: ""},
		{name: "fallback to location", location: "Lyon", country: "FR", wantLocation: "Lyon, FR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lj leverJob
			lj.Categories.Location = tt.location
			lj.Categories.AllLocations = tt.all
			lj.Country = tt.country
			lj.WorkplaceType = tt.workplace
			if got := lj.toJob().Location; got != tt.wantLocation {
				t.Errorf("Location = %q, want %q", got, tt.wantLocation)
			}
		})
	}
}

func TestLeverFetch_RequestURL(t *testing.T) {
	var gotPath, gotMode, gotUA string
	l := newFakeLever(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMode = r.URL.Query().Get("mode")
		gotUA = r.UserAgent()
		w.Write([]byte(`[]`))
	})
	if _, err := l.Fetch(context.Background(), "scaleway"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if want := "/v0/postings/scaleway"; gotPath != want {
		t.Errorf("request path = %q, want %q", gotPath, want)
	}
	if gotMode != "json" {
		t.Errorf("mode query = %q, want json", gotMode)
	}
	if gotUA != userAgent {
		t.Errorf("User-Agent = %q, want %q", gotUA, userAgent)
	}
}

// ---------------------------------------------------------------------------
// EU host: a board missing on the global host is looked up on the EU host.
// ---------------------------------------------------------------------------

func TestLeverFetch_EUHostFallback(t *testing.T) {
	l := newFakeLever(t, leverNotFound) // global host doesn't have the board
	var euCalls int
	eu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		euCalls++
		w.Write([]byte(`[{"id":"eu-1","text":"T","categories":{"location":"Berlin"},
			"hostedUrl":"https://jobs.eu.lever.co/acme/eu-1"}]`))
	}))
	t.Cleanup(eu.Close)
	l.euBaseURL = eu.URL

	jobs, err := l.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if euCalls != 1 || len(jobs) != 1 || jobs[0].SourceJobID != "eu-1" {
		t.Fatalf("euCalls = %d, jobs = %+v; want 1 call and job eu-1", euCalls, jobs)
	}
}

// A board found on the global host never costs a request to the EU host.
func TestLeverFetch_NoEUCallWhenFound(t *testing.T) {
	l := newFakeLever(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[]`)) })
	var euCalls int
	eu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { euCalls++ }))
	t.Cleanup(eu.Close)
	l.euBaseURL = eu.URL

	if _, err := l.Fetch(context.Background(), "acme"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if euCalls != 0 {
		t.Errorf("EU host called %d times, want 0", euCalls)
	}
}

// Only a 404 means "maybe on the EU host". A 500 or 429 on the global host
// is returned as is, without asking the EU host.
func TestLeverFetch_NoEUCallOnOtherErrors(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusTooManyRequests} {
		l := newFakeLever(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
		var euCalls int
		eu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { euCalls++ }))
		t.Cleanup(eu.Close)
		l.euBaseURL = eu.URL

		if _, err := l.Fetch(context.Background(), "acme"); err == nil {
			t.Errorf("status %d: expected an error", status)
		}
		if euCalls != 0 {
			t.Errorf("status %d: EU host called %d times, want 0", status, euCalls)
		}
	}
}

// ---------------------------------------------------------------------------
// Errors: same contract as the other sources, (nil, err) on any failure,
// and 404 / 429 carry the sentinel errors the poller checks with errors.Is.
// ---------------------------------------------------------------------------

func TestLeverFetch_Errors(t *testing.T) {
	tests := []struct {
		name         string
		status       int
		body         string
		wantNotFound bool
		wantLimited  bool
	}{
		{name: "404 on both hosts is not found", status: http.StatusNotFound, body: `{"ok":false,"error":"Document not found"}`, wantNotFound: true},
		{name: "429 is rate limited", status: http.StatusTooManyRequests, wantLimited: true},
		{name: "500 is neither", status: http.StatusInternalServerError},
		{name: "broken json", status: http.StatusOK, body: `[{"id": `},
		{name: "object instead of array", status: http.StatusOK, body: `{"ok":true}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l := newFakeLever(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			})

			jobs, err := l.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatalf("expected an error, got nil (jobs=%v)", jobs)
			}
			if jobs != nil {
				t.Errorf("expected nil jobs on error, got %d", len(jobs))
			}
			if !strings.Contains(err.Error(), "lever acme") {
				t.Errorf("error should start with the ATS and slug, got: %v", err)
			}
			if got := errors.Is(err, ErrNotFound); got != tc.wantNotFound {
				t.Errorf("errors.Is(err, ErrNotFound) = %v, want %v (err: %v)", got, tc.wantNotFound, err)
			}
			if got := errors.Is(err, ErrRateLimited); got != tc.wantLimited {
				t.Errorf("errors.Is(err, ErrRateLimited) = %v, want %v (err: %v)", got, tc.wantLimited, err)
			}
		})
	}
}

// An empty board is a success: nil error, 0 jobs, so the poller may delist.
func TestLeverFetch_EmptyBoard(t *testing.T) {
	l := newFakeLever(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[]`)) })
	jobs, err := l.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("empty board should not be an error, got: %v", err)
	}
	if jobs == nil || len(jobs) != 0 {
		t.Errorf("jobs = %v, want an empty, non-nil slice", jobs)
	}
}

func TestLeverFetch_ContextTimeout(t *testing.T) {
	l := newFakeLever(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := l.Fetch(ctx, "acme"); err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Fetch took %v; it should give up after ~50ms", elapsed)
	}
}

// ---------------------------------------------------------------------------
// Real data: Scaleway's board, downloaded 2026-11-28. Only check things that
// must hold for every job, since values change when it is re-downloaded.
// ---------------------------------------------------------------------------

func TestLeverFetch_RealFixture(t *testing.T) {
	l := newFakeLever(t, serveFile(t, "testdata/lever_scaleway.json"))

	jobs, err := l.Fetch(context.Background(), "scaleway")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) == 0 {
		t.Fatal("got 0 jobs from the real fixture")
	}
	seen := map[string]bool{}
	for i, j := range jobs {
		if j.SourceJobID == "" || j.Title == "" || j.URL == "" || j.Location == "" || j.PostedAt == "" {
			t.Errorf("job %d has an empty required field: %+v", i, j)
		}
		if !strings.HasPrefix(j.URL, "https://jobs.lever.co/scaleway/") {
			t.Errorf("job %d URL = %q", i, j.URL)
		}
		if strings.Contains(j.Description, "<div") || strings.Contains(j.Description, "<li") {
			t.Errorf("job %d description still has HTML tags", i)
		}
		if seen[j.SourceJobID] {
			t.Errorf("job ID %s appears twice", j.SourceJobID)
		}
		seen[j.SourceJobID] = true
	}
}
