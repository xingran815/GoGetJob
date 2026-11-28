package source

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// newFakeAshby starts a local HTTP server that plays the role of
// api.ashbyhq.com, and returns an Ashby client pointed at it.
func newFakeAshby(t *testing.T, handler http.HandlerFunc) *Ashby {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	a := NewAshby(srv.Client(), DefaultMaxBodyBytes)
	a.baseURL = srv.URL
	return a
}

func TestAshbyName(t *testing.T) {
	// Must match companies.ats in the database and the key in initSources.
	if got := NewAshby(nil, 0).Name(); got != "ashby" {
		t.Errorf("Name() = %q, want %q", got, "ashby")
	}
}

// ---------------------------------------------------------------------------
// Happy path: hand-written fixture, so every expected value is known.
// ---------------------------------------------------------------------------

func TestAshbyFetch_ParsesJobs(t *testing.T) {
	a := newFakeAshby(t, serveFile(t, "testdata/ashby_small.json"))

	jobs, err := a.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	// The third job has isListed=false: kept, with Hidden=true.
	if len(jobs) != 3 {
		t.Fatalf("got %d jobs, want 3 (unlisted job must be kept)", len(jobs))
	}
	for i, want := range []bool{false, false, true} {
		if jobs[i].Hidden != want {
			t.Errorf("jobs[%d] (%s) Hidden = %t, want %t", i, jobs[i].SourceJobID, jobs[i].Hidden, want)
		}
	}

	j := jobs[0]
	if j.SourceJobID != "aaaa-1111" {
		t.Errorf("SourceJobID = %q, want %q", j.SourceJobID, "aaaa-1111")
	}
	if j.Title != "GPU Cluster Engineer" {
		t.Errorf("Title = %q", j.Title)
	}
	if j.URL != "https://jobs.ashbyhq.com/acme/aaaa-1111" {
		t.Errorf("URL = %q, want the jobUrl (not the applyUrl)", j.URL)
	}
	// Primary "Munich" gets its country from the address; the secondary
	// location already names its country, so it is not added twice.
	// workplaceType "OnSite" adds "Onsite".
	if want := "Munich, Germany; Amsterdam, Netherlands; Onsite"; j.Location != want {
		t.Errorf("Location = %q, want %q", j.Location, want)
	}
	if want := []string{"Munich, Germany", "Amsterdam, Netherlands"}; !slices.Equal(j.Offices, want) {
		t.Errorf("Offices = %q, want %q", j.Offices, want)
	}
	if want := []string{"Infrastructure", "HPC"}; !slices.Equal(j.Departments, want) {
		t.Errorf("Departments = %q, want %q", j.Departments, want)
	}
	if j.Description != "Build GPU clusters." {
		t.Errorf("Description = %q, want descriptionPlain", j.Description)
	}
	if j.PostedAt != "2026-11-05T06:04:14.588+00:00" {
		t.Errorf("PostedAt = %q", j.PostedAt)
	}
	if j.EmploymentType != "FullTime" {
		t.Errorf("EmploymentType = %q, want Ashby's employmentType as sent", j.EmploymentType)
	}

	r := jobs[1]
	// Remote job: "Remote" is already in the location name, so not added again.
	if r.Location != "Remote - Europe" {
		t.Errorf("remote Location = %q, want %q", r.Location, "Remote - Europe")
	}
	// Same department and team: listed once.
	if want := []string{"Infrastructure"}; !slices.Equal(r.Departments, want) {
		t.Errorf("Departments = %q, want %q", r.Departments, want)
	}
	// Empty descriptionPlain: fall back to the HTML, turned into text.
	if !strings.Contains(r.Description, "NCCL & InfiniBand") || strings.Contains(r.Description, "<p>") {
		t.Errorf("Description = %q, want text from descriptionHtml", r.Description)
	}
}

// A remote job whose location name doesn't say "remote" gets "Remote" added.
func TestAshbyFetch_RemoteAdded(t *testing.T) {
	a := newFakeAshby(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"jobs":[{"id":"x","title":"T","location":"Germany",
			"secondaryLocations":[],"isListed":true,"isRemote":true,"workplaceType":"Remote",
			"jobUrl":"https://jobs.ashbyhq.com/acme/x","descriptionPlain":"d"}]}`))
	})
	jobs, err := a.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(jobs) != 1 || jobs[0].Location != "Germany; Remote" {
		t.Fatalf("jobs = %+v, want one job with Location %q", jobs, "Germany; Remote")
	}
}

// workplaceType decides the suffix, not isRemote: Ashby sets isRemote=true
// for Hybrid jobs too (137 of 732 real jobs on 2026-11-28).
func TestAshbyFetch_WorkplaceType(t *testing.T) {
	tests := []struct {
		name          string
		location      string
		isRemote      any // true, false, or nil (key absent)
		workplaceType any // "Remote", "Hybrid", "OnSite", or nil (key absent)
		wantLocation  string
	}{
		{name: "hybrid", location: "Berlin", isRemote: true, workplaceType: "Hybrid", wantLocation: "Berlin; Hybrid"},
		{name: "remote", location: "Germany", isRemote: true, workplaceType: "Remote", wantLocation: "Germany; Remote"},
		{name: "on-site", location: "Berlin", isRemote: false, workplaceType: "OnSite", wantLocation: "Berlin; Onsite"},
		{name: "both missing: unknown, no suffix", location: "San Francisco", wantLocation: "San Francisco"},
		{name: "remote, already in name", location: "Remote - Europe", isRemote: true, workplaceType: "Remote", wantLocation: "Remote - Europe"},
		{name: "hybrid, already in name", location: "Berlin (Hybrid)", isRemote: true, workplaceType: "Hybrid", wantLocation: "Berlin (Hybrid)"},
		{name: "hybrid, no location", location: "", isRemote: true, workplaceType: "Hybrid", wantLocation: "Hybrid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := map[string]any{
				"id": "x", "title": "T", "location": tt.location, "isListed": true,
				"jobUrl": "https://jobs.ashbyhq.com/acme/x", "descriptionPlain": "d",
			}
			if tt.isRemote != nil {
				job["isRemote"] = tt.isRemote
			}
			if tt.workplaceType != nil {
				job["workplaceType"] = tt.workplaceType
			}
			body, err := json.Marshal(map[string]any{"jobs": []any{job}})
			if err != nil {
				t.Fatal(err)
			}
			a := newFakeAshby(t, func(w http.ResponseWriter, r *http.Request) { w.Write(body) })

			jobs, err := a.Fetch(context.Background(), "acme")
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if len(jobs) != 1 {
				t.Fatalf("got %d jobs, want 1", len(jobs))
			}
			if jobs[0].Location != tt.wantLocation {
				t.Errorf("Location = %q, want %q", jobs[0].Location, tt.wantLocation)
			}
		})
	}
}

// An empty primary location (no name, no address) must not leave an empty
// office or a leading "; " in Location.
func TestAshbyToJob_EmptyPrimaryLocation(t *testing.T) {
	tests := []struct {
		name         string
		job          ashbyJob
		wantLocation string
		wantOffices  []string
	}{
		{
			name:         "remote, nothing else",
			job:          ashbyJob{IsRemote: true, WorkplaceType: "Remote"},
			wantLocation: "Remote",
			wantOffices:  nil,
		},
		{
			name:         "not remote, nothing else",
			job:          ashbyJob{},
			wantLocation: "",
			wantOffices:  nil,
		},
		{
			name: "secondary location only",
			job: ashbyJob{SecondaryLocations: []ashbyLocation{
				{Location: "Berlin, Germany"},
			}},
			wantLocation: "Berlin, Germany",
			wantOffices:  []string{"Berlin, Germany"},
		},
		{
			name: "secondary location only, remote",
			job: ashbyJob{IsRemote: true, WorkplaceType: "Remote", SecondaryLocations: []ashbyLocation{
				{Location: "Berlin, Germany"},
			}},
			wantLocation: "Berlin, Germany; Remote",
			wantOffices:  []string{"Berlin, Germany"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.job.toJob()
			if got.Location != tt.wantLocation {
				t.Errorf("Location = %q, want %q", got.Location, tt.wantLocation)
			}
			if !slices.Equal(got.Offices, tt.wantOffices) {
				t.Errorf("Offices = %q, want %q", got.Offices, tt.wantOffices)
			}
		})
	}
}

func TestAshbyFetch_RequestURL(t *testing.T) {
	var gotPath, gotUA string
	a := newFakeAshby(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUA = r.UserAgent()
		w.Write([]byte(`{"jobs":[]}`))
	})
	if _, err := a.Fetch(context.Background(), "vessl-ai"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if want := "/posting-api/job-board/vessl-ai"; gotPath != want {
		t.Errorf("request path = %q, want %q", gotPath, want)
	}
	if gotUA != userAgent {
		t.Errorf("User-Agent = %q, want %q", gotUA, userAgent)
	}
}

// ---------------------------------------------------------------------------
// Errors: same contract as Greenhouse, (nil, err) on any failure, and
// 404 / 429 carry the sentinel errors the poller checks with errors.Is.
// ---------------------------------------------------------------------------

func TestAshbyFetch_Errors(t *testing.T) {
	tests := []struct {
		name         string
		status       int
		body         string
		wantNotFound bool
		wantLimited  bool
	}{
		{name: "404 is not found", status: http.StatusNotFound, body: `Not Found`, wantNotFound: true},
		{name: "429 is rate limited", status: http.StatusTooManyRequests, wantLimited: true},
		{name: "500 is neither", status: http.StatusInternalServerError},
		{name: "broken json", status: http.StatusOK, body: `{"jobs": [`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newFakeAshby(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			})

			jobs, err := a.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatalf("expected an error, got nil (jobs=%v)", jobs)
			}
			if jobs != nil {
				t.Errorf("expected nil jobs on error, got %d", len(jobs))
			}
			if !strings.Contains(err.Error(), "ashby acme") {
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
func TestAshbyFetch_EmptyBoard(t *testing.T) {
	a := newFakeAshby(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"apiVersion":"1","jobs":[]}`))
	})
	jobs, err := a.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("empty board should not be an error, got: %v", err)
	}
	if jobs == nil || len(jobs) != 0 {
		t.Errorf("jobs = %v, want an empty, non-nil slice", jobs)
	}
}

func TestAshbyFetch_ContextTimeout(t *testing.T) {
	a := newFakeAshby(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := a.Fetch(ctx, "acme"); err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Fetch took %v; it should give up after ~50ms", elapsed)
	}
}

// ---------------------------------------------------------------------------
// Real data: Verda's board, downloaded 2026-11-27. Only check things that
// must hold for every job, since values change when it is re-downloaded.
// ---------------------------------------------------------------------------

func TestAshbyFetch_RealFixture(t *testing.T) {
	a := newFakeAshby(t, serveFile(t, "testdata/ashby_verda.json"))

	jobs, err := a.Fetch(context.Background(), "verda")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) == 0 {
		t.Fatal("got 0 jobs from the real fixture")
	}
	seen := map[string]bool{}
	for i, j := range jobs {
		if j.SourceJobID == "" || j.Title == "" || j.URL == "" || j.Location == "" {
			t.Errorf("job %d has an empty required field: %+v", i, j)
		}
		if !strings.HasPrefix(j.URL, "https://jobs.ashbyhq.com/verda/") {
			t.Errorf("job %d URL = %q", i, j.URL)
		}
		if strings.Contains(j.Description, "<p") {
			t.Errorf("job %d description still has HTML tags", i)
		}
		if seen[j.SourceJobID] {
			t.Errorf("job ID %s appears twice", j.SourceJobID)
		}
		seen[j.SourceJobID] = true
	}
}
