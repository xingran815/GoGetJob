package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests are written from the issue (#23) and its contract, not from
// the code. Every fake site is an httptest TLS server: the client must work
// with the *http.Client it is given, and the slug is server.URL + path.

// The client must be a Source, a SlowSource and a SlugChecker.
var (
	_ Source      = (*JSONLD)(nil)
	_ SlowSource  = (*JSONLD)(nil)
	_ SlugChecker = (*JSONLD)(nil)
)

// jlFixtureHost is the made-up host in the testdata files; tests replace it
// with the test server's URL, so every listed URL is on the board's host.
const jlFixtureHost = "https://jobs.example.com"

// jlStart is the fake clock's start: a fixed time, so ages are exact.
var jlStart = time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)

// ---------------------------------------------------------------------------
// Fake site
// ---------------------------------------------------------------------------

// jlSite is one fake career site: routes by request URI (path + query) and
// a log of every request it saw, in order. An unknown URI answers 404.
type jlSite struct {
	server *httptest.Server

	mu          sync.Mutex
	routes      map[string]http.HandlerFunc
	requests    []string    // request URIs, in order
	times       []time.Time // when each request arrived
	inFlight    int
	maxInFlight int // most requests served at the same time
}

func newJLSite(t *testing.T) *jlSite {
	t.Helper()
	s := &jlSite{routes: map[string]http.HandlerFunc{}}
	s.server = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.server.Close)
	return s
}

func (s *jlSite) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.URL.RequestURI())
	s.times = append(s.times, time.Now())
	s.inFlight++
	s.maxInFlight = max(s.maxInFlight, s.inFlight)
	h := s.routes[r.URL.RequestURI()]
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.mu.Unlock()
	}()
	if h == nil {
		http.NotFound(w, r)
		return
	}
	h(w, r)
}

// handle sets (or replaces) what the site answers for one request URI.
func (s *jlSite) handle(requestURI string, h http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[requestURI] = h
}

// url is the full https URL of a path on this site.
func (s *jlSite) url(path string) string { return s.server.URL + path }

// seen returns the request URIs so far, in order.
func (s *jlSite) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// hits is how many requests the site got.
func (s *jlSite) hits() int { return len(s.seen()) }

// forget clears the request log, so the next fetch's requests stand alone.
func (s *jlSite) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests, s.times = nil, nil
}

// serveBoard answers the list URI with an urlset of the given paths, and
// each path with a job page whose title is "Job <path>".
func (s *jlSite) serveBoard(listPath string, pagePaths ...string) {
	urls := make([]string, len(pagePaths))
	for i, p := range pagePaths {
		urls[i] = s.url(p)
		s.handle(p, jlHTML(jlJobPage(jlPosting("Job "+p))))
	}
	s.handle(listPath, jlXML(jlURLSet(urls...)))
}

// jlClock is a clock the test moves by hand.
type jlClock struct{ t time.Time }

func (c *jlClock) now() time.Time { return c.t }

// newJL builds a client for the site: the site's TLS client, no pause
// between pages, and the given clock.
func newJL(s *jlSite, maxBodyBytes int64, cfg JSONLDConfig, clock *jlClock) *JSONLD {
	j := NewJSONLD(s.server.Client(), maxBodyBytes, cfg)
	j.pageDelay = 0
	j.now = clock.now
	return j
}

// ---------------------------------------------------------------------------
// Response bodies
// ---------------------------------------------------------------------------

func jlHTML(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(body))
	}
}

func jlXML(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(body))
	}
}

func jlStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		w.Write([]byte("<html><body>status page</body></html>"))
	}
}

func jlRedirect(to string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to, http.StatusFound)
	}
}

// jlFixture reads a testdata file and puts the site's URL in place of the
// made-up host.
func jlFixture(t *testing.T, name string, s *jlSite) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return strings.ReplaceAll(string(data), jlFixtureHost, s.server.URL)
}

// jlURLSet is a sitemap <urlset> with one <loc> per URL.
func jlURLSet(urls ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	for _, u := range urls {
		fmt.Fprintf(&b, "  <url><loc>%s</loc></url>\n", u)
	}
	b.WriteString("</urlset>\n")
	return b.String()
}

// jlSitemapIndex is a <sitemapindex> with one <loc> per child URL.
func jlSitemapIndex(urls ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	for _, u := range urls {
		fmt.Fprintf(&b, "  <sitemap><loc>%s</loc></sitemap>\n", u)
	}
	b.WriteString("</sitemapindex>\n")
	return b.String()
}

// jlJobPage is an HTML page with one JSON-LD block per argument.
func jlJobPage(blocks ...string) string {
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html><head><title>Example Compute</title>\n")
	for _, block := range blocks {
		b.WriteString(`<script type="application/ld+json">` + block + "</script>\n")
	}
	b.WriteString("</head><body><p>Job page</p></body></html>\n")
	return b.String()
}

// jlPosting is a small JobPosting block with a title and one place.
func jlPosting(title string) string {
	return jlJSON(map[string]any{
		"@context": "https://schema.org",
		"@type":    "JobPosting",
		"title":    title,
		"jobLocation": map[string]any{
			"@type":   "Place",
			"address": map[string]any{"addressLocality": "Leipzig", "addressCountry": "DE"},
		},
	})
}

// jlJSON marshals v; test data only, so a failure is a bug in the test.
func jlJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// jlItemListPage is a careers page whose ItemList holds the given items.
func jlItemListPage(itemList map[string]any) string {
	itemList["@context"] = "https://schema.org"
	itemList["@type"] = "ItemList"
	return jlJobPage(jlJSON(itemList))
}

// ---------------------------------------------------------------------------
// Assertions
// ---------------------------------------------------------------------------

// jlMustFail checks the Source rule "any failure returns (nil, err)" and the
// error wording rules: starts with "jsonld", lowercase, no trailing period.
func jlMustFail(t *testing.T, jobs []Job, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("Fetch succeeded with %d jobs, want an error", len(jobs))
	}
	if jobs != nil {
		t.Errorf("Fetch returned %d jobs with the error, want nil (never a half board)", len(jobs))
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "jsonld") {
		t.Errorf("error %q does not start with %q", msg, "jsonld")
	}
	if strings.HasSuffix(msg, ".") {
		t.Errorf("error %q ends with a period", msg)
	}
}

// jlOK fails the test when Fetch returns an error, else gives the jobs:
// jobs := jlOK(t)(j.Fetch(ctx, slug)).
func jlOK(t *testing.T) func([]Job, error) []Job {
	t.Helper()
	return func(jobs []Job, err error) []Job {
		t.Helper()
		if err != nil {
			t.Fatalf("Fetch returned error: %v", err)
		}
		return jobs
	}
}

func jlIDs(jobs []Job) []string {
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.SourceJobID
	}
	return ids
}

func jlTitles(jobs []Job) []string {
	titles := make([]string, len(jobs))
	for i, j := range jobs {
		titles[i] = j.Title
	}
	return titles
}

func jlWantRequests(t *testing.T, s *jlSite, want ...string) {
	t.Helper()
	if got := s.seen(); !slices.Equal(got, want) {
		t.Errorf("requests =\n  %q\nwant\n  %q", got, want)
	}
}

// jlCacheFiles lists the files in the cache folder.
func jlCacheFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read cache dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// ---------------------------------------------------------------------------
// Name, timeout, defaults, slug
// ---------------------------------------------------------------------------

func TestJSONLDName(t *testing.T) {
	// Must match companies.ats in the database and the key in initSources.
	if got := NewJSONLD(nil, 0, JSONLDConfig{}).Name(); got != "jsonld" {
		t.Errorf("Name() = %q, want %q", got, "jsonld")
	}
}

func TestJSONLDFetchTimeout(t *testing.T) {
	// A board of 50 pages with a 1 s pause needs more than the poll's
	// normal fetch timeout, so the client names its own deadline.
	if got := NewJSONLD(nil, 0, JSONLDConfig{}).FetchTimeout(); got != 5*time.Minute {
		t.Errorf("FetchTimeout() = %v, want 5m", got)
	}
}

func TestJSONLDDefaults(t *testing.T) {
	if DefaultJSONLDRefreshAfter != 24*time.Hour {
		t.Errorf("DefaultJSONLDRefreshAfter = %v, want 24h", DefaultJSONLDRefreshAfter)
	}
	if DefaultJSONLDPagesPerFetch != 50 {
		t.Errorf("DefaultJSONLDPagesPerFetch = %d, want 50", DefaultJSONLDPagesPerFetch)
	}
	if DefaultJSONLDPageDelay != time.Second {
		t.Errorf("DefaultJSONLDPageDelay = %v, want 1s", DefaultJSONLDPageDelay)
	}
}

func TestJSONLDCheckSlug(t *testing.T) {
	s := newJLSite(t)
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	ok := []string{
		"https://jobs.example.com/sitemap.xml",
		"https://jobs.example.com/sitemap.xml#/job/", // with a filter
		"https://jobs.example.com/careers",
		"https://jobs.example.com:8443/sitemap.xml",
	}
	for _, slug := range ok {
		if err := j.CheckSlug(slug); err != nil {
			t.Errorf("CheckSlug(%q) = %v, want nil", slug, err)
		}
	}

	bad := map[string]string{
		"empty":       "",
		"no scheme":   "jobs.example.com/sitemap.xml",
		"no host":     "https:///sitemap.xml",
		"bare scheme": "https://",
		"http":        "http://jobs.example.com/sitemap.xml",
		"ftp":         "ftp://jobs.example.com/sitemap.xml",
		"user info":   "https://user:secret@jobs.example.com/sitemap.xml",
		"not a URL":   "not a url",
		"bad escape":  "https://jobs.example.com/%zz",
	}
	for name, slug := range bad {
		if err := j.CheckSlug(slug); err == nil {
			t.Errorf("%s: CheckSlug(%q) = nil, want an error", name, slug)
		}
	}

	// CheckSlug looks at the text only.
	if n := s.hits(); n != 0 {
		t.Errorf("CheckSlug sent %d requests, want 0", n)
	}
}

func TestJSONLDFetch_NoCacheDirFails(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/sitemap.xml", "/jobs/a")
	j := newJL(s, 0, JSONLDConfig{}, &jlClock{jlStart})

	jobs, err := j.Fetch(context.Background(), s.url("/sitemap.xml"))
	jlMustFail(t, jobs, err)
	if !strings.Contains(err.Error(), "cache") {
		t.Errorf("error %q should say the cache folder is missing", err)
	}
}

func TestJSONLDFetch_HTTPSlugFails(t *testing.T) {
	s := newJLSite(t)
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs, err := j.Fetch(context.Background(), "http://jobs.example.com/sitemap.xml")
	jlMustFail(t, jobs, err)
}

// ---------------------------------------------------------------------------
// The list (step 1)
// ---------------------------------------------------------------------------

func TestJSONLDFetch_URLSet(t *testing.T) {
	for _, fixture := range []string{"jsonld_sitemap.xml", "jsonld_sitemap_bom.xml"} {
		t.Run(fixture, func(t *testing.T) {
			s := newJLSite(t)
			s.handle("/sitemap.xml", jlXML(jlFixture(t, fixture, s)))
			for _, p := range []string{"/job/gpu-cluster-engineer-leipzig", "/job/hpc-network-engineer-utrecht", "/job/ml-platform-engineer-lyon"} {
				s.handle(p, jlHTML(jlJobPage(jlPosting("Job "+p))))
			}
			// /about has no JobPosting block: without a filter it is a job
			// page URL, read once and left out of the board.
			s.handle("/about", jlHTML(jlJobPage(`{"@context":"https://schema.org","@type":"Organization","name":"Example Compute"}`)))
			j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

			jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/sitemap.xml")))

			want := []string{
				s.url("/job/gpu-cluster-engineer-leipzig"),
				s.url("/job/hpc-network-engineer-utrecht"),
				s.url("/job/ml-platform-engineer-lyon"),
			}
			if got := jlIDs(jobs); !slices.Equal(got, want) {
				t.Errorf("SourceJobIDs = %q, want %q", got, want)
			}
			for _, job := range jobs {
				if job.URL != job.SourceJobID {
					t.Errorf("URL = %q, want the listed URL %q", job.URL, job.SourceJobID)
				}
			}
			// The list, then every page in list order, one request each.
			jlWantRequests(t, s, "/sitemap.xml",
				"/job/gpu-cluster-engineer-leipzig", "/about",
				"/job/hpc-network-engineer-utrecht", "/job/ml-platform-engineer-lyon")
		})
	}
}

func TestJSONLDFetch_SitemapIndex(t *testing.T) {
	s := newJLSite(t)
	s.handle("/sitemap.xml", jlXML(jlFixture(t, "jsonld_sitemap_index.xml", s)))
	s.handle("/sitemap-jobs-1.xml", jlXML(jlFixture(t, "jsonld_sitemap_child1.xml", s)))
	s.handle("/sitemap-jobs-2.xml", jlXML(jlFixture(t, "jsonld_sitemap_child2.xml", s)))
	for _, p := range []string{"/jobs/101?lang=en-us", "/jobs/102?lang=en-us", "/jobs/103?lang=en-us"} {
		s.handle(p, jlHTML(jlJobPage(jlPosting("Job "+p))))
	}
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/sitemap.xml")))

	// The query is part of the job URL (site C needs ?lang=en-us).
	want := []string{
		s.url("/jobs/101?lang=en-us"),
		s.url("/jobs/102?lang=en-us"),
		s.url("/jobs/103?lang=en-us"),
	}
	if got := jlIDs(jobs); !slices.Equal(got, want) {
		t.Errorf("SourceJobIDs = %q, want %q", got, want)
	}
	// Index, children in index order, then pages.
	jlWantRequests(t, s, "/sitemap.xml", "/sitemap-jobs-1.xml", "/sitemap-jobs-2.xml",
		"/jobs/101?lang=en-us", "/jobs/102?lang=en-us", "/jobs/103?lang=en-us")
}

func TestJSONLDFetch_SitemapIndexWith20ChildrenIsAllowed(t *testing.T) {
	s := newJLSite(t)
	var children []string
	for i := range 20 {
		p := fmt.Sprintf("/sitemap-%d.xml", i)
		children = append(children, s.url(p))
		s.handle(p, jlXML(jlURLSet()))
	}
	s.handle("/sitemap.xml", jlXML(jlSitemapIndex(children...)))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs, err := j.Fetch(context.Background(), s.url("/sitemap.xml"))
	if err != nil {
		t.Fatalf("20 children is the limit, not above it: %v", err)
	}
	if len(jobs) != 0 {
		t.Errorf("got %d jobs from empty children, want 0", len(jobs))
	}
	if n := s.hits(); n != 21 {
		t.Errorf("requests = %d, want 21 (index + 20 children)", n)
	}
}

func TestJSONLDFetch_ItemListShapes(t *testing.T) {
	// The same four items (relative URL, absolute path, full URL with a
	// #fragment, a repeat) in each place a JSON-LD block can hold an ItemList.
	fixtures := []string{
		"jsonld_careers.html",            // top level, with numberOfItems
		"jsonld_careers_graph.html",      // inside @graph
		"jsonld_careers_mainentity.html", // mainEntity of a CollectionPage
		"jsonld_careers_array.html",      // in a top-level array
	}
	for _, fixture := range fixtures {
		t.Run(fixture, func(t *testing.T) {
			s := newJLSite(t)
			s.handle("/careers", jlHTML(jlFixture(t, fixture, s)))
			for _, p := range []string{"/jobs/gpu-engineer", "/jobs/network-engineer", "/jobs/storage-engineer"} {
				s.handle(p, jlHTML(jlJobPage(jlPosting("Job "+p))))
			}
			j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

			jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/careers")))

			// "jobs/gpu-engineer" is resolved against /careers; "#apply" is
			// cut off; the repeat is dropped.
			want := []string{
				s.url("/jobs/gpu-engineer"),
				s.url("/jobs/network-engineer"),
				s.url("/jobs/storage-engineer"),
			}
			if got := jlIDs(jobs); !slices.Equal(got, want) {
				t.Errorf("SourceJobIDs = %q, want %q", got, want)
			}
			// The plain <a href> link is not a job URL.
			jlWantRequests(t, s, "/careers",
				"/jobs/gpu-engineer", "/jobs/network-engineer", "/jobs/storage-engineer")
		})
	}
}

func TestJSONLDFetch_Filter(t *testing.T) {
	newSite := func(t *testing.T) *jlSite {
		s := newJLSite(t)
		s.handle("/sitemap.xml", jlXML(jlFixture(t, "jsonld_sitemap.xml", s)))
		for _, p := range []string{"/job/gpu-cluster-engineer-leipzig", "/job/hpc-network-engineer-utrecht", "/job/ml-platform-engineer-lyon", "/about"} {
			s.handle(p, jlHTML(jlJobPage(jlPosting("Job "+p))))
		}
		return s
	}

	t.Run("only matching URLs are job pages", func(t *testing.T) {
		s := newSite(t)
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

		jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/sitemap.xml#/job/")))
		if len(jobs) != 3 {
			t.Errorf("got %d jobs, want 3: %q", len(jobs), jlIDs(jobs))
		}
		jlWantRequests(t, s, "/sitemap.xml",
			"/job/gpu-cluster-engineer-leipzig", "/job/hpc-network-engineer-utrecht", "/job/ml-platform-engineer-lyon")
	})

	t.Run("case-sensitive: no match is an error (R2)", func(t *testing.T) {
		// A filter that matches none of the 4 listed URLs is a typo or a
		// changed site, not an empty board: an empty board would delist all.
		s := newSite(t)
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

		jobs, err := j.Fetch(context.Background(), s.url("/sitemap.xml#/JOB/"))
		jlMustFail(t, jobs, err)
		if !strings.Contains(err.Error(), "filter matches 0 of 4 urls") {
			t.Errorf("err = %q, want it to contain %q", err, "filter matches 0 of 4 urls")
		}
		jlWantRequests(t, s, "/sitemap.xml")
	})

	t.Run("filter on a list with no URL at all is an empty board", func(t *testing.T) {
		// R2 needs at least one URL; with none, R3 applies (new board: empty).
		s := newJLSite(t)
		s.handle("/sitemap.xml", jlXML(jlURLSet()))
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

		jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/sitemap.xml#/job/")))
		if len(jobs) != 0 {
			t.Errorf("got %d jobs, want 0", len(jobs))
		}
	})

	t.Run("unparseable URL the filter drops is fine (S7)", func(t *testing.T) {
		// The filter looks at the raw text first: a broken URL that is not a
		// job page does not fail the board.
		s := newJLSite(t)
		s.handle("/jobs/1", jlHTML(jlJobPage(jlPosting("One"))))
		s.handle("/sitemap.xml", jlXML(jlURLSet(s.url("/jobs/1"), s.url("/blog/%zz"))))
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

		jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/sitemap.xml#/jobs/")))
		if want := []string{s.url("/jobs/1")}; !slices.Equal(jlIDs(jobs), want) {
			t.Errorf("SourceJobIDs = %q, want %q", jlIDs(jobs), want)
		}
	})

	t.Run("matched against the full URL, query included", func(t *testing.T) {
		s := newJLSite(t)
		s.serveBoard("/sitemap.xml", "/jobs/1?lang=en-us", "/jobs/1?lang=fr-fr")
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

		jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/sitemap.xml#lang=en-us")))
		if want := []string{s.url("/jobs/1?lang=en-us")}; !slices.Equal(jlIDs(jobs), want) {
			t.Errorf("SourceJobIDs = %q, want %q", jlIDs(jobs), want)
		}
	})

	t.Run("URLs the filter drops may be on another host", func(t *testing.T) {
		// The host rule applies after the filter: a sitemap that also lists
		// the company's main site is fine.
		s := newJLSite(t)
		s.handle("/jobs/1", jlHTML(jlJobPage(jlPosting("One"))))
		s.handle("/sitemap.xml", jlXML(jlURLSet(s.url("/jobs/1"), "https://www.example.org/about")))
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

		jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/sitemap.xml#/jobs/")))
		if len(jobs) != 1 {
			t.Errorf("got %d jobs, want 1", len(jobs))
		}
	})
}

func TestJSONLDFetch_EmptyBoard(t *testing.T) {
	cases := map[string]string{
		"empty urlset":   jlURLSet(),
		"empty ItemList": jlItemListPage(map[string]any{"numberOfItems": 0, "itemListElement": []any{}}),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s := newJLSite(t)
			if strings.HasPrefix(body, "<?xml") {
				s.handle("/list", jlXML(body))
			} else {
				s.handle("/list", jlHTML(body))
			}
			j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

			jobs, err := j.Fetch(context.Background(), s.url("/list"))
			if err != nil {
				t.Fatalf("an empty board is (empty, nil), got error: %v", err)
			}
			if len(jobs) != 0 {
				t.Errorf("got %d jobs, want 0", len(jobs))
			}
			jlWantRequests(t, s, "/list")
		})
	}
}

// TestJSONLDFetch_ListErrors: every broken list fails the fetch, never an
// empty board (an empty board would delist every job), and no job page is
// requested.
func TestJSONLDFetch_ListErrors(t *testing.T) {
	many := func(s *jlSite, n int) string {
		urls := make([]string, n)
		for i := range urls {
			urls[i] = s.url(fmt.Sprintf("/jobs/%d", i))
		}
		return jlURLSet(urls...)
	}

	// withUserInfo puts "user:pw@" in front of the host of a site URL.
	withUserInfo := func(u string) string { return strings.Replace(u, "https://", "https://user:pw@", 1) }
	// validItemList is a careers page block with one job URL.
	validItemList := jlJSON(map[string]any{
		"@context": "https://schema.org", "@type": "ItemList", "numberOfItems": 1,
		"itemListElement": []any{map[string]any{"@type": "ListItem", "position": 1, "url": "/jobs/1"}},
	})

	cases := []struct {
		name         string
		maxBodyBytes int64
		filter       string // "" or "#..." after the list URL
		setup        func(s, other *jlSite)
		wantIs       error // nil: any error
		wantIsNot    []error
		wantContains string // "" or a part of the error text, any case
	}{
		{name: "404", setup: func(s, _ *jlSite) { s.handle("/list", jlStatus(404)) }, wantIs: ErrNotFound},
		{name: "429", setup: func(s, _ *jlSite) { s.handle("/list", jlStatus(429)) }, wantIs: ErrRateLimited},
		{name: "500 is neither not found nor rate limited", wantIsNot: []error{ErrNotFound, ErrRateLimited},
			setup: func(s, _ *jlSite) { s.handle("/list", jlStatus(500)) }},
		{name: "cut-off urlset", setup: func(s, _ *jlSite) {
			// The XML decoder fails on a cut document; never an empty board.
			full := jlURLSet(s.url("/jobs/1"), s.url("/jobs/2"))
			s.handle("/list", jlXML(full[:strings.Index(full, "/jobs/2")]))
		}},
		{name: "urlset cut before its first url", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(`<?xml version="1.0" encoding="UTF-8"?>`+"\n"+`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+"\n"))
		}},
		{name: "malformed urlset", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(`<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
				`<url><loc>`+s.url("/jobs/1")+`</loc></url></urlsett>`))
		}},
		{name: "list body shorter than its Content-Length", setup: func(s, _ *jlSite) {
			// A complete urlset, but the server promised more bytes.
			body := jlURLSet(s.url("/jobs/1"))
			s.handle("/list", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				w.Header().Set("Content-Length", fmt.Sprint(len(body)+100))
				w.Write([]byte(body))
			})
		}},
		{name: "sitemap in another encoding (S9)", wantContains: "iso-8859-1", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(strings.Replace(jlURLSet(s.url("/jobs/1")), "UTF-8", "ISO-8859-1", 1)))
		}},
		{name: "careers page with one broken JSON-LD block", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlJobPage(validItemList, `{"@context":"https://schema.org","@type":"Organization",`)))
		}},
		{name: "careers page without </html> (R4)", setup: func(s, _ *jlSite) {
			page := jlJobPage(validItemList)
			s.handle("/list", jlHTML(page[:strings.LastIndex(page, "</html>")]))
		}},
		{name: "careers page with </html> more than 1024 bytes before the end (R4)", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlJobPage(validItemList)+"<!-- "+strings.Repeat("x", 1100)+" -->"))
		}},
		{name: "ItemList without itemListElement", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{"name": "Open roles"})))
		}},
		{name: "numberOfItems smaller than the items", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"numberOfItems": 1,
				"itemListElement": []any{
					map[string]any{"@type": "ListItem", "position": 1, "url": "/jobs/1"},
					map[string]any{"@type": "ListItem", "position": 2, "url": "/jobs/2"},
				},
			})))
		}},
		{name: "numberOfItems not a number", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"numberOfItems": "many",
				"itemListElement": []any{
					map[string]any{"@type": "ListItem", "position": 1, "url": "/jobs/1"},
				},
			})))
		}},
		{name: "sitemap without loc in an index (S11)", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(`<?xml version="1.0" encoding="UTF-8"?>`+
				`<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
				`<sitemap><loc>`+s.url("/child.xml")+`</loc></sitemap>`+
				`<sitemap><lastmod>2026-11-30</lastmod></sitemap></sitemapindex>`))
			s.handle("/child.xml", jlXML(jlURLSet(s.url("/jobs/1"))))
		}},
		{name: "job URL with user info (S4)", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(jlURLSet(s.url("/jobs/1"), withUserInfo(s.url("/jobs/2")))))
		}},
		{name: "ItemList URL with user info (S4)", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"itemListElement": []any{map[string]any{"@type": "ListItem", "position": 1, "url": withUserInfo(s.url("/jobs/1"))}},
			})))
		}},
		{name: "child sitemap URL with user info (S4)", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(jlSitemapIndex(withUserInfo(s.url("/child.xml")))))
			s.handle("/child.xml", jlXML(jlURLSet(s.url("/jobs/1"))))
		}},
		{name: "unparseable URL that passes the filter (S7)", filter: "#/jobs/", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(jlURLSet(s.url("/jobs/1"), s.url("/jobs/%zz"))))
		}},
		{name: "unparseable URL without a filter (S7)", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(jlURLSet(s.url("/jobs/1"), s.url("/blog/%zz"))))
		}},
		{name: "plain text", setup: func(s, _ *jlSite) {
			s.handle("/list", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hello, no jobs here")) })
		}},
		{name: "JSON", setup: func(s, _ *jlSite) {
			s.handle("/list", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"jobs":[]}`)) })
		}},
		{name: "RSS feed", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(`<?xml version="1.0"?><rss version="2.0"><channel><title>Jobs</title></channel></rss>`))
		}},
		{name: "HTML without JSON-LD", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(`<!doctype html><html><body><a href="/jobs/1">Job</a></body></html>`))
		}},
		{name: "HTML without ItemList", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlJobPage(`{"@context":"https://schema.org","@type":"Organization","name":"Example Compute"}`)))
		}},
		{name: "numberOfItems differs from items", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"numberOfItems": 3,
				"itemListElement": []any{
					map[string]any{"@type": "ListItem", "position": 1, "url": "/jobs/1"},
					map[string]any{"@type": "ListItem", "position": 2, "url": "/jobs/2"},
				},
			})))
		}},
		{name: "ListItem without URL", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"itemListElement": []any{
					map[string]any{"@type": "ListItem", "position": 1, "url": "/jobs/1"},
					map[string]any{"@type": "ListItem", "position": 2, "name": "No URL"},
				},
			})))
		}},
		{name: "url without loc", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(`<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
				`<url><loc>`+s.url("/jobs/1")+`</loc></url><url><lastmod>2026-11-30</lastmod></url></urlset>`))
		}},
		{name: "more than 5000 job URLs", setup: func(s, _ *jlSite) { s.handle("/list", jlXML(many(s, 5001))) }},
		{name: "body above the size limit", maxBodyBytes: 2048, setup: func(s, _ *jlSite) {
			// A valid urlset, made large by a comment.
			s.handle("/list", jlXML(strings.Replace(jlURLSet(s.url("/jobs/1")), "<urlset", "<!-- "+strings.Repeat("x", 4096)+" --><urlset", 1)))
		}},
		{name: "http URL on the board's host", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(jlURLSet(s.url("/jobs/1"), strings.Replace(s.url("/jobs/2"), "https://", "http://", 1))))
		}},
		{name: "URL on another host", setup: func(s, other *jlSite) {
			s.handle("/list", jlXML(jlURLSet(s.url("/jobs/1"), other.url("/jobs/2"))))
		}},
		{name: "ItemList URL on another host", setup: func(s, other *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"itemListElement": []any{map[string]any{"@type": "ListItem", "position": 1, "url": other.url("/jobs/2")}},
			})))
		}},
		{name: "list redirects to another host", setup: func(s, other *jlSite) {
			other.handle("/list", jlXML(jlURLSet(other.url("/jobs/1"))))
			s.handle("/list", jlRedirect(other.url("/list")))
		}},
		{name: "index child is an index", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(jlSitemapIndex(s.url("/child.xml"))))
			s.handle("/child.xml", jlXML(jlSitemapIndex(s.url("/grandchild.xml"))))
			s.handle("/grandchild.xml", jlXML(jlURLSet(s.url("/jobs/1"))))
		}},
		{name: "index child is not a sitemap", setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(jlSitemapIndex(s.url("/child.xml"))))
			s.handle("/child.xml", jlHTML(`<html><body>maintenance</body></html>`))
		}},
		{name: "index child 404 is not ErrNotFound", wantIsNot: []error{ErrNotFound}, setup: func(s, _ *jlSite) {
			s.handle("/list", jlXML(jlSitemapIndex(s.url("/child-1.xml"), s.url("/child-2.xml"))))
			s.handle("/child-1.xml", jlXML(jlURLSet(s.url("/jobs/1"))))
		}},
		{name: "index child on another host", setup: func(s, other *jlSite) {
			other.handle("/child.xml", jlXML(jlURLSet(s.url("/jobs/1"))))
			s.handle("/list", jlXML(jlSitemapIndex(other.url("/child.xml"))))
		}},
		{name: "index with 21 children", setup: func(s, _ *jlSite) {
			var children []string
			for i := range 21 {
				p := fmt.Sprintf("/child-%d.xml", i)
				children = append(children, s.url(p))
				s.handle(p, jlXML(jlURLSet()))
			}
			s.handle("/list", jlXML(jlSitemapIndex(children...)))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, other := newJLSite(t), newJLSite(t)
			tc.setup(s, other)
			// A wrongly requested job page answers 200, so the request shows
			// up in the log and not as a page error.
			s.handle("/jobs/1", jlHTML(jlJobPage(jlPosting("One"))))
			j := newJL(s, tc.maxBodyBytes, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

			jobs, err := j.Fetch(context.Background(), s.url("/list")+tc.filter)
			jlMustFail(t, jobs, err)
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("err = %v, want errors.Is %v", err, tc.wantIs)
			}
			for _, not := range tc.wantIsNot {
				if errors.Is(err, not) {
					t.Errorf("err = %v, must not be %v", err, not)
				}
			}
			if tc.wantContains != "" && !strings.Contains(strings.ToLower(err.Error()), tc.wantContains) {
				t.Errorf("err = %q, want it to name %q", err, tc.wantContains)
			}
			for _, uri := range s.seen() {
				if strings.HasPrefix(uri, "/jobs/") {
					t.Errorf("job page %s requested; a broken list must fail before step 3", uri)
				}
			}
			// No request ever leaves the board's host.
			if n := other.hits(); n != 0 {
				t.Errorf("other host got %d requests (%q), want 0", n, other.seen())
			}
		})
	}
}

func TestJSONLDFetch_5000JobURLsIsAllowed(t *testing.T) {
	// 5000 is the limit, not above it: the fetch reads the first 50 pages
	// and says how far it is, instead of refusing the list.
	s := newJLSite(t)
	urls := make([]string, 5000)
	for i := range urls {
		p := fmt.Sprintf("/jobs/%d", i)
		urls[i] = s.url(p)
		if i < 60 {
			s.handle(p, jlHTML(jlJobPage(jlPosting("Job "+p))))
		}
	}
	s.handle("/list", jlXML(jlURLSet(urls...)))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs, err := j.Fetch(context.Background(), s.url("/list"))
	jlMustFail(t, jobs, err)
	if !strings.Contains(err.Error(), "50 of 5000 job pages") {
		t.Errorf("err = %q, want it to contain %q", err, "50 of 5000 job pages")
	}
}

// ---------------------------------------------------------------------------
// Result (step 4): never a half board
// ---------------------------------------------------------------------------

func TestJSONLDFetch_BudgetNeverAHalfBoard(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/sitemap.xml", "/jobs/a", "/jobs/b", "/jobs/c")
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	cfg := JSONLDConfig{CacheDir: dir, PagesPerFetch: 2}

	// Poll 1: budget 2 of 3 pages → an error that says how far it is.
	jobs, err := newJL(s, 0, cfg, clock).Fetch(context.Background(), s.url("/sitemap.xml"))
	jlMustFail(t, jobs, err)
	if !strings.Contains(err.Error(), "2 of 3 job pages") {
		t.Errorf("err = %q, want it to contain %q", err, "2 of 3 job pages")
	}
	if errors.Is(err, ErrRateLimited) || errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v; not finished is a plain error", err)
	}
	// Pages with no entry, in list order.
	jlWantRequests(t, s, "/sitemap.xml", "/jobs/a", "/jobs/b")

	// Poll 2, a new process: the failing fetch saved its progress, so only
	// the last page is read and the board appears whole.
	s.forget()
	clock.t = clock.t.Add(30 * time.Minute)
	jobs = jlOK(t)(newJL(s, 0, cfg, clock).Fetch(context.Background(), s.url("/sitemap.xml")))
	if want := []string{"Job /jobs/a", "Job /jobs/b", "Job /jobs/c"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("titles = %q, want %q", jlTitles(jobs), want)
	}
	jlWantRequests(t, s, "/sitemap.xml", "/jobs/c")

	// Poll 3, unchanged board, fresh entries: one request.
	s.forget()
	clock.t = clock.t.Add(30 * time.Minute)
	jobs = jlOK(t)(newJL(s, 0, cfg, clock).Fetch(context.Background(), s.url("/sitemap.xml")))
	if len(jobs) != 3 {
		t.Errorf("got %d jobs, want 3", len(jobs))
	}
	jlWantRequests(t, s, "/sitemap.xml")
}

func TestJSONLDFetch_DefaultBudgetIs50(t *testing.T) {
	s := newJLSite(t)
	paths := make([]string, 51)
	for i := range paths {
		paths[i] = fmt.Sprintf("/jobs/%d", i)
	}
	s.serveBoard("/sitemap.xml", paths...)
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs, err := j.Fetch(context.Background(), s.url("/sitemap.xml"))
	jlMustFail(t, jobs, err)
	if !strings.Contains(err.Error(), "50 of 51 job pages") {
		t.Errorf("err = %q, want it to contain %q", err, "50 of 51 job pages")
	}
	if n := s.hits(); n != 51 {
		t.Errorf("requests = %d, want 51 (list + 50 pages)", n)
	}
}

func TestJSONLDFetch_SecondClientUsesTheCache(t *testing.T) {
	// A new process (a new client on the same folder) uses the entries of
	// the first one: the second fetch of an unchanged board is 1 request.
	s := newJLSite(t)
	s.serveBoard("/sitemap.xml", "/jobs/a", "/jobs/b")
	dir := t.TempDir()
	clock := &jlClock{jlStart}

	first := jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/sitemap.xml")))
	s.forget()
	clock.t = clock.t.Add(time.Hour)
	second := jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/sitemap.xml")))

	jlWantRequests(t, s, "/sitemap.xml")
	if !slices.EqualFunc(first, second, func(a, b Job) bool {
		return a.SourceJobID == b.SourceJobID && a.Title == b.Title && a.Location == b.Location
	}) {
		t.Errorf("jobs from the cache differ:\nfirst  %+v\nsecond %+v", first, second)
	}
}

func TestJSONLDFetch_CacheFolderAndFiles(t *testing.T) {
	// The folder is created when missing; one file per board, and no temp
	// file is left behind by the atomic write.
	dir := filepath.Join(t.TempDir(), "data", "jsonld-cache")
	clock := &jlClock{jlStart}
	s1, s2 := newJLSite(t), newJLSite(t)
	s1.serveBoard("/sitemap.xml", "/jobs/a")
	s2.serveBoard("/sitemap.xml", "/jobs/a") // same path, another board

	jlOK(t)(newJL(s1, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s1.url("/sitemap.xml")))
	if files := jlCacheFiles(t, dir); len(files) != 1 {
		t.Errorf("cache files after one board = %q, want 1 file", files)
	}

	// Board 2 must read its own page: entries are per board.
	jlOK(t)(newJL(s2, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s2.url("/sitemap.xml")))
	jlWantRequests(t, s2, "/sitemap.xml", "/jobs/a")
	if files := jlCacheFiles(t, dir); len(files) != 2 {
		t.Errorf("cache files after two boards = %q, want 2 files", files)
	}

	// Both boards keep their entries.
	s1.forget()
	s2.forget()
	jlOK(t)(newJL(s1, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s1.url("/sitemap.xml")))
	jlOK(t)(newJL(s2, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s2.url("/sitemap.xml")))
	jlWantRequests(t, s1, "/sitemap.xml")
	jlWantRequests(t, s2, "/sitemap.xml")
}

func TestJSONLDFetch_LostOrBrokenCacheIsEmpty(t *testing.T) {
	// A lost or unreadable cache file is an empty cache: with a budget
	// below the board size the fetch fails; it never returns part of it.
	damage := map[string]func(t *testing.T, dir string){
		"lost": func(t *testing.T, dir string) {
			for _, name := range jlCacheFiles(t, dir) {
				if err := os.Remove(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
		},
		"broken": func(t *testing.T, dir string) {
			for _, name := range jlCacheFiles(t, dir) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("{not json"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		},
	}
	for name, breakCache := range damage {
		t.Run(name, func(t *testing.T) {
			s := newJLSite(t)
			s.serveBoard("/sitemap.xml", "/jobs/a", "/jobs/b", "/jobs/c")
			dir := t.TempDir()
			clock := &jlClock{jlStart}
			jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/sitemap.xml")))
			if len(jlCacheFiles(t, dir)) == 0 {
				t.Fatal("no cache file after a successful fetch")
			}

			breakCache(t, dir)
			s.forget()
			jobs, err := newJL(s, 0, JSONLDConfig{CacheDir: dir, PagesPerFetch: 2}, clock).Fetch(context.Background(), s.url("/sitemap.xml"))
			jlMustFail(t, jobs, err)
			if !strings.Contains(err.Error(), "2 of 3 job pages") {
				t.Errorf("err = %q, want it to contain %q", err, "2 of 3 job pages")
			}
			jlWantRequests(t, s, "/sitemap.xml", "/jobs/a", "/jobs/b")
		})
	}
}

// ---------------------------------------------------------------------------
// Job pages (steps 2 and 3)
// ---------------------------------------------------------------------------

func TestJSONLDFetch_PagesWithNoJobAreLeftOut(t *testing.T) {
	// "No job here" is an entry: the page is left out of the board, the
	// fetch succeeds, and the page is not read again on the next poll.
	cases := []struct {
		name     string
		setup    func(s *jlSite)
		requests []string // requests of the first fetch
	}{
		{"200 without any block", func(s *jlSite) {
			s.handle("/jobs/gone", jlHTML(`<!doctype html><html><body>Position filled</body></html>`))
		}, []string{"/list", "/jobs/good", "/jobs/gone"}},
		{"200 with another block only", func(s *jlSite) {
			s.handle("/jobs/gone", jlHTML(jlJobPage(`{"@context":"https://schema.org","@type":"Organization","name":"Example Compute"}`)))
		}, []string{"/list", "/jobs/good", "/jobs/gone"}},
		{"404", func(s *jlSite) { s.handle("/jobs/gone", jlStatus(404)) },
			[]string{"/list", "/jobs/good", "/jobs/gone"}},
		{"410", func(s *jlSite) { s.handle("/jobs/gone", jlStatus(410)) },
			[]string{"/list", "/jobs/good", "/jobs/gone"}},
		{"302 on the same host to a page without a block", func(s *jlSite) {
			s.handle("/jobs/gone", jlRedirect("/search?missing=1"))
			s.handle("/search?missing=1", jlHTML(`<!doctype html><html><body>Search jobs</body></html>`))
		}, []string{"/list", "/jobs/good", "/jobs/gone", "/search?missing=1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newJLSite(t)
			s.handle("/jobs/good", jlHTML(jlJobPage(jlPosting("Good"))))
			tc.setup(s)
			s.handle("/list", jlXML(jlURLSet(s.url("/jobs/good"), s.url("/jobs/gone"))))
			dir := t.TempDir()
			clock := &jlClock{jlStart}

			jobs := jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
			if want := []string{s.url("/jobs/good")}; !slices.Equal(jlIDs(jobs), want) {
				t.Errorf("SourceJobIDs = %q, want %q", jlIDs(jobs), want)
			}
			jlWantRequests(t, s, tc.requests...)

			s.forget()
			clock.t = clock.t.Add(time.Hour)
			jobs = jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
			if len(jobs) != 1 {
				t.Errorf("second fetch: got %d jobs, want 1", len(jobs))
			}
			jlWantRequests(t, s, "/list")
		})
	}
}

func TestJSONLDFetch_FailedPageFailsTheFetch(t *testing.T) {
	// Any other answer gives no entry, so the board is not whole: the
	// fetch fails and says how far it is. The next fetch reads only that page.
	cases := []struct {
		name  string
		setup func(s, other *jlSite)
	}{
		{"500", func(s, _ *jlSite) { s.handle("/jobs/bad", jlStatus(500)) }},
		{"403", func(s, _ *jlSite) { s.handle("/jobs/bad", jlStatus(403)) }},
		{"network error", func(s, _ *jlSite) {
			s.handle("/jobs/bad", func(w http.ResponseWriter, r *http.Request) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					conn.Close()
				}
			})
		}},
		{"redirect to another host", func(s, other *jlSite) {
			other.handle("/jobs/bad", jlHTML(jlJobPage(jlPosting("Elsewhere"))))
			s.handle("/jobs/bad", jlRedirect(other.url("/jobs/bad")))
		}},
		{"body too large", func(s, _ *jlSite) {
			s.handle("/jobs/bad", jlHTML(jlJobPage(jlPosting("Huge"))+"<!-- "+strings.Repeat("x", 8192)+" -->"))
		}},
		{"block is not valid JSON", func(s, _ *jlSite) {
			s.handle("/jobs/bad", jlHTML(jlJobPage(`{"@context":"https://schema.org","@type":"JobPosting","title":"Broken",`)))
		}},
		{"JobPosting without a title", func(s, _ *jlSite) {
			s.handle("/jobs/bad", jlHTML(jlJobPage(`{"@context":"https://schema.org","@type":"JobPosting","description":"<p>No title</p>"}`)))
		}},
		{"a later broken block", func(s, _ *jlSite) {
			// The JobPosting is fine, but the page holds a block that is not
			// JSON: the page is not trusted.
			s.handle("/jobs/bad", jlHTML(jlJobPage(jlPosting("Fine"), `{"@type":"BreadcrumbList",`)))
		}},
		{"cut inside the JSON-LD block", func(s, _ *jlSite) {
			page := jlJobPage(jlPosting("Cut"))
			s.handle("/jobs/bad", jlHTML(page[:strings.Index(page, `"title"`)]))
		}},
		{"body shorter than its Content-Length", func(s, _ *jlSite) {
			body := jlJobPage(jlPosting("Short"))
			s.handle("/jobs/bad", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Content-Length", fmt.Sprint(len(body)+100))
				w.Write([]byte(body))
			})
		}},
		{"job page without </html> (R4)", func(s, _ *jlSite) {
			page := jlJobPage(jlPosting("No end"))
			s.handle("/jobs/bad", jlHTML(page[:strings.LastIndex(page, "</html>")]))
		}},
		{"cut page without any block (R4: checked before no job here)", func(s, _ *jlSite) {
			s.handle("/jobs/bad", jlHTML(`<!doctype html><html><head><title>Example Compute</title></head><body><p>Lo`))
		}},
		{"</html> more than 1024 bytes before the end (R4)", func(s, _ *jlSite) {
			s.handle("/jobs/bad", jlHTML(jlJobPage(jlPosting("Tail"))+"<!-- "+strings.Repeat("x", 1100)+" -->"))
		}},
		{"ld+json script without a closing tag (S2)", func(s, _ *jlSite) {
			s.handle("/jobs/bad", jlHTML("<!doctype html>\n<html><head>"+
				`<script type="application/ld+json">`+jlPosting("Open")+
				"\n</head><body></body></html>\n"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, other := newJLSite(t), newJLSite(t)
			s.handle("/jobs/good", jlHTML(jlJobPage(jlPosting("Good"))))
			tc.setup(s, other)
			s.handle("/list", jlXML(jlURLSet(s.url("/jobs/good"), s.url("/jobs/bad"))))
			dir := t.TempDir()
			clock := &jlClock{jlStart}
			// 4 KiB is enough for the list and the good page.
			const maxBody = 4096

			jobs, err := newJL(s, maxBody, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list"))
			jlMustFail(t, jobs, err)
			if !strings.Contains(err.Error(), "1 of 2 job pages") {
				t.Errorf("err = %q, want it to contain %q", err, "1 of 2 job pages")
			}
			if errors.Is(err, ErrRateLimited) || errors.Is(err, ErrNotFound) {
				t.Errorf("err = %v; a failed page is a plain error", err)
			}
			if n := other.hits(); n != 0 {
				t.Errorf("other host got %d requests, want 0 (redirects to another host are not followed)", n)
			}

			// The page works again: only it is read, and the board is whole.
			s.forget()
			s.handle("/jobs/bad", jlHTML(jlJobPage(jlPosting("Fixed"))))
			clock.t = clock.t.Add(30 * time.Minute)
			jobs = jlOK(t)(newJL(s, maxBody, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
			if want := []string{"Good", "Fixed"}; !slices.Equal(jlTitles(jobs), want) {
				t.Errorf("titles = %q, want %q", jlTitles(jobs), want)
			}
			jlWantRequests(t, s, "/list", "/jobs/bad")
		})
	}
}

func TestJSONLDFetch_SameHostRedirectCountsAsOnePage(t *testing.T) {
	// Budget 2, two listed pages, the first one moved on the same host: the
	// followed redirect is one page request, so both fit.
	s := newJLSite(t)
	s.handle("/jobs/moved", jlRedirect("/jobs/landing"))
	s.handle("/jobs/landing", jlHTML(jlJobPage(jlPosting("Moved"))))
	s.handle("/jobs/b", jlHTML(jlJobPage(jlPosting("B"))))
	s.handle("/list", jlXML(jlURLSet(s.url("/jobs/moved"), s.url("/jobs/b"))))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir(), PagesPerFetch: 2}, &jlClock{jlStart})

	jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/list")))
	// The ID is the listed URL, not where the redirect ended.
	if want := []string{s.url("/jobs/moved"), s.url("/jobs/b")}; !slices.Equal(jlIDs(jobs), want) {
		t.Errorf("SourceJobIDs = %q, want %q", jlIDs(jobs), want)
	}
	jlWantRequests(t, s, "/list", "/jobs/moved", "/jobs/landing", "/jobs/b")
}

func TestJSONLDFetch_RateLimitedOnAMissingPage(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c")
	s.handle("/jobs/b", jlStatus(429))
	dir := t.TempDir()
	clock := &jlClock{jlStart}

	jobs, err := newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list"))
	jlMustFail(t, jobs, err)
	if !errors.Is(err, ErrRateLimited) {
		t.Errorf("err = %v, want ErrRateLimited", err)
	}
	// No more page requests after the 429.
	jlWantRequests(t, s, "/list", "/jobs/a", "/jobs/b")

	// Progress is kept: the next fetch reads only b and c.
	s.forget()
	s.handle("/jobs/b", jlHTML(jlJobPage(jlPosting("Job /jobs/b"))))
	clock.t = clock.t.Add(30 * time.Minute)
	jobs = jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
	if len(jobs) != 3 {
		t.Errorf("got %d jobs, want 3", len(jobs))
	}
	jlWantRequests(t, s, "/list", "/jobs/b", "/jobs/c")
}

func TestJSONLDFetch_RateLimitedDuringRefresh(t *testing.T) {
	// Every page has an (old) entry, so a 429 while refreshing still gives
	// the whole board from the old entries; no more pages are requested.
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))

	s.forget()
	s.handle("/jobs/a", jlStatus(429))
	clock.t = clock.t.Add(25 * time.Hour) // both entries are old
	jobs := jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
	if want := []string{"Job /jobs/a", "Job /jobs/b"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("titles = %q, want %q", jlTitles(jobs), want)
	}
	jlWantRequests(t, s, "/list", "/jobs/a")
}

func TestJSONLDFetch_RefreshOldestFirst(t *testing.T) {
	s := newJLSite(t)
	page := func(p, title string) { s.handle(p, jlHTML(jlJobPage(jlPosting(title)))) }
	page("/jobs/a", "A")
	page("/jobs/b", "B")
	page("/jobs/c", "C")
	list := func(paths ...string) {
		urls := make([]string, len(paths))
		for i, p := range paths {
			urls[i] = s.url(p)
		}
		s.handle("/list", jlXML(jlURLSet(urls...)))
	}
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	cfg := JSONLDConfig{CacheDir: dir, PagesPerFetch: 1, RefreshAfter: 2 * time.Hour}
	fetch := func(at time.Duration) ([]Job, error) {
		s.forget()
		clock.t = jlStart.Add(at)
		return newJL(s, 0, cfg, clock).Fetch(context.Background(), s.url("/list"))
	}

	// Read times: c at 0, b at 10m, a at 20m (list order c, b, a).
	list("/jobs/c", "/jobs/b", "/jobs/a")
	if jobs, err := fetch(0); err == nil {
		t.Fatalf("fetch 1 succeeded with %d jobs, want 1 of 3", len(jobs))
	}
	if jobs, err := fetch(10 * time.Minute); err == nil {
		t.Fatalf("fetch 2 succeeded with %d jobs, want 2 of 3", len(jobs))
	}
	jobs := jlOK(t)(fetch(20 * time.Minute))
	if want := []string{"C", "B", "A"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("titles = %q, want %q", jlTitles(jobs), want)
	}

	// The list changes its order: jobs follow the list, from the cache.
	list("/jobs/a", "/jobs/b", "/jobs/c")
	jobs = jlOK(t)(fetch(20 * time.Minute))
	if want := []string{"A", "B", "C"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("titles = %q, want them in list order %q", jlTitles(jobs), want)
	}
	jlWantRequests(t, s, "/list")

	// c is exactly RefreshAfter old: not old yet ("older than").
	jlOK(t)(fetch(2 * time.Hour))
	jlWantRequests(t, s, "/list")

	// One second later c is old and read again; its new title is used.
	page("/jobs/c", "C v2")
	jobs = jlOK(t)(fetch(2*time.Hour + time.Second))
	jlWantRequests(t, s, "/list", "/jobs/c")
	if want := []string{"A", "B", "C v2"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("titles = %q, want %q", jlTitles(jobs), want)
	}

	// At 2h30m both a (read at 20m) and b (read at 10m) are old. Budget 1:
	// b first, the oldest, though a comes first in the list. Then a.
	jlOK(t)(fetch(2*time.Hour + 30*time.Minute))
	jlWantRequests(t, s, "/list", "/jobs/b")
	jlOK(t)(fetch(2*time.Hour + 30*time.Minute))
	jlWantRequests(t, s, "/list", "/jobs/a")
	jlOK(t)(fetch(2*time.Hour + 30*time.Minute))
	jlWantRequests(t, s, "/list")
}

func TestJSONLDFetch_MissingPagesBeforeOldOnes(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a")
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	cfg := JSONLDConfig{CacheDir: dir, PagesPerFetch: 1}
	jlOK(t)(newJL(s, 0, cfg, clock).Fetch(context.Background(), s.url("/list")))

	// A day later a is old and b is new. Budget 1: b, the page with no entry.
	s.forget()
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	clock.t = jlStart.Add(25 * time.Hour)
	jobs := jlOK(t)(newJL(s, 0, cfg, clock).Fetch(context.Background(), s.url("/list")))
	if len(jobs) != 2 {
		t.Errorf("got %d jobs, want 2 (a from its old entry)", len(jobs))
	}
	jlWantRequests(t, s, "/list", "/jobs/b")

	// Next fetch: a is refreshed.
	s.forget()
	jlOK(t)(newJL(s, 0, cfg, clock).Fetch(context.Background(), s.url("/list")))
	jlWantRequests(t, s, "/list", "/jobs/a")
}

func TestJSONLDFetch_FailedRefreshKeepsTheOldEntry(t *testing.T) {
	s := newJLSite(t)
	s.handle("/jobs/a", jlHTML(jlJobPage(jlPosting("A"))))
	s.handle("/list", jlXML(jlURLSet(s.url("/jobs/a"))))
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	fetch := func() ([]Job, error) {
		s.forget()
		return newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list"))
	}
	jlOK(t)(fetch())

	// Default RefreshAfter is 24h: after 25h the refresh fails with a 500.
	// The old entry stays, so the board is still whole.
	s.handle("/jobs/a", jlStatus(500))
	clock.t = jlStart.Add(25 * time.Hour)
	jobs := jlOK(t)(fetch())
	if want := []string{"A"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("titles = %q, want the old entry %q", jlTitles(jobs), want)
	}
	jlWantRequests(t, s, "/list", "/jobs/a")

	// It keeps its old read time, so it is tried again at once.
	jlOK(t)(fetch())
	jlWantRequests(t, s, "/list", "/jobs/a")

	// The refresh works: new title, and the entry is fresh.
	s.handle("/jobs/a", jlHTML(jlJobPage(jlPosting("A v2"))))
	jobs = jlOK(t)(fetch())
	if want := []string{"A v2"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("titles = %q, want %q", jlTitles(jobs), want)
	}
	jlOK(t)(fetch())
	jlWantRequests(t, s, "/list")
}

func TestJSONLDFetch_EntriesThatLeftTheListAreDropped(t *testing.T) {
	s := newJLSite(t)
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	fetch := func() []Job {
		t.Helper()
		s.forget()
		return jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
	}

	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	fetch()

	s.serveBoard("/list", "/jobs/a")
	if jobs := fetch(); len(jobs) != 1 {
		t.Errorf("got %d jobs, want 1", len(jobs))
	}
	jlWantRequests(t, s, "/list")

	// b comes back: its entry was dropped, so it is read again.
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	if jobs := fetch(); len(jobs) != 2 {
		t.Errorf("got %d jobs, want 2", len(jobs))
	}
	jlWantRequests(t, s, "/list", "/jobs/b")
}

func TestJSONLDFetch_PagesOneAtATimeWithAPause(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c")
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
	const delay = 150 * time.Millisecond
	j.pageDelay = delay

	jlOK(t)(j.Fetch(context.Background(), s.url("/list")))
	end := time.Now()

	s.mu.Lock()
	times, maxInFlight := slices.Clone(s.times), s.maxInFlight
	s.mu.Unlock()
	if maxInFlight != 1 {
		t.Errorf("%d requests at the same time, want 1 (one after another)", maxInFlight)
	}
	if len(times) != 4 {
		t.Fatalf("got %d requests, want 4", len(times))
	}
	// No pause before the first page (times[1]) or after the last (times[3]).
	if gap := times[1].Sub(times[0]); gap >= delay {
		t.Errorf("list to first page took %v; no pause before the first page", gap)
	}
	if gap := end.Sub(times[3]); gap >= delay {
		t.Errorf("last page to return took %v; no pause after the last page", gap)
	}
	// A pause between two pages.
	for i := 2; i < 4; i++ {
		if gap := times[i].Sub(times[i-1]); gap < delay {
			t.Errorf("page %d came %v after page %d, want at least %v", i, gap, i-1, delay)
		}
	}
}

func TestJSONLDFetch_ContextCancelled(t *testing.T) {
	t.Run("before the fetch", func(t *testing.T) {
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a")
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		jobs, err := j.Fetch(ctx, s.url("/list"))
		jlMustFail(t, jobs, err)
	})

	t.Run("during the pause", func(t *testing.T) {
		// A cancelled context ends the pause at once.
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a", "/jobs/b")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var cancelled atomic.Bool
		s.handle("/jobs/a", func(w http.ResponseWriter, r *http.Request) {
			jlHTML(jlJobPage(jlPosting("A")))(w, r)
			cancelled.Store(true)
			cancel()
		})
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
		j.pageDelay = time.Hour

		done := make(chan struct{})
		var jobs []Job
		var err error
		go func() {
			jobs, err = j.Fetch(ctx, s.url("/list"))
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Fetch did not return after the context was cancelled during the pause")
		}
		if !cancelled.Load() {
			t.Fatal("page a was never requested")
		}
		jlMustFail(t, jobs, err)
		for _, uri := range s.seen() {
			if uri == "/jobs/b" {
				t.Error("page b requested after the context was cancelled")
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Mapping
// ---------------------------------------------------------------------------

func TestJSONLDFetch_Mapping(t *testing.T) {
	s := newJLSite(t)
	s.handle("/jobs/gpu", jlHTML(jlFixture(t, "jsonld_job.html", s)))
	// Remote with no place, and no description but its parts.
	s.handle("/jobs/remote", jlHTML(jlJobPage(jlJSON(map[string]any{
		"@context":         "https://schema.org",
		"@type":            "JobPosting",
		"title":            "Remote Engineer",
		"jobLocationType":  "TELECOMMUTE",
		"description":      "",
		"responsibilities": "<p>Profile kernels.</p>",
		"qualifications":   "<ul><li>CUDA</li></ul>",
		"skills":           "Go",
		"employmentType":   "PART_TIME",
	}))))
	s.handle("/list", jlXML(jlURLSet(s.url("/jobs/gpu"), s.url("/jobs/remote"))))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/list")))
	if len(jobs) != 2 {
		t.Fatalf("got %d jobs, want 2", len(jobs))
	}

	g := jobs[0]
	// ID and URL are the listed URL, not the block's "url".
	if g.SourceJobID != s.url("/jobs/gpu") || g.URL != s.url("/jobs/gpu") {
		t.Errorf("SourceJobID / URL = %q / %q, want the listed URL", g.SourceJobID, g.URL)
	}
	// "title", trimmed; "name" is only a fallback. The page's second
	// JobPosting is not used.
	if g.Title != "GPU Cluster Engineer" {
		t.Errorf("Title = %q", g.Title)
	}
	// One office per place: an addressCountry object gives its name, the
	// empty region is dropped, the repeat is dropped, a text place is kept.
	wantOffices := []string{"Leipzig, Saxony, Germany", "Utrecht, NL", "Lyon, France"}
	if !slices.Equal(g.Offices, wantOffices) {
		t.Errorf("Offices = %q, want %q", g.Offices, wantOffices)
	}
	if want := "Leipzig, Saxony, Germany; Utrecht, NL; Lyon, France; Remote"; g.Location != want {
		t.Errorf("Location = %q, want %q", g.Location, want)
	}
	if want := []string{"Infrastructure"}; !slices.Equal(g.Departments, want) {
		t.Errorf("Departments = %q, want %q", g.Departments, want)
	}
	if want := "Build GPU clusters & more.\n• Run NCCL tests\n• Tune InfiniBand"; g.Description != want {
		t.Errorf("Description =\n%s\n--- want ---\n%s", g.Description, want)
	}
	// 10:00 at +02:00 is 08:00 UTC.
	if want := "2026-11-20T08:00:00Z"; g.PostedAt != want {
		t.Errorf("PostedAt = %q, want %q", g.PostedAt, want)
	}
	if want := "FULL_TIME, CONTRACTOR"; g.EmploymentType != want {
		t.Errorf("EmploymentType = %q, want %q", g.EmploymentType, want)
	}

	r := jobs[1]
	if r.Location != "Remote" {
		t.Errorf("Location = %q, want %q", r.Location, "Remote")
	}
	if len(r.Offices) != 0 {
		t.Errorf("Offices = %q, want none (Remote is not a place)", r.Offices)
	}
	if len(r.Departments) != 0 {
		t.Errorf("Departments = %q, want none", r.Departments)
	}
	if r.EmploymentType != "PART_TIME" {
		t.Errorf("EmploymentType = %q", r.EmploymentType)
	}
	if r.PostedAt != "" {
		t.Errorf("PostedAt = %q, want empty without datePosted", r.PostedAt)
	}
	// An empty description: responsibilities, qualifications, skills under
	// their names, in that order, as plain lines.
	desc := strings.ToLower(r.Description)
	order := []string{"responsibilities", "profile kernels.", "qualifications", "• cuda", "skills", "go"}
	at := 0
	for _, part := range order {
		i := strings.Index(desc[at:], part)
		if i < 0 {
			t.Errorf("Description %q: %q missing or out of order", r.Description, part)
			break
		}
		at += i + len(part)
	}
	if strings.Contains(r.Description, "<") {
		t.Errorf("Description %q still has HTML", r.Description)
	}
}

func TestJSONLDFetch_PostedAt(t *testing.T) {
	cases := []struct{ datePosted, want string }{
		{"2026-10-08T04:30:00.000Z", "2026-10-08T04:30:00Z"}, // milliseconds
		{"2026-11-27", "2026-11-27T00:00:00Z"},               // a date is midnight UTC
		{"2026-11-30T03:15:00+0000", "2026-11-30T03:15:00Z"}, // offset without a colon
		{"2026-11-20T10:00:00+02:00", "2026-11-20T08:00:00Z"},
		{"next week", ""}, // unreadable → empty
	}
	s := newJLSite(t)
	var urls []string
	for i, tc := range cases {
		p := fmt.Sprintf("/jobs/%d", i)
		urls = append(urls, s.url(p))
		s.handle(p, jlHTML(jlJobPage(jlJSON(map[string]any{
			"@type": "JobPosting", "title": "T", "datePosted": tc.datePosted,
		}))))
	}
	s.handle("/list", jlXML(jlURLSet(urls...)))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/list")))
	if len(jobs) != len(cases) {
		t.Fatalf("got %d jobs, want %d", len(jobs), len(cases))
	}
	for i, tc := range cases {
		if jobs[i].PostedAt != tc.want {
			t.Errorf("datePosted %q: PostedAt = %q, want %q", tc.datePosted, jobs[i].PostedAt, tc.want)
		}
	}
}

func TestJSONLDFetch_WhereTheJobPostingIs(t *testing.T) {
	// The first JobPosting of a page is used, wherever the block holds it.
	org := `{"@context":"https://schema.org","@type":"Organization","name":"Example Compute"}`
	cases := []struct {
		name      string
		page      string
		wantTitle string
	}{
		{"top level", jlJobPage(`{"@type":"JobPosting","title":"Top"}`), "Top"},
		{"@type is an array", jlJobPage(`{"@type":["JobPosting","Thing"],"title":"Array type"}`), "Array type"},
		{"after another block", jlJobPage(org, `{"@type":"JobPosting","title":"Second block"}`), "Second block"},
		{"in a top-level array", jlJobPage(`[` + org + `,{"@type":"JobPosting","title":"In array"}]`), "In array"},
		{"in @graph", jlJobPage(`{"@context":"https://schema.org","@graph":[{"@type":"WebPage","name":"Page"},{"@type":"JobPosting","title":"In graph"}]}`), "In graph"},
		{"first of two", jlJobPage(`{"@type":"JobPosting","title":"First"}`, `{"@type":"JobPosting","title":"Second"}`), "First"},
		{"name when no title", jlJobPage(`{"@type":"JobPosting","name":"  From name  "}`), "From name"},
		{"@type schema:JobPosting", jlJobPage(`{"@type":"schema:JobPosting","title":"Prefixed"}`), "Prefixed"},
		{"@type https://schema.org/JobPosting", jlJobPage(`{"@type":"https://schema.org/JobPosting","title":"Full IRI"}`), "Full IRI"},

		// S3: wrappers, BOM and raw control bytes around or inside a block.
		{"<!-- --> wrapper", jlJobPage(`<!-- {"@type":"JobPosting","title":"Comment"} -->`), "Comment"},
		{"<!-- //--> wrapper", jlJobPage("<!--\n" + `{"@type":"JobPosting","title":"Comment JS"}` + "\n//-->"), "Comment JS"},
		{"CDATA wrapper", jlJobPage(`<![CDATA[{"@type":"JobPosting","title":"CDATA"}]]>`), "CDATA"},
		{"/*CDATA*/ wrapper", jlJobPage(`/*<![CDATA[*/{"@type":"JobPosting","title":"Block CDATA"}/*]]>*/`), "Block CDATA"},
		{"//CDATA wrapper", jlJobPage("//<![CDATA[\n" + `{"@type":"JobPosting","title":"Line CDATA"}` + "\n//]]>"), "Line CDATA"},
		{"BOM", jlJobPage("\uFEFF" + `{"@type":"JobPosting","title":"BOM"}`), "BOM"},
		{"raw newline and tab in a JSON string", jlJobPage("{\"@type\":\"JobPosting\",\"title\":\"Line one\nLine\ttwo\"}"), "Line one Line two"},

		// S2: only real ld+json script elements are blocks.
		{"other attributes before type", "<!doctype html>\n<html><head>" +
			`<script id="posting" type="application/ld+json">{"@type":"JobPosting","title":"With id"}</script>` +
			"</head><body></body></html>\n", "With id"},
		{"<script text inside another script", "<!doctype html>\n<html><head>" +
			`<script>var tpl = '<script type="application/ld+json">{broken';</script>` +
			`<script type="application/ld+json">{"@type":"JobPosting","title":"After a script"}</script>` +
			"</head><body></body></html>\n", "After a script"},
		{"<script text inside an HTML comment", "<!doctype html>\n<html><head>" +
			`<!-- <script type="application/ld+json">{broken</script> -->` +
			`<script type="application/ld+json">{"@type":"JobPosting","title":"After a comment"}</script>` +
			"</head><body></body></html>\n", "After a comment"},
		{"a JavaScript script is not a block", "<!doctype html>\n<html><head>" +
			`<script type="text/javascript">var x = {"@type":"JobPosting","title":"Not a block"};</script>` +
			`<script type="application/ld+json">{"@type":"JobPosting","title":"The block"}</script>` +
			"</head><body></body></html>\n", "The block"},

		// R4: </html> in any case, trailing whitespace ignored.
		{"</HTML> in capitals", strings.Replace(jlJobPage(`{"@type":"JobPosting","title":"Capitals"}`), "</html>", "</HTML>", 1), "Capitals"},
		{"much whitespace after </html>", jlJobPage(`{"@type":"JobPosting","title":"Whitespace"}`) + strings.Repeat(" \n\t\r", 600), "Whitespace"},
	}
	s := newJLSite(t)
	var urls []string
	for i, tc := range cases {
		p := fmt.Sprintf("/jobs/%d", i)
		urls = append(urls, s.url(p))
		s.handle(p, jlHTML(tc.page))
	}
	s.handle("/list", jlXML(jlURLSet(urls...)))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/list")))
	if len(jobs) != len(cases) {
		t.Fatalf("got %d jobs (%q), want %d", len(jobs), jlTitles(jobs), len(cases))
	}
	for i, tc := range cases {
		if jobs[i].Title != tc.wantTitle {
			t.Errorf("%s: Title = %q, want %q", tc.name, jobs[i].Title, tc.wantTitle)
		}
	}
}

// TestJSONLDFetch_RecordedShapes: one block per real site shape, with the
// structure and field set kept and every name, URL and text made up.
func TestJSONLDFetch_RecordedShapes(t *testing.T) {
	cases := []struct {
		fixture        string
		listedPath     string
		title          string
		offices        []string
		departments    []string
		postedAt       string
		employmentType string
		descContains   string
	}{
		{
			// Custom site: array of 3 places, country codes, a batch id.
			fixture: "jsonld_recorded_a.json", listedPath: "/careers/fabric-engineer",
			title:          "Senior Fabric Engineer, GPU Networks",
			offices:        []string{"Lyon, Auvergne-Rhône-Alpes, FR", "Leipzig, Saxony, DE", "Utrecht, Province of Utrecht, NL"},
			departments:    []string{"Compute Platform"},
			postedAt:       "2026-10-08T04:30:00Z",
			employmentType: "FULL_TIME",
			descContains:   "• design cluster fabrics",
		},
		{
			// Site B: array of 1 place, country name, empty region,
			// "Established", a date without time, entities in the HTML.
			fixture: "jsonld_recorded_b.json", listedPath: "/job/utrecht/silicon-test-engineer/1234/56789",
			title:          "Silicon Test Engineer – CPU Bench Specialist",
			offices:        []string{"Utrecht, Netherlands"},
			postedAt:       "2026-11-27T00:00:00Z",
			employmentType: "Established",
			descContains:   "Join the Example Silicon test team’s bench group.",
		},
		{
			// Site C: one place object (no array), a "+0000" offset, a block
			// url on another path than the listed one, UNAVAILABLE fields.
			fixture: "jsonld_recorded_c.json", listedPath: "/jobs/777?lang=en-us",
			title:          "GPU Kernel Engineer",
			offices:        []string{"Lyon, Auvergne-Rhône-Alpes, France"},
			postedAt:       "2026-11-30T03:15:00Z",
			employmentType: "FULL_TIME",
			descContains:   "Write and tune GPU kernels.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			s := newJLSite(t)
			block := jlFixture(t, tc.fixture, s)
			var fields struct{ Description string }
			if err := json.Unmarshal([]byte(block), &fields); err != nil {
				t.Fatalf("fixture %s: %v", tc.fixture, err)
			}
			s.handle(tc.listedPath, jlHTML(jlJobPage(block)))
			s.handle("/list", jlXML(jlURLSet(s.url(tc.listedPath))))
			j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

			jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/list")))
			if len(jobs) != 1 {
				t.Fatalf("got %d jobs, want 1", len(jobs))
			}
			job := jobs[0]
			if job.SourceJobID != s.url(tc.listedPath) || job.URL != s.url(tc.listedPath) {
				t.Errorf("SourceJobID / URL = %q / %q, want the listed URL", job.SourceJobID, job.URL)
			}
			if job.Title != tc.title {
				t.Errorf("Title = %q, want %q", job.Title, tc.title)
			}
			if !slices.Equal(job.Offices, tc.offices) {
				t.Errorf("Offices = %q, want %q", job.Offices, tc.offices)
			}
			if want := strings.Join(tc.offices, "; "); job.Location != want {
				t.Errorf("Location = %q, want %q", job.Location, want)
			}
			if (len(job.Departments) != 0 || len(tc.departments) != 0) && !slices.Equal(job.Departments, tc.departments) {
				t.Errorf("Departments = %q, want %q", job.Departments, tc.departments)
			}
			if job.PostedAt != tc.postedAt {
				t.Errorf("PostedAt = %q, want %q", job.PostedAt, tc.postedAt)
			}
			if job.EmploymentType != tc.employmentType {
				t.Errorf("EmploymentType = %q, want %q", job.EmploymentType, tc.employmentType)
			}
			// description as plain lines.
			if want := htmlToLines(fields.Description); job.Description != want {
				t.Errorf("Description =\n%s\n--- want ---\n%s", job.Description, want)
			}
			if !strings.Contains(job.Description, tc.descContains) {
				t.Errorf("Description %q does not contain %q", job.Description, tc.descContains)
			}
		})
	}
}

// TestJSONLDFixturesHaveNoPersonalData guards the recorded fixtures: the
// person's name a real site put in workHours stays replaced.
func TestJSONLDFixturesHaveNoPersonalData(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "jsonld_recorded_b.json"))
	if err != nil {
		t.Fatal(err)
	}
	var block struct{ WorkHours string }
	if err := json.Unmarshal(data, &block); err != nil {
		t.Fatal(err)
	}
	if block.WorkHours != "Example Person" {
		t.Errorf("workHours = %q, want the placeholder %q", block.WorkHours, "Example Person")
	}
}

// ---------------------------------------------------------------------------
// Addendum: rule changes after the review (R1-R4, S1-S11)
// ---------------------------------------------------------------------------

// TestJSONLDFetch_StoredJobNeedsThreeMisses (R1): a stored job survives two
// "no job here" answers in a row; only the third, on a third fetch, leaves it
// out. Each fetch is a new client, so the count is kept in the cache file.
func TestJSONLDFetch_StoredJobNeedsThreeMisses(t *testing.T) {
	if jsonLDMissesBeforeNoJob != 3 {
		t.Fatalf("jsonLDMissesBeforeNoJob = %d, want 3", jsonLDMissesBeforeNoJob)
	}
	noJob := map[string]http.HandlerFunc{
		"404":                 jlStatus(404),
		"410":                 jlStatus(410),
		"200 without a block": jlHTML(`<!doctype html><html><body>Position filled</body></html>`),
	}
	for name, answer := range noJob {
		t.Run(name, func(t *testing.T) {
			s := newJLSite(t)
			s.serveBoard("/list", "/jobs/a")
			dir := t.TempDir()
			clock := &jlClock{jlStart}
			fetch := func(at time.Duration) []Job {
				t.Helper()
				s.forget()
				clock.t = jlStart.Add(at)
				return jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
			}
			fetch(0)

			// After a day the entry is old; the page now says "no job here".
			s.handle("/jobs/a", answer)
			for miss := 1; miss <= 2; miss++ {
				jobs := fetch(25*time.Hour + time.Duration(miss)*time.Minute)
				if want := []string{"Job /jobs/a"}; !slices.Equal(jlTitles(jobs), want) {
					t.Errorf("miss %d: titles = %q, want the stored job %q", miss, jlTitles(jobs), want)
				}
				// The entry kept its old read time, so it is read again.
				jlWantRequests(t, s, "/list", "/jobs/a")
			}

			// Third miss in a row: now the job is left out.
			jobs := fetch(25*time.Hour + 3*time.Minute)
			if len(jobs) != 0 {
				t.Errorf("third miss: titles = %q, want none", jlTitles(jobs))
			}
			jlWantRequests(t, s, "/list", "/jobs/a")

			// It is now a fresh "no job here" entry: not read again soon.
			if jobs := fetch(26 * time.Hour); len(jobs) != 0 {
				t.Errorf("after the third miss: titles = %q, want none", jlTitles(jobs))
			}
			jlWantRequests(t, s, "/list")
		})
	}
}

// TestJSONLDFetch_GoodReadResetsTheMisses (R1): miss, miss, a read that finds
// the job, then two more misses: the job is still there (the count restarted).
func TestJSONLDFetch_GoodReadResetsTheMisses(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a")
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	fetch := func(at time.Duration) []Job {
		t.Helper()
		s.forget()
		clock.t = jlStart.Add(at)
		return jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
	}
	wantA := func(step string, jobs []Job, title string) {
		t.Helper()
		if want := []string{title}; !slices.Equal(jlTitles(jobs), want) {
			t.Errorf("%s: titles = %q, want %q", step, jlTitles(jobs), want)
		}
	}
	fetch(0)

	s.handle("/jobs/a", jlStatus(404))
	wantA("miss 1", fetch(25*time.Hour), "Job /jobs/a")
	wantA("miss 2", fetch(25*time.Hour+time.Minute), "Job /jobs/a")

	// The job is back (with a new title): fresh entry, count reset.
	s.handle("/jobs/a", jlHTML(jlJobPage(jlPosting("A v2"))))
	wantA("found again", fetch(25*time.Hour+2*time.Minute), "A v2")
	jlWantRequests(t, s, "/list", "/jobs/a")

	// A day later: two misses keep the job.
	s.handle("/jobs/a", jlHTML(`<!doctype html><html><body>Position filled</body></html>`))
	base := 25*time.Hour + 2*time.Minute + 25*time.Hour
	wantA("miss 1 after reset", fetch(base), "A v2")
	wantA("miss 2 after reset", fetch(base+time.Minute), "A v2")
	if jobs := fetch(base + 2*time.Minute); len(jobs) != 0 {
		t.Errorf("miss 3 after reset: titles = %q, want none", jlTitles(jobs))
	}
}

// TestJSONLDFetch_EmptyListWithStoredJobs (R3): an empty list is believed only
// after it stayed empty for RefreshAfter; until then the fetch fails and the
// entries are kept.
func TestJSONLDFetch_EmptyListWithStoredJobs(t *testing.T) {
	s := newJLSite(t)
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	cfg := JSONLDConfig{CacheDir: dir, RefreshAfter: 2 * time.Hour}
	fetch := func(at time.Duration) ([]Job, error) {
		s.forget()
		clock.t = jlStart.Add(at)
		return newJL(s, 0, cfg, clock).Fetch(context.Background(), s.url("/list"))
	}
	empty := func() { s.handle("/list", jlXML(jlURLSet())) }
	full := func() { s.serveBoard("/list", "/jobs/a", "/jobs/b") }
	mustBeEmptyError := func(step string, jobs []Job, err error) {
		t.Helper()
		jlMustFail(t, jobs, err)
		if err != nil && !strings.Contains(err.Error(), "list is empty") {
			t.Errorf("%s: err = %q, want it to contain %q", step, err, "list is empty")
		}
	}

	full()
	jlOK(t)(fetch(0))

	// Empty at 10m: fails, only the list is read.
	empty()
	jobs, err := fetch(10 * time.Minute)
	mustBeEmptyError("first empty list", jobs, err)
	jlWantRequests(t, s, "/list")

	// The list is back at 20m: entries were kept (no page read), and the
	// non-empty list clears the empty time.
	full()
	if jobs := jlOK(t)(fetch(20 * time.Minute)); len(jobs) != 2 {
		t.Errorf("list back: got %d jobs, want 2", len(jobs))
	}
	jlWantRequests(t, s, "/list")

	// Empty again from 30m. At 30m + 2h - 1s it still fails; the earlier
	// empty time (10m) was cleared, so it does not count.
	empty()
	jobs, err = fetch(30 * time.Minute)
	mustBeEmptyError("empty again", jobs, err)
	jobs, err = fetch(30*time.Minute + 2*time.Hour - time.Second)
	mustBeEmptyError("just before RefreshAfter", jobs, err)

	// Exactly RefreshAfter after it was first seen empty: (empty, nil).
	jobs = jlOK(t)(fetch(30*time.Minute + 2*time.Hour))
	if len(jobs) != 0 {
		t.Errorf("accepted empty list: got %d jobs, want 0", len(jobs))
	}

	// The entries were removed: when the jobs come back, both are read.
	full()
	jlOK(t)(fetch(3 * time.Hour))
	jlWantRequests(t, s, "/list", "/jobs/a", "/jobs/b")
}

// TestJSONLDFetch_EmptyListWithoutStoredJobs (R3): with no job entry (all
// entries are "no job here"), an empty list is an empty board at once.
func TestJSONLDFetch_EmptyListWithoutStoredJobs(t *testing.T) {
	s := newJLSite(t)
	s.handle("/jobs/gone", jlStatus(404))
	s.handle("/list", jlXML(jlURLSet(s.url("/jobs/gone"))))
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	if jobs := jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list"))); len(jobs) != 0 {
		t.Fatalf("got %d jobs, want 0", len(jobs))
	}

	s.handle("/list", jlXML(jlURLSet()))
	clock.t = clock.t.Add(time.Minute)
	jobs := jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
	if len(jobs) != 0 {
		t.Errorf("got %d jobs, want 0", len(jobs))
	}
}

// TestJSONLDFetch_NotFinishedErrorWording (S1): one wording, with the first
// failing page and why only when a page read failed in this fetch.
func TestJSONLDFetch_NotFinishedErrorWording(t *testing.T) {
	t.Run("budget only", func(t *testing.T) {
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c")
		slug := s.url("/list")
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir(), PagesPerFetch: 2}, &jlClock{jlStart})

		jobs, err := j.Fetch(context.Background(), slug)
		jlMustFail(t, jobs, err)
		if want := "jsonld " + slug + ": not finished: 2 of 3 job pages read"; err.Error() != want {
			t.Errorf("err =\n  %q\nwant\n  %q", err, want)
		}
	})

	t.Run("first failure named", func(t *testing.T) {
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c")
		s.handle("/jobs/b", jlStatus(500))
		s.handle("/jobs/c", jlStatus(403))
		slug := s.url("/list")
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

		jobs, err := j.Fetch(context.Background(), slug)
		jlMustFail(t, jobs, err)
		prefix := "jsonld " + slug + ": not finished: 1 of 3 job pages read; first failure: " + s.url("/jobs/b") + ": "
		if !strings.HasPrefix(err.Error(), prefix) {
			t.Errorf("err =\n  %q\nwant it to start with\n  %q", err, prefix)
		}
		if !strings.Contains(strings.TrimPrefix(err.Error(), prefix), "500") {
			t.Errorf("err = %q, want the reason (status 500) after the URL", err)
		}
		if strings.Contains(err.Error(), "/jobs/c") {
			t.Errorf("err = %q names a later failure; only the first one", err)
		}
	})
}

// TestJSONLDFetch_HTMLEntitiesInFields (S5): title, each office part and each
// department are HTML-unescaped, then trimmed. S10: an address given as an
// array uses its first element.
func TestJSONLDFetch_HTMLEntitiesInFields(t *testing.T) {
	s := newJLSite(t)
	s.handle("/jobs/a", jlHTML(jlJobPage(jlJSON(map[string]any{
		"@type":                "JobPosting",
		"title":                "  R&amp;D Engineer &#8211; GPU&nbsp;",
		"occupationalCategory": " Research &amp; Development ",
		"jobLocation": []any{
			map[string]any{"@type": "Place", "address": map[string]any{
				"addressLocality": "Saint-&Eacute;tienne", "addressRegion": "Auvergne-Rh&ocirc;ne-Alpes", "addressCountry": "France",
			}},
			// S10: the first address of an array.
			map[string]any{"@type": "Place", "address": []any{
				map[string]any{"addressLocality": "Utrecht", "addressCountry": "NL"},
				map[string]any{"addressLocality": "Leipzig", "addressCountry": "DE"},
			}},
		},
	}))))
	s.handle("/list", jlXML(jlURLSet(s.url("/jobs/a"))))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/list")))
	if len(jobs) != 1 {
		t.Fatalf("got %d jobs, want 1", len(jobs))
	}
	job := jobs[0]
	if want := "R&D Engineer – GPU"; job.Title != want {
		t.Errorf("Title = %q, want %q", job.Title, want)
	}
	if want := []string{"Research & Development"}; !slices.Equal(job.Departments, want) {
		t.Errorf("Departments = %q, want %q", job.Departments, want)
	}
	if want := []string{"Saint-Étienne, Auvergne-Rhône-Alpes, France", "Utrecht, NL"}; !slices.Equal(job.Offices, want) {
		t.Errorf("Offices = %q, want %q", job.Offices, want)
	}
}

// TestJSONLDFetch_ReadTimeInTheFutureIsOld (S6): when the clock went back, an
// entry read "later than now" is read again.
func TestJSONLDFetch_ReadTimeInTheFutureIsOld(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a")
	dir := t.TempDir()
	clock := &jlClock{jlStart.Add(10 * time.Hour)}
	jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))

	s.forget()
	clock.t = jlStart
	jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
	jlWantRequests(t, s, "/list", "/jobs/a")
}

// TestJSONLDFetch_CacheWrittenOnlyOnChange (S8): a fetch that changed nothing
// leaves the cache file as it was (time and content); a refresh writes it.
func TestJSONLDFetch_CacheWrittenOnlyOnChange(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	fetch := func() {
		t.Helper()
		jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))
	}
	fetch()

	// Set every cache file to an old time, so any write shows.
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	snapshot := map[string]string{}
	for _, name := range jlCacheFiles(t, dir) {
		p := filepath.Join(dir, name)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		snapshot[name] = string(data)
	}

	// Unchanged board, fresh entries.
	clock.t = jlStart.Add(time.Hour)
	fetch()
	files := jlCacheFiles(t, dir)
	if len(files) != len(snapshot) {
		t.Errorf("cache files = %q, want the same %d files", files, len(snapshot))
	}
	for _, name := range files {
		p := filepath.Join(dir, name)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(old) {
			t.Errorf("%s written by a fetch that changed nothing (mtime %v)", name, info.ModTime())
		}
		if data, _ := os.ReadFile(p); string(data) != snapshot[name] {
			t.Errorf("%s content changed by a fetch that changed nothing", name)
		}
	}

	// A day later both pages are refreshed: the file is written.
	clock.t = jlStart.Add(25 * time.Hour)
	fetch()
	written := false
	for _, name := range jlCacheFiles(t, dir) {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		written = written || !info.ModTime().Equal(old)
	}
	if !written {
		t.Error("cache file not written after pages were read again")
	}
}

// TestJSONLDFetch_TwoBoardsOnOneHost: the same sitemap with two filters is two
// boards; each keeps its own entries in the same cache folder.
func TestJSONLDFetch_TwoBoardsOnOneHost(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/sitemap.xml", "/jobs/a", "/jobs/b")
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	fetch := func(slug string) []Job {
		t.Helper()
		s.forget()
		return jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), slug))
	}
	all, onlyA := s.url("/sitemap.xml#/jobs/"), s.url("/sitemap.xml#/jobs/a")

	fetch(all)
	jlWantRequests(t, s, "/sitemap.xml", "/jobs/a", "/jobs/b")

	// Board 2 reads its own page; it does not use board 1's entry.
	if jobs := fetch(onlyA); len(jobs) != 1 {
		t.Errorf("board 2: got %d jobs, want 1", len(jobs))
	}
	jlWantRequests(t, s, "/sitemap.xml", "/jobs/a")

	// Board 2 did not remove board 1's entry for b.
	if jobs := fetch(all); len(jobs) != 2 {
		t.Errorf("board 1 again: got %d jobs, want 2", len(jobs))
	}
	jlWantRequests(t, s, "/sitemap.xml")
}

// TestJSONLDFetch_EditedCacheEntryIsMissing: an entry from a cache file of
// another version, with a zero read time, or holding a job without a title
// counts as missing (not as old): when the page then fails, the fetch fails.
// The file is written by a first client and edited as JSON, matching values
// rather than field names where possible.
func TestJSONLDFetch_EditedCacheEntryIsMissing(t *testing.T) {
	edits := map[string]func(t *testing.T, doc any) bool{
		"another version": func(t *testing.T, doc any) bool {
			top, ok := doc.(map[string]any)
			if !ok {
				return false
			}
			for k, v := range top {
				if strings.Contains(strings.ToLower(k), "version") {
					switch v.(type) {
					case string:
						top[k] = "999999"
					default:
						top[k] = 999999
					}
					return true
				}
			}
			return false
		},
		"zero read time": func(t *testing.T, doc any) bool {
			return jlEditStrings(doc, func(s string) (string, bool) {
				when, err := time.Parse(time.RFC3339Nano, s)
				if err != nil || !when.Equal(jlStart) {
					return s, false
				}
				return "0001-01-01T00:00:00Z", true
			})
		},
		"job without title": func(t *testing.T, doc any) bool {
			return jlEditStrings(doc, func(s string) (string, bool) {
				if s != "Job /jobs/a" {
					return s, false
				}
				return "", true
			})
		},
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			s := newJLSite(t)
			s.serveBoard("/list", "/jobs/a")
			dir := t.TempDir()
			clock := &jlClock{jlStart}
			jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))

			files := jlCacheFiles(t, dir)
			if len(files) != 1 {
				t.Fatalf("cache files = %q, want 1", files)
			}
			p := filepath.Join(dir, files[0])
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			var doc any
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Skipf("cache file is not JSON: %v", err)
			}
			if !edit(t, doc) {
				t.Skip("cache file has no field this edit can find by value")
			}
			if err := os.WriteFile(p, []byte(jlJSON(doc)), 0o600); err != nil {
				t.Fatal(err)
			}

			// One minute later the entry would be fresh; as a missing entry
			// it is read, and a failed read leaves the board unfinished.
			s.forget()
			s.handle("/jobs/a", jlStatus(500))
			clock.t = jlStart.Add(time.Minute)
			jobs, err := newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list"))
			jlMustFail(t, jobs, err)
			jlWantRequests(t, s, "/list", "/jobs/a")
		})
	}
}

// jlEditStrings walks a decoded JSON value and replaces strings for which
// change says so; it reports whether anything changed.
func jlEditStrings(v any, change func(string) (string, bool)) bool {
	changed := false
	switch v := v.(type) {
	case map[string]any:
		for k, child := range v {
			if s, ok := child.(string); ok {
				if ns, did := change(s); did {
					v[k] = ns
					changed = true
				}
				continue
			}
			changed = jlEditStrings(child, change) || changed
		}
	case []any:
		for i, child := range v {
			if s, ok := child.(string); ok {
				if ns, did := change(s); did {
					v[i] = ns
					changed = true
				}
				continue
			}
			changed = jlEditStrings(child, change) || changed
		}
	}
	return changed
}

// TestJSONLDFetch_CacheFolderNotWritable: progress that cannot be saved is a
// failed fetch, so the problem shows instead of re-reading pages each poll.
func TestJSONLDFetch_CacheFolderNotWritable(t *testing.T) {
	t.Run("read-only folder", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o755) })
		if f, err := os.CreateTemp(dir, "probe"); err == nil {
			f.Close()
			os.Remove(f.Name())
			t.Skip("folder is still writable (running as root?)")
		}
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a")
		jobs, err := newJL(s, 0, JSONLDConfig{CacheDir: dir}, &jlClock{jlStart}).Fetch(context.Background(), s.url("/list"))
		jlMustFail(t, jobs, err)
	})

	t.Run("folder path is a file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "not-a-folder")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a")
		jobs, err := newJL(s, 0, JSONLDConfig{CacheDir: filepath.Join(file, "cache")}, &jlClock{jlStart}).Fetch(context.Background(), s.url("/list"))
		jlMustFail(t, jobs, err)
	})
}

// TestJSONLDFetch_DeadlineSavesProgress: when the context deadline ends the
// page loop (here: during the pause), the pages read so far are saved.
func TestJSONLDFetch_DeadlineSavesProgress(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c")
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	j := newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock)
	j.pageDelay = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	jobs, err := j.Fetch(ctx, s.url("/list"))
	jlMustFail(t, jobs, err)
	jlWantRequests(t, s, "/list", "/jobs/a")

	// A new process reads only b and c.
	s.forget()
	clock.t = clock.t.Add(30 * time.Minute)
	if jobs := jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list"))); len(jobs) != 3 {
		t.Errorf("got %d jobs, want 3", len(jobs))
	}
	jlWantRequests(t, s, "/list", "/jobs/b", "/jobs/c")
}

// TestJSONLDFetch_ListItemWithOnlyID: a ListItem whose "item" is an object
// with only "@id" gives that URL.
func TestJSONLDFetch_ListItemWithOnlyID(t *testing.T) {
	s := newJLSite(t)
	s.handle("/jobs/1", jlHTML(jlJobPage(jlPosting("One"))))
	s.handle("/jobs/2", jlHTML(jlJobPage(jlPosting("Two"))))
	s.handle("/careers", jlHTML(jlItemListPage(map[string]any{
		"numberOfItems": 2,
		"itemListElement": []any{
			map[string]any{"@type": "ListItem", "position": 1, "item": map[string]any{"@id": "/jobs/1"}},
			map[string]any{"@type": "ListItem", "position": 2, "item": map[string]any{"@id": s.url("/jobs/2")}},
		},
	})))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/careers")))
	if want := []string{s.url("/jobs/1"), s.url("/jobs/2")}; !slices.Equal(jlIDs(jobs), want) {
		t.Errorf("SourceJobIDs = %q, want %q", jlIDs(jobs), want)
	}
	jlWantRequests(t, s, "/careers", "/jobs/1", "/jobs/2")
}

// TestJSONLDFetch_SitemapEncodingLabels (S9): UTF-8 in any case and ASCII
// are read; only other encodings fail.
func TestJSONLDFetch_SitemapEncodingLabels(t *testing.T) {
	for _, label := range []string{"utf-8", "UTF-8", "US-ASCII"} {
		t.Run(label, func(t *testing.T) {
			s := newJLSite(t)
			s.handle("/jobs/1", jlHTML(jlJobPage(jlPosting("One"))))
			s.handle("/list", jlXML(strings.Replace(jlURLSet(s.url("/jobs/1")), "UTF-8", label, 1)))
			j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

			if jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/list"))); len(jobs) != 1 {
				t.Errorf("got %d jobs, want 1", len(jobs))
			}
		})
	}
}

// TestJSONLDIsOnBoardHost: the host check behind "no request leaves the
// board's host": https only, no user info, host equal ignoring case (the port
// is part of the host).
func TestJSONLDIsOnBoardHost(t *testing.T) {
	mustParse := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		return u
	}
	cases := []struct {
		board, candidate string
		want             bool
	}{
		{"https://jobs.example.com/sitemap.xml", "https://jobs.example.com/jobs/1", true},
		{"https://jobs.example.com/sitemap.xml", "https://JOBS.Example.COM/jobs/1", true},
		{"https://Jobs.Example.com/sitemap.xml", "https://jobs.example.com/jobs/1", true},
		{"https://127.0.0.1:8443/list", "https://127.0.0.1:8443/jobs/1", true},
		{"https://127.0.0.1:8443/list", "https://127.0.0.1:8444/jobs/1", false},
		{"https://jobs.example.com/sitemap.xml", "https://jobs.example.com:443/jobs/1", false},
		{"https://jobs.example.com/sitemap.xml", "http://jobs.example.com/jobs/1", false},
		{"https://jobs.example.com/sitemap.xml", "ftp://jobs.example.com/jobs/1", false},
		{"https://jobs.example.com/sitemap.xml", "https://user@jobs.example.com/jobs/1", false},
		{"https://jobs.example.com/sitemap.xml", "https://user:pw@jobs.example.com/jobs/1", false},
		{"https://jobs.example.com/sitemap.xml", "https://www.example.com/jobs/1", false},
		{"https://jobs.example.com/sitemap.xml", "https://jobs.example.com.example.org/jobs/1", false},
	}
	for _, tc := range cases {
		if got := isOnBoardHost(mustParse(tc.board), mustParse(tc.candidate)); got != tc.want {
			t.Errorf("isOnBoardHost(%q, %q) = %v, want %v", tc.board, tc.candidate, got, tc.want)
		}
	}
}
