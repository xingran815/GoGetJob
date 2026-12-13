package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// Rules for `gogetjob company add`:
//   - an ATS whose slug has a fixed form (Workday: tenant/wdN/site) checks
//     it before anything is stored; a wrong slug is refused with a message
//     that names the form, and no company row is written;
//   - a well-formed slug is stored, and no request is sent to the board;
//   - an ATS with no slug rule takes any slug, as before;
//   - a JSON-LD board is the exception (#31, point 7): after it is stored,
//     its list is read once and one line says what the list holds. The
//     company stays stored whatever that line says.

// offlineClient is an HTTP client for tests that must not reach a real
// site: every request fails at once and is counted.
type offlineClient struct {
	requests atomic.Int64 // requests the code under test tried to send
}

// RoundTrip refuses the request.
func (offline *offlineClient) RoundTrip(*http.Request) (*http.Response, error) {
	offline.requests.Add(1)
	return nil, errors.New("offline test client: no request leaves the test")
}

// httpClient is the client to hand to initSources.
func (offline *offlineClient) httpClient() *http.Client {
	return &http.Client{Transport: offline}
}

func TestRunCompany_AddChecksTheSlugWithTheSource(t *testing.T) {
	tests := []struct {
		name       string
		ats, slug  string
		wantStored bool
	}{
		// --- Workday: three parts ---
		{"workday slug with three parts is stored", "workday", "acme/wd1/AcmeCareers", true},
		{"workday slug with two parts is refused", "workday", "acme/AcmeCareers", false},
		{"workday slug with one part is refused", "workday", "acme", false},
		{"workday slug with four parts is refused", "workday", "acme/wd1/AcmeCareers/jobs", false},
		{"workday slug with an empty part is refused", "workday", "acme//AcmeCareers", false},
		{"workday slug with a dot in a part is refused", "workday", "acme.example/wd1/AcmeCareers", false},
		{"workday slug with site and data center swapped is refused", "workday", "acme/AcmeCareers/wd1", false},
		{"workday slug whose middle part is not wdN is refused", "workday", "acme/foo/AcmeCareers", false},
		// --- ATS with no slug rule ---
		{"greenhouse takes any slug", "greenhouse", "acme/with/slashes", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()
			offline := &offlineClient{}

			err := runCompany(ctx, db, initSources(offline.httpClient(), 0, nil, source.JSONLDConfig{}), []string{"add", tt.ats, tt.slug, "Acme"})

			if requests := offline.requests.Load(); requests != 0 {
				t.Errorf("%d requests sent, want 0", requests)
			}
			companies, listErr := store.ListCompanies(ctx, db)
			if listErr != nil {
				t.Fatal(listErr)
			}
			if tt.wantStored {
				if err != nil || len(companies) != 1 {
					t.Fatalf("err = %v, %d companies stored, want nil and 1", err, len(companies))
				}
				return
			}
			if err == nil {
				t.Fatal("err = nil, want the slug refused")
			}
			if !strings.Contains(err.Error(), "tenant/wdN/site") {
				t.Errorf("err = %q, want it to name the form tenant/wdN/site", err)
			}
			if len(companies) != 0 {
				t.Errorf("%d companies stored after a refused slug, want 0", len(companies))
			}
		})
	}
}

// The jsonld slug is the board's https list URL; `company add` refuses
// anything else before it stores a company or sends a request. A stored
// board's list is asked for once; here that request fails, and the company
// stays stored.
func TestRunCompany_AddChecksTheJSONLDSlug(t *testing.T) {
	tests := []struct {
		name       string
		slug       string
		wantStored bool
	}{
		{"sitemap URL is stored", "https://jobs.example.com/sitemap.xml", true},
		{"URL with a filter is stored", "https://jobs.example.com/sitemap.xml#/job/", true},
		{"careers page URL is stored", "https://www.example.com/careers", true},
		{"http is refused", "http://jobs.example.com/sitemap.xml", false},
		{"another scheme is refused", "ftp://jobs.example.com/sitemap.xml", false},
		{"no scheme is refused", "jobs.example.com/sitemap.xml", false},
		{"no host is refused", "https:///sitemap.xml", false},
		{"user info is refused", "https://user:secret@jobs.example.com/sitemap.xml", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()
			offline := &offlineClient{}

			err := runCompany(ctx, db, initSources(offline.httpClient(), 0, nil, source.JSONLDConfig{}), []string{"add", "jsonld", tt.slug, "Example", "Compute"})

			companies, listErr := store.ListCompanies(ctx, db)
			if listErr != nil {
				t.Fatal(listErr)
			}
			requests := offline.requests.Load()
			if tt.wantStored {
				if err != nil || len(companies) != 1 {
					t.Fatalf("err = %v, %d companies stored, want nil and 1", err, len(companies))
				}
				if requests != 1 {
					t.Errorf("%d requests sent, want 1: the list", requests)
				}
				return
			}
			if err == nil {
				t.Fatal("err = nil, want the slug refused")
			}
			if requests != 0 {
				t.Errorf("%d requests sent for a refused slug, want 0", requests)
			}
			if !strings.Contains(err.Error(), "jsonld slug") {
				t.Errorf("err = %q, want it to name the jsonld slug", err)
			}
			if len(companies) != 0 {
				t.Errorf("%d companies stored after a refused slug, want 0", len(companies))
			}
		})
	}
}

// After a JSON-LD board is stored, `company add` prints one line about its
// list (describeList). A list without job URLs is the case to warn about:
// a poll cannot tell a wrong list page from a board without jobs.
func TestRunCompany_AddSaysWhatTheListOfAJSONLDBoardHolds(t *testing.T) {
	tests := []struct {
		name          string
		jobPaths      []string // paths in the sitemap
		listIsMissing bool     // the sitemap answers 404
		wantLine      string   // a part of the line; %s is the site's URL
		isWarning     bool
	}{
		// --- a list with job URLs: the count and the first URL ---
		{name: "two job URLs", jobPaths: []string{"/job/7", "/job/3"},
			wantLine: "job URLs in the list: 2 (first: %s/job/7)"},
		{name: "one job URL", jobPaths: []string{"/job/7"},
			wantLine: "job URLs in the list: 1 (first: %s/job/7)"},
		// --- nothing to poll: a warning that says what to do ---
		{name: "list without job URLs", jobPaths: nil,
			wantLine: "the list has 0 job URLs", isWarning: true},
		{name: "list that answers 404", listIsMissing: true,
			wantLine: "the list was not checked: jsonld %s/sitemap.xml: ", isWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			site := newSitemapSite(t, tt.listIsMissing, tt.jobPaths)
			slug := site.URL + "/sitemap.xml"
			sources := initSources(site.Client(), 0, nil, source.JSONLDConfig{})
			db := newTestDB(t)
			ctx := context.Background()

			// The company is stored in every case.
			if err := runCompany(ctx, db, sources, []string{"add", "jsonld", slug, "Example", "Compute"}); err != nil {
				t.Fatalf("company add: %v, want nil", err)
			}
			companies, err := store.ListCompanies(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			if len(companies) != 1 {
				t.Fatalf("%d companies stored, want 1", len(companies))
			}

			line := describeList(ctx, sources, "jsonld", slug)

			wantLine := tt.wantLine
			if strings.Contains(wantLine, "%s") {
				wantLine = fmt.Sprintf(wantLine, site.URL)
			}
			if !strings.Contains(line, wantLine) {
				t.Errorf("line = %q, want it to contain %q", line, wantLine)
			}
			if isWarning := strings.HasPrefix(line, "warning: "); isWarning != tt.isWarning {
				t.Errorf("line = %q, starts with \"warning: \" = %t, want %t", line, isWarning, tt.isWarning)
			}
			if strings.Contains(line, "\n") {
				t.Errorf("line = %q, want one line", line)
			}
		})
	}
}

// An ATS whose client cannot list job URLs gets no line and no request.
func TestDescribeList_OtherATSsGetNoLine(t *testing.T) {
	offline := &offlineClient{}
	sources := initSources(offline.httpClient(), 0, nil, source.JSONLDConfig{})

	for _, ats := range []string{"greenhouse", "lever", "ashby", "personio", "smartrecruiters", "workday", "no-such-ats"} {
		if line := describeList(context.Background(), sources, ats, "example-co"); line != "" { // made up
			t.Errorf("%s: line = %q, want none", ats, line)
		}
	}
	if requests := offline.requests.Load(); requests != 0 {
		t.Errorf("%d requests sent, want 0", requests)
	}
}

// newSitemapSite starts a fake career site (https, on this machine) whose
// /sitemap.xml lists jobPaths as full URLs, or answers 404 when
// listIsMissing. Every other path answers 404. The test stops it.
func newSitemapSite(t *testing.T, listIsMissing bool, jobPaths []string) *httptest.Server {
	t.Helper()
	var site *httptest.Server
	site = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sitemap.xml" || listIsMissing {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintln(w, `<?xml version="1.0" encoding="UTF-8"?>`)
		fmt.Fprintln(w, `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
		for _, jobPath := range jobPaths {
			fmt.Fprintf(w, "  <url><loc>%s%s</loc></url>\n", site.URL, jobPath)
		}
		fmt.Fprintln(w, `</urlset>`)
	}))
	t.Cleanup(site.Close)
	return site
}
