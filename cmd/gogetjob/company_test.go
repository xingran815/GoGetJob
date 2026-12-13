package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gogetjob/internal/poller"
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

			err := runCompany(ctx, db, initSources(offline.httpClient(), 0, nil, source.JSONLDConfig{}), []string{"add", tt.ats, tt.slug, "Acme"}, io.Discard)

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

			err := runCompany(ctx, db, initSources(offline.httpClient(), 0, nil, source.JSONLDConfig{}), []string{"add", "jsonld", tt.slug, "Example", "Compute"}, io.Discard)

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
// list (describeList), right under the "added company" line. A list without
// job pages is the case to warn about: a poll cannot tell a wrong list page
// from a board without jobs. Every warning names the company's id and says
// how to correct the slug.
func TestRunCompany_AddSaysWhatTheListOfAJSONLDBoardHolds(t *testing.T) {
	tests := []struct {
		name          string
		listedPaths   []string // paths in the sitemap
		listIsMissing bool     // the sitemap answers 404
		wantLine      string   // a part of the line; %s is the site's URL
		isWarning     bool
	}{
		// --- a list with job URLs: the count and the first URL ---
		{name: "two job URLs", listedPaths: []string{"/job/7", "/job/3"},
			wantLine: "job URLs in the list: 2 (first: %s/job/7)"},
		{name: "one job URL", listedPaths: []string{"/job/7"},
			wantLine: "job URLs in the list: 1 (first: %s/job/7)"},
		// --- nothing to poll: a warning that says what to do ---
		{name: "list without job URLs", listedPaths: nil,
			wantLine: "the list has 0 job URLs", isWarning: true},
		{name: "list that names only its own page", listedPaths: []string{"/sitemap.xml"},
			wantLine: "the list names only its own page", isWarning: true},
		{name: "list that answers 404", listIsMissing: true,
			wantLine: "the list cannot be read: jsonld %s/sitemap.xml: ", isWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			site := newSitemapSite(t, tt.listIsMissing, tt.listedPaths)
			slug := site.URL + "/sitemap.xml"
			sources := initSources(site.Client(), 0, nil, source.JSONLDConfig{})
			db := newTestDB(t)
			ctx := context.Background()
			var printed bytes.Buffer

			// The company is stored in every case.
			if err := runCompany(ctx, db, sources, []string{"add", "jsonld", slug, "Example", "Compute"}, &printed); err != nil {
				t.Fatalf("company add: %v, want nil", err)
			}
			companies, err := store.ListCompanies(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			if len(companies) != 1 {
				t.Fatalf("%d companies stored, want 1", len(companies))
			}

			lines := strings.Split(strings.TrimSuffix(printed.String(), "\n"), "\n")
			if len(lines) != 2 || !strings.HasPrefix(lines[0], "added company ") {
				t.Fatalf("printed %q, want the \"added company\" line and one line about the list", printed.String())
			}
			line := lines[1]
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
			wantHowToCorrect := fmt.Sprintf("change ats_slug of company %d in the database", companies[0].ID)
			if hasHowToCorrect := strings.Contains(line, wantHowToCorrect); hasHowToCorrect != tt.isWarning {
				t.Errorf("line = %q, contains %q = %t, want %t", line, wantHowToCorrect, hasHowToCorrect, tt.isWarning)
			}
		})
	}
}

// A slug with a "#filter" and a trailing slash still count as the list's
// own page.
func TestNamesOnlyItsOwnPage(t *testing.T) {
	tests := []struct {
		name    string
		slug    string
		jobURLs []string
		want    bool
	}{
		{"the home page lists itself", "https://www.example.com/", []string{"https://www.example.com/"}, true},
		{"the same page without the last slash", "https://www.example.com/careers/", []string{"https://www.example.com/careers"}, true},
		{"the slug's filter is not part of the page", "https://www.example.com/careers#/careers", []string{"https://www.example.com/careers"}, true},
		{"a job page", "https://www.example.com/careers", []string{"https://www.example.com/careers/job/1"}, false},
		{"its own page and a job page", "https://www.example.com/careers", []string{"https://www.example.com/careers", "https://www.example.com/careers/job/1"}, false},
	}
	for _, tt := range tests {
		if got := namesOnlyItsOwnPage(tt.slug, tt.jobURLs); got != tt.want {
			t.Errorf("%s: namesOnlyItsOwnPage(%q, %q) = %t, want %t", tt.name, tt.slug, tt.jobURLs, got, tt.want)
		}
	}
}

// The list check is as polite as a poll: two requests to one site (a
// sitemap index, then its child sitemap) are a poll's request delay apart.
// This test waits that delay once (1 s).
func TestRunCompany_AddSpacesTheRequestsOfTheListCheck(t *testing.T) {
	var mu sync.Mutex
	var requestTimes []time.Time
	var site *httptest.Server
	site = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestTimes = append(requestTimes, time.Now())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		switch r.URL.Path {
		case "/sitemap.xml":
			fmt.Fprintf(w, `<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><sitemap><loc>%s/jobs.xml</loc></sitemap></sitemapindex>`, site.URL)
		case "/jobs.xml":
			fmt.Fprintf(w, `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>%s/job/7</loc></url></urlset>`, site.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.Close)
	sources := initSources(site.Client(), 0, nil, source.JSONLDConfig{})
	var printed bytes.Buffer

	if err := runCompany(context.Background(), newTestDB(t), sources, []string{"add", "jsonld", site.URL + "/sitemap.xml", "Example"}, &printed); err != nil {
		t.Fatalf("company add: %v, want nil", err)
	}

	if !strings.Contains(printed.String(), "job URLs in the list: 1 ") {
		t.Errorf("printed %q, want 1 job URL in the list", printed.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requestTimes) != 2 {
		t.Fatalf("%d requests, want 2: the sitemap index and its child sitemap", len(requestTimes))
	}
	if gap := requestTimes[1].Sub(requestTimes[0]); gap < poller.DefaultRequestDelay {
		t.Errorf("the two requests are %v apart, want at least %v", gap, poller.DefaultRequestDelay)
	}
}

// deadlineRecorder is a fake ATS client that can list job URLs. It sends
// no request: it only records how long the caller lets the list read take.
type deadlineRecorder struct {
	timeAllowed time.Duration // 0 = the ctx had no deadline
}

func (*deadlineRecorder) Name() string { return "jsonld" }

func (*deadlineRecorder) Fetch(context.Context, string) ([]source.Job, error) { return nil, nil }

func (recorder *deadlineRecorder) ListJobURLs(ctx context.Context, _ string) ([]string, error) {
	if deadline, ok := ctx.Deadline(); ok {
		recorder.timeAllowed = time.Until(deadline)
	}
	return []string{"https://jobs.example.com/job/1"}, nil // made up
}

// A list that never answers must not hold `company add` for ever: the
// list read gets listCheckTimeout (1 minute) and no more.
func TestDescribeList_GivesTheListReadOneMinute(t *testing.T) {
	recorder := &deadlineRecorder{}
	sources := map[string]source.Source{"jsonld": recorder}

	describeList(context.Background(), sources, "jsonld", "https://jobs.example.com/sitemap.xml", 1) // made up

	if recorder.timeAllowed <= listCheckTimeout-5*time.Second || recorder.timeAllowed > listCheckTimeout {
		t.Errorf("the list read was allowed %v, want about %v", recorder.timeAllowed, listCheckTimeout)
	}
}

// An ATS whose client cannot list job URLs gets no line and no request.
func TestDescribeList_OtherATSsGetNoLine(t *testing.T) {
	offline := &offlineClient{}
	sources := initSources(offline.httpClient(), 0, nil, source.JSONLDConfig{})

	for _, ats := range []string{"greenhouse", "lever", "ashby", "personio", "smartrecruiters", "workday", "no-such-ats"} {
		if line := describeList(context.Background(), sources, ats, "example-co", 1); line != "" { // made up
			t.Errorf("%s: line = %q, want none", ats, line)
		}
	}
	if requests := offline.requests.Load(); requests != 0 {
		t.Errorf("%d requests sent, want 0", requests)
	}
}

// newSitemapSite starts a fake career site (https, on this machine) whose
// /sitemap.xml lists listedPaths as full URLs, or answers 404 when
// listIsMissing. Every other path answers 404. The test stops it.
func newSitemapSite(t *testing.T, listIsMissing bool, listedPaths []string) *httptest.Server {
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
		for _, jobPath := range listedPaths {
			fmt.Fprintf(w, "  <url><loc>%s%s</loc></url>\n", site.URL, jobPath)
		}
		fmt.Fprintln(w, `</urlset>`)
	}))
	t.Cleanup(site.Close)
	return site
}
