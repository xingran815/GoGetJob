package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// These tests are written from the issue (#23) and its contract, not from
// the code. Every fake site is an httptest TLS server: the client must work
// with the *http.Client it is given, and the slug is server.URL + path.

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
//
// Requests for /robots.txt are counted on their own (robotsHits): the
// client asks for it before it reads two or more pages (#31), and the
// tests that name the list and page requests do not care.
type jlSite struct {
	server *httptest.Server

	mu          sync.Mutex
	routes      map[string]http.HandlerFunc
	requests    []string    // request URIs, in order
	times       []time.Time // when each request arrived
	robotsHits  int         // requests for /robots.txt; they are not in requests and times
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
	if r.URL.RequestURI() == "/robots.txt" {
		s.robotsHits++
	} else {
		s.requests = append(s.requests, r.URL.RequestURI())
		s.times = append(s.times, time.Now())
	}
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

// robotsRequests is how many requests for /robots.txt the site got.
func (s *jlSite) robotsRequests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.robotsHits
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

// jlListItem is a ListItem of an ItemList, with the url.
func jlListItem(position int, itemURL string) map[string]any {
	return map[string]any{"@type": "ListItem", "position": position, "url": itemURL}
}

// jlChildSitemaps registers n empty child sitemaps on the site and returns
// their URLs.
func jlChildSitemaps(s *jlSite, n int) []string {
	children := make([]string, n)
	for i := range children {
		path := fmt.Sprintf("/sitemap-%d.xml", i)
		children[i] = s.url(path)
		s.handle(path, jlXML(jlURLSet()))
	}
	return children
}

// jlFetchPages serves one job page per body (at /jobs/0, /jobs/1, ...),
// lists them in a sitemap, and returns the jobs a new client reads.
func jlFetchPages(t *testing.T, pages ...string) []Job {
	t.Helper()
	s := newJLSite(t)
	urls := make([]string, len(pages))
	for i, page := range pages {
		path := fmt.Sprintf("/jobs/%d", i)
		urls[i] = s.url(path)
		s.handle(path, jlHTML(page))
	}
	s.handle("/list", jlXML(jlURLSet(urls...)))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
	return jlOK(t)(j.Fetch(context.Background(), s.url("/list")))
}

// jlFetchAt moves the clock to jlStart+at, clears the request log, and
// fetches /list with a new client (a new process) on the cache folder dir.
func jlFetchAt(s *jlSite, dir string, clock *jlClock, cfg JSONLDConfig, at time.Duration) ([]Job, error) {
	s.forget()
	clock.t = jlStart.Add(at)
	cfg.CacheDir = dir
	return newJL(s, 0, cfg, clock).Fetch(context.Background(), s.url("/list"))
}

// jlLog collects what the standard logger writes during one test.
type jlLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *jlLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *jlLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// jlCaptureLog sends the standard logger's output to a jlLog until the
// test ends.
func jlCaptureLog(t *testing.T) *jlLog {
	captured := &jlLog{}
	previous := log.Writer()
	log.SetOutput(captured)
	t.Cleanup(func() { log.SetOutput(previous) })
	return captured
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

// jlCacheText returns the text of the only cache file in dir.
func jlCacheText(t *testing.T, dir string) string {
	t.Helper()
	files := jlCacheFiles(t, dir)
	if len(files) != 1 {
		t.Fatalf("cache files = %q, want 1", files)
	}
	data, err := os.ReadFile(filepath.Join(dir, files[0]))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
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
	// A board of 200 pages with a 1 s pause needs more than the poll's
	// normal fetch timeout, so the client names its own deadline.
	if got := NewJSONLD(nil, 0, JSONLDConfig{}).FetchTimeout(); got != 5*time.Minute {
		t.Errorf("FetchTimeout() = %v, want 5m", got)
	}
}

func TestJSONLDDefaults(t *testing.T) {
	if DefaultJSONLDRefreshAfter != 24*time.Hour {
		t.Errorf("DefaultJSONLDRefreshAfter = %v, want 24h", DefaultJSONLDRefreshAfter)
	}
	if DefaultJSONLDPagesPerFetch != 200 {
		t.Errorf("DefaultJSONLDPagesPerFetch = %d, want 200", DefaultJSONLDPagesPerFetch)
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
		"https://xn--jbs-sna.example.com/sitemap.xml", // F13: the xn-- form of a non-ASCII host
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
		// F13: hidden characters anywhere, and a host that is not ASCII.
		"control character in the filter":    "https://jobs.example.com/sitemap.xml#/job/\x1b",
		"U+202E in the filter":               "https://jobs.example.com/sitemap.xml#/job/\u202e",
		"zero-width space in the path":       "https://jobs.example.com/site\u200bmap.xml",
		"non-ASCII host":                     "https://jöbs.example.com/sitemap.xml",
		"percent-encoded non-ASCII host":     "https://j%C3%B6bs.example.com/sitemap.xml",
		"Unicode letter that folds to ASCII": "https://job\u017f.example.com/sitemap.xml",
	}
	for name, slug := range bad {
		if err := j.CheckSlug(slug); err == nil {
			t.Errorf("%s: CheckSlug(%q) = nil, want an error", name, slug)
		}
	}
	if err := j.CheckSlug("https://jöbs.example.com/sitemap.xml"); err == nil || !strings.Contains(err.Error(), "xn--") {
		t.Errorf("non-ASCII host: err = %v, want it to ask for the xn-- form", err)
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
	children := jlChildSitemaps(s, 20)
	// The last child lists one job: a new board with an empty list waits (F1).
	s.handle("/sitemap-19.xml", jlXML(jlURLSet(s.url("/jobs/1"))))
	s.handle("/jobs/1", jlHTML(jlJobPage(jlPosting("One"))))
	s.handle("/sitemap.xml", jlXML(jlSitemapIndex(children...)))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs, err := j.Fetch(context.Background(), s.url("/sitemap.xml"))
	if err != nil {
		t.Fatalf("20 children is the limit, not above it: %v", err)
	}
	if len(jobs) != 1 {
		t.Errorf("got %d jobs, want 1", len(jobs))
	}
	if n := s.hits(); n != 22 {
		t.Errorf("requests = %d, want 22 (index + 20 children + 1 job page)", n)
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
		// R2 needs at least one URL; with none, R3 applies: an empty list
		// (of a new board: believed after RefreshAfter, F1).
		s := newJLSite(t)
		s.handle("/sitemap.xml", jlXML(jlURLSet()))
		cfg := JSONLDConfig{CacheDir: t.TempDir(), RefreshAfter: 2 * time.Hour}
		slug := s.url("/sitemap.xml#/job/")

		jobs, err := newJL(s, 0, cfg, &jlClock{jlStart}).Fetch(context.Background(), slug)
		jlMustFail(t, jobs, err)
		if err != nil && !strings.Contains(err.Error(), "list is empty") {
			t.Errorf("err = %q, want the empty-list error, not a filter error", err)
		}
		jobs = jlOK(t)(newJL(s, 0, cfg, &jlClock{jlStart.Add(2 * time.Hour)}).Fetch(context.Background(), slug))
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

// TestJSONLDFetch_EmptyBoard (F1): a new board has no cache file, which
// cannot tell a new board from a lost cache. So its empty list fails until
// it stayed empty for RefreshAfter; from then on the cache is known and
// empty, and an empty list is (empty, nil) at once.
func TestJSONLDFetch_EmptyBoard(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"empty urlset":   jlXML(jlURLSet()),
		"empty ItemList": jlHTML(jlItemListPage(map[string]any{"numberOfItems": 0, "itemListElement": []any{}})),
	}
	for name, list := range cases {
		t.Run(name, func(t *testing.T) {
			s := newJLSite(t)
			s.handle("/list", list)
			dir := t.TempDir()
			clock := &jlClock{jlStart}
			cfg := JSONLDConfig{RefreshAfter: 2 * time.Hour}

			jobs, err := jlFetchAt(s, dir, clock, cfg, 0)
			jlMustFail(t, jobs, err)
			if err != nil && !strings.Contains(err.Error(), "list is empty") {
				t.Errorf("new board: err = %q, want it to contain %q", err, "list is empty")
			}
			jlWantRequests(t, s, "/list")

			for _, at := range []time.Duration{2 * time.Hour, 2*time.Hour + time.Minute} {
				jobs, err := jlFetchAt(s, dir, clock, cfg, at)
				if err != nil {
					t.Fatalf("at %v: an empty board is (empty, nil), got error: %v", at, err)
				}
				if jobs == nil || len(jobs) != 0 {
					t.Errorf("at %v: got %v, want an empty, non-nil slice", at, jobs)
				}
				jlWantRequests(t, s, "/list")
			}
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
		"itemListElement": []any{jlListItem(1, "/jobs/1")},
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
		{name: "404", setup: func(s, _ *jlSite) { s.handle("/list", jlStatus(404)) }, wantIs: ErrNotFound, wantContains: "status 404"},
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
				"numberOfItems":   1,
				"itemListElement": []any{jlListItem(1, "/jobs/1"), jlListItem(2, "/jobs/2")},
			})))
		}},
		{name: "numberOfItems not a number", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"numberOfItems":   "many",
				"itemListElement": []any{jlListItem(1, "/jobs/1")},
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
				"itemListElement": []any{jlListItem(1, withUserInfo(s.url("/jobs/1")))},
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
				"numberOfItems":   3,
				"itemListElement": []any{jlListItem(1, "/jobs/1"), jlListItem(2, "/jobs/2")},
			})))
		}},
		{name: "ListItem without URL", setup: func(s, _ *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"itemListElement": []any{jlListItem(1, "/jobs/1"), map[string]any{"@type": "ListItem", "position": 2, "name": "No URL"}},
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
				"itemListElement": []any{jlListItem(1, other.url("/jobs/2"))},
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
			s.handle("/list", jlXML(jlSitemapIndex(jlChildSitemaps(s, 21)...)))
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
	// 5000 is the limit, not above it: the fetch reads the first 200 pages
	// and says how far it is, instead of refusing the list.
	s := newJLSite(t)
	urls := make([]string, 5000)
	for i := range urls {
		p := fmt.Sprintf("/jobs/%d", i)
		urls[i] = s.url(p)
		if i < 210 {
			s.handle(p, jlHTML(jlJobPage(jlPosting("Job "+p))))
		}
	}
	s.handle("/list", jlXML(jlURLSet(urls...)))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs, err := j.Fetch(context.Background(), s.url("/list"))
	jlMustFail(t, jobs, err)
	if !strings.Contains(err.Error(), "200 of 5000 job pages") {
		t.Errorf("err = %q, want it to contain %q", err, "200 of 5000 job pages")
	}
}

// TestJSONLDFetch_TooManyListedURLs (F10): the list and its child sitemaps
// may hold at most 50,000 <loc> entries together, counted before the
// filter; the fetch fails as soon as a decoded document passes it, and no
// further child is requested.
func TestJSONLDFetch_TooManyListedURLs(t *testing.T) {
	if jsonLDMaxListedURLs != 50000 {
		t.Fatalf("jsonLDMaxListedURLs = %d, want 50000", jsonLDMaxListedURLs)
	}
	// otherURLs are n URLs that the filter "#/jobs/" drops.
	otherURLs := func(s *jlSite, n int) []string {
		urls := make([]string, n)
		for i := range urls {
			urls[i] = s.url(fmt.Sprintf("/about/%d", i))
		}
		return urls
	}
	newSite := func(t *testing.T) *jlSite {
		s := newJLSite(t)
		s.handle("/jobs/1", jlHTML(jlJobPage(jlPosting("One"))))
		return s
	}

	t.Run("50,000 in one sitemap is allowed", func(t *testing.T) {
		s := newSite(t)
		s.handle("/list", jlXML(jlURLSet(append(otherURLs(s, 49999), s.url("/jobs/1"))...)))
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
		if jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/list#/jobs/"))); len(jobs) != 1 {
			t.Errorf("got %d jobs, want 1", len(jobs))
		}
	})

	t.Run("50,001 in one sitemap fails", func(t *testing.T) {
		s := newSite(t)
		s.handle("/list", jlXML(jlURLSet(append(otherURLs(s, 50000), s.url("/jobs/1"))...)))
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
		jobs, err := j.Fetch(context.Background(), s.url("/list#/jobs/"))
		jlMustFail(t, jobs, err)
		if err != nil && !strings.Contains(err.Error(), "more than 50000") {
			t.Errorf("err = %q, want it to say %q", err, "more than 50000")
		}
		jlWantRequests(t, s, "/list")
	})

	t.Run("50,001 over two child sitemaps fails before the third", func(t *testing.T) {
		s := newSite(t)
		s.handle("/child-0.xml", jlXML(jlURLSet(otherURLs(s, 30000)...)))
		s.handle("/child-1.xml", jlXML(jlURLSet(append(otherURLs(s, 20000), s.url("/jobs/1"))...)))
		s.handle("/child-2.xml", jlXML(jlURLSet(s.url("/jobs/1"))))
		s.handle("/list", jlXML(jlSitemapIndex(s.url("/child-0.xml"), s.url("/child-1.xml"), s.url("/child-2.xml"))))
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
		jobs, err := j.Fetch(context.Background(), s.url("/list#/jobs/"))
		jlMustFail(t, jobs, err)
		if err != nil && !strings.Contains(err.Error(), "more than 50000") {
			t.Errorf("err = %q, want it to say %q", err, "more than 50000")
		}
		jlWantRequests(t, s, "/list", "/child-0.xml", "/child-1.xml")
	})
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

func TestJSONLDFetch_DefaultBudgetIs200(t *testing.T) {
	s := newJLSite(t)
	paths := make([]string, 201)
	for i := range paths {
		paths[i] = fmt.Sprintf("/jobs/%d", i)
	}
	s.serveBoard("/sitemap.xml", paths...)
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs, err := j.Fetch(context.Background(), s.url("/sitemap.xml"))
	jlMustFail(t, jobs, err)
	if !strings.Contains(err.Error(), "200 of 201 job pages") {
		t.Errorf("err = %q, want it to contain %q", err, "200 of 201 job pages")
	}
	if n := s.hits(); n != 201 {
		t.Errorf("requests = %d, want 201 (list + 200 pages)", n)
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

// jlCacheDamages are the ways a cache file can be lost: each one turns
// every file in the cache folder dir into an unknown cache.
var jlCacheDamages = map[string]func(t *testing.T, dir string){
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
	"another version": func(t *testing.T, dir string) {
		for _, name := range jlCacheFiles(t, dir) {
			path := filepath.Join(dir, name)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var file map[string]any
			if err := json.Unmarshal(data, &file); err != nil {
				t.Fatal(err)
			}
			file["version"] = 1
			if err := os.WriteFile(path, []byte(jlJSON(file)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	},
}

func TestJSONLDFetch_LostOrBrokenCacheIsEmpty(t *testing.T) {
	// A lost or unreadable cache file is an empty cache: with a budget
	// below the board size the fetch fails; it never returns part of it.
	for name, breakCache := range jlCacheDamages {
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
	fetch := func(at time.Duration) ([]Job, error) { return jlFetchAt(s, dir, clock, cfg, at) }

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

// TestJSONLDFetch_EntriesThatLeftTheListAreDropped (F5): an entry whose URL
// left the list is not returned, but kept until it is old: a list that is
// short for one poll does not cost every page again. Then it is dropped.
func TestJSONLDFetch_EntriesThatLeftTheListAreDropped(t *testing.T) {
	s := newJLSite(t)
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	fetch := func(at time.Duration) []Job {
		t.Helper()
		return jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, at))
	}

	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	fetch(0)

	s.serveBoard("/list", "/jobs/a")
	if jobs := fetch(10 * time.Minute); len(jobs) != 1 {
		t.Errorf("b left: got %d jobs, want 1", len(jobs))
	}
	jlWantRequests(t, s, "/list")

	// b comes back the next poll: its entry was kept, no page is read.
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	if jobs := fetch(20 * time.Minute); len(jobs) != 2 {
		t.Errorf("b back: got %d jobs, want 2", len(jobs))
	}
	jlWantRequests(t, s, "/list")

	// b leaves again; once its entry is old (default RefreshAfter 24h) it
	// is dropped from the file, and read again when b comes back.
	s.serveBoard("/list", "/jobs/a")
	fetch(30 * time.Minute)
	if !strings.Contains(jlCacheText(t, dir), s.url("/jobs/b")) {
		t.Errorf("b's entry dropped while it is fresh")
	}
	fetch(25 * time.Hour)
	if strings.Contains(jlCacheText(t, dir), s.url("/jobs/b")) {
		t.Errorf("b's entry kept after it got old")
	}
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	fetch(25*time.Hour + time.Minute)
	jlWantRequests(t, s, "/list", "/jobs/b")
}

// TestJSONLDFetch_FailureCountThatLeftTheListIsDropped (F5): an entry that
// only counts failures (F3) is dropped as soon as its URL leaves the list.
func TestJSONLDFetch_FailureCountThatLeftTheListIsDropped(t *testing.T) {
	s := newJLSite(t)
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	s.serveBoard("/list", "/jobs/a", "/jobs/bad")
	s.handle("/jobs/bad", jlStatus(500))
	jobs, err := jlFetchAt(s, dir, clock, JSONLDConfig{}, 0)
	jlMustFail(t, jobs, err)
	if !strings.Contains(jlCacheText(t, dir), s.url("/jobs/bad")) {
		t.Fatalf("no failure count stored for the failed page")
	}

	s.serveBoard("/list", "/jobs/a")
	jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, time.Minute))
	if strings.Contains(jlCacheText(t, dir), s.url("/jobs/bad")) {
		t.Errorf("failure count kept after its URL left the list")
	}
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
	pages := make([]string, len(cases))
	for i, tc := range cases {
		pages[i] = jlJobPage(jlJSON(map[string]any{"@type": "JobPosting", "title": "T", "datePosted": tc.datePosted}))
	}

	jobs := jlFetchPages(t, pages...)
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
	pages := make([]string, len(cases))
	for i, tc := range cases {
		pages[i] = tc.page
	}

	jobs := jlFetchPages(t, pages...)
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
				return jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, at))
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
		return jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, at))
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
	fetch := func(at time.Duration) ([]Job, error) { return jlFetchAt(s, dir, clock, cfg, at) }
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

// TestJSONLDFetch_EmptyListWithUnknownCache (F1): a lost, broken or
// other-version cache file cannot tell whether the poller stored jobs of
// the board, so an empty list waits RefreshAfter, as with stored jobs.
func TestJSONLDFetch_EmptyListWithUnknownCache(t *testing.T) {
	for name, breakCache := range jlCacheDamages {
		t.Run(name, func(t *testing.T) {
			s := newJLSite(t)
			dir := t.TempDir()
			clock := &jlClock{jlStart}
			cfg := JSONLDConfig{RefreshAfter: 2 * time.Hour}
			s.serveBoard("/list", "/jobs/a", "/jobs/b")
			jlOK(t)(jlFetchAt(s, dir, clock, cfg, 0))

			breakCache(t, dir)
			s.handle("/list", jlXML(jlURLSet()))
			jobs, err := jlFetchAt(s, dir, clock, cfg, 10*time.Minute)
			jlMustFail(t, jobs, err)
			if err != nil && !strings.Contains(err.Error(), "list is empty") {
				t.Errorf("err = %q, want it to contain %q", err, "list is empty")
			}

			// Still empty after RefreshAfter: believed.
			if jobs := jlOK(t)(jlFetchAt(s, dir, clock, cfg, 10*time.Minute+2*time.Hour)); len(jobs) != 0 {
				t.Errorf("accepted empty list: got %d jobs, want 0", len(jobs))
			}
		})
	}
}

// TestJSONLDFetch_FilterMatchesNothingWithStoredJobs (F2): when the board's
// last job leaves, the list may still hold other URLs that the filter drops.
// With stored jobs this is treated like an empty list (believed after
// RefreshAfter); without one it stays the filter error (a typo in a slug).
func TestJSONLDFetch_FilterMatchesNothingWithStoredJobs(t *testing.T) {
	s := newJLSite(t)
	cfg := JSONLDConfig{CacheDir: t.TempDir(), RefreshAfter: 2 * time.Hour}
	slug := s.url("/sitemap.xml#/jobs/")
	fetch := func(at time.Duration) ([]Job, error) {
		s.forget()
		return newJL(s, 0, cfg, &jlClock{jlStart.Add(at)}).Fetch(context.Background(), slug)
	}
	s.serveBoard("/sitemap.xml", "/jobs/a", "/about")
	if jobs := jlOK(t)(fetch(0)); len(jobs) != 1 {
		t.Fatalf("got %d jobs, want 1", len(jobs))
	}

	// The last job left; only /about is listed.
	s.serveBoard("/sitemap.xml", "/about")
	jobs, err := fetch(10 * time.Minute)
	jlMustFail(t, jobs, err)
	if err != nil && !strings.Contains(err.Error(), "believed if still empty at") {
		t.Errorf("err = %q, want it to say when the empty board is believed", err)
	}
	jlWantRequests(t, s, "/sitemap.xml")

	// Still so after RefreshAfter: believed, the job is delisted.
	if jobs := jlOK(t)(fetch(10*time.Minute + 2*time.Hour)); len(jobs) != 0 {
		t.Errorf("believed: got %d jobs, want 0", len(jobs))
	}

	// No stored job now, but the board is known: it stays empty, no error.
	if jobs := jlOK(t)(fetch(3 * time.Hour)); len(jobs) != 0 {
		t.Errorf("known empty board: got %d jobs, want 0", len(jobs))
	}

	// Lost cache file: the board is unknown again, so the filter error.
	if err := os.RemoveAll(cfg.CacheDir); err != nil {
		t.Fatal(err)
	}
	jobs, err = fetch(4 * time.Hour)
	jlMustFail(t, jobs, err)
	if err != nil && !strings.Contains(err.Error(), "filter matches 0 of 1 urls") {
		t.Errorf("unknown board: err = %q, want it to contain %q", err, "filter matches 0 of 1 urls")
	}
}

// TestJSONLDFetch_PageThatAlwaysFailsBecomesNoJob (F3): a page that was
// never read and fails jsonLDFailuresBeforeNoJob reads in a row (one per
// fetch) is stored as "no job here", so the board can finish without it.
func TestJSONLDFetch_PageThatAlwaysFailsBecomesNoJob(t *testing.T) {
	if jsonLDFailuresBeforeNoJob != 3 {
		t.Fatalf("jsonLDFailuresBeforeNoJob = %d, want 3", jsonLDFailuresBeforeNoJob)
	}
	captured := jlCaptureLog(t)
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/bad")
	s.handle("/jobs/bad", jlHTML(jlJobPage(`{"@context":"https://schema.org","@type":"JobPosting","description":"<p>No title</p>"}`)))
	dir := t.TempDir()
	clock := &jlClock{jlStart}

	for poll := 1; poll <= 2; poll++ {
		jobs, err := jlFetchAt(s, dir, clock, JSONLDConfig{}, time.Duration(poll)*time.Minute)
		jlMustFail(t, jobs, err)
		if err != nil && !strings.Contains(err.Error(), "1 of 2 job pages") {
			t.Errorf("poll %d: err = %q, want it to contain %q", poll, err, "1 of 2 job pages")
		}
	}
	if strings.Contains(captured.String(), "/jobs/bad") {
		t.Errorf("logged before the third failure:\n%s", captured)
	}

	jobs := jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 3*time.Minute))
	if want := []string{"Job /jobs/a"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("poll 3: titles = %q, want %q", jlTitles(jobs), want)
	}
	logged := captured.String()
	for _, want := range []string{s.url("/list"), s.url("/jobs/bad"), "without a title"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log = %q, want it to name %q", logged, want)
		}
	}

	// Now a fresh "no job here" entry: not read again soon.
	jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 4*time.Minute))
	jlWantRequests(t, s, "/list")
}

// TestJSONLDFetch_NeverTriedPagesBeforeRepeatFailures (F3): pages with no
// entry come first, then pages that failed before (fewest failures first,
// then list order), then old entries.
func TestJSONLDFetch_NeverTriedPagesBeforeRepeatFailures(t *testing.T) {
	s := newJLSite(t)
	s.handle("/jobs/p", jlStatus(500))
	s.handle("/jobs/q", jlStatus(500))
	s.handle("/jobs/new", jlHTML(jlJobPage(jlPosting("New"))))
	list := func(paths ...string) {
		urls := make([]string, len(paths))
		for i, p := range paths {
			urls[i] = s.url(p)
		}
		s.handle("/list", jlXML(jlURLSet(urls...)))
	}
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	cfg := JSONLDConfig{PagesPerFetch: 1}
	pollReads := func(poll int, want string) {
		t.Helper()
		jlFetchAt(s, dir, clock, cfg, time.Duration(poll)*time.Minute)
		jlWantRequests(t, s, "/list", want)
	}

	list("/jobs/p", "/jobs/q")
	pollReads(1, "/jobs/p") // p: 1 failure
	pollReads(2, "/jobs/q") // never tried before p again; q: 1 failure
	pollReads(3, "/jobs/p") // both 1 failure: list order; p: 2 failures
	pollReads(4, "/jobs/q") // fewest failures first; q: 2 failures
	list("/jobs/p", "/jobs/q", "/jobs/new")
	pollReads(5, "/jobs/new") // never tried first, though last in the list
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
		prefix := "jsonld " + slug + ": not finished: 1 of 3 job pages read; 2 of 3 page reads failed, first: " + s.url("/jobs/b") + ": "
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

	t.Run("stopped by the fetch deadline", func(t *testing.T) {
		// F4: the pause before page b would pass the deadline.
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c")
		slug := s.url("/list")
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
		j.pageDelay = time.Hour
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		jobs, err := j.Fetch(ctx, slug)
		jlMustFail(t, jobs, err)
		if want := "jsonld " + slug + ": not finished: stopped by the fetch deadline after 1 of 3 job pages"; err.Error() != want {
			t.Errorf("err =\n  %q\nwant\n  %q", err, want)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		// The answer that came with the cancel is not trusted: 0 pages.
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a", "/jobs/b")
		slug := s.url("/list")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.handle("/jobs/a", func(w http.ResponseWriter, r *http.Request) {
			jlHTML(jlJobPage(jlPosting("A")))(w, r)
			cancel()
		})
		j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

		jobs, err := j.Fetch(ctx, slug)
		jlMustFail(t, jobs, err)
		if want := "jsonld " + slug + ": not finished: cancelled after 0 of 2 job pages: context canceled"; err.Error() != want {
			t.Errorf("err =\n  %q\nwant\n  %q", err, want)
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want errors.Is context.Canceled", err)
		}
	})
}

// TestJSONLDFetch_HTMLEntitiesInFields (S5): title, each office part and each
// department are HTML-unescaped, then trimmed. S10: an address given as an
// array uses its first element.
func TestJSONLDFetch_HTMLEntitiesInFields(t *testing.T) {
	jobs := jlFetchPages(t, jlJobPage(jlJSON(map[string]any{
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
	})))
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

// TestJSONLDFetch_HiddenCharactersRemoved (F11): control characters (a
// terminal escape) and format characters (U+202E, zero-width space) are
// removed from every text field; a tab becomes a space; the description
// keeps its lines.
func TestJSONLDFetch_HiddenCharactersRemoved(t *testing.T) {
	jobs := jlFetchPages(t,
		jlJobPage(jlJSON(map[string]any{
			"@type":                "JobPosting",
			"title":                "\x1b[31mGPU\u202e Engineer\u200b",
			"description":          "<p>Line one\x1b[0m</p><p>Line\u202e two</p>",
			"occupationalCategory": "Research\u200b & Development",
			"employmentType":       "FULL\x07_TIME",
			"jobLocation":          map[string]any{"address": map[string]any{"addressLocality": "Leip\u202ezig", "addressCountry": "DE"}},
		})),
		jlJobPage(jlJSON(map[string]any{"@type": "JobPosting", "title": "&#x202E;Senior\tEngineer"})),
	)
	if len(jobs) != 2 {
		t.Fatalf("got %d jobs, want 2", len(jobs))
	}
	job := jobs[0]
	if want := "[31mGPU Engineer"; job.Title != want {
		t.Errorf("Title = %q, want %q", job.Title, want)
	}
	if want := "Line one[0m\nLine two"; job.Description != want {
		t.Errorf("Description = %q, want %q", job.Description, want)
	}
	if want := []string{"Research & Development"}; !slices.Equal(job.Departments, want) {
		t.Errorf("Departments = %q, want %q", job.Departments, want)
	}
	if want := "FULL_TIME"; job.EmploymentType != want {
		t.Errorf("EmploymentType = %q, want %q", job.EmploymentType, want)
	}
	if want := []string{"Leipzig, DE"}; !slices.Equal(job.Offices, want) || job.Location != "Leipzig, DE" {
		t.Errorf("Offices = %q, Location = %q, want %q", job.Offices, job.Location, want)
	}
	if want := "Senior Engineer"; jobs[1].Title != want {
		t.Errorf("Title from HTML entities = %q, want %q", jobs[1].Title, want)
	}
}

// TestJSONLDFetch_LongTextsAreCut (F11): each field has a limit in
// runes; a cut text ends with "…" and stays valid UTF-8.
func TestJSONLDFetch_LongTextsAreCut(t *testing.T) {
	offices := make([]any, 5)
	for i := range offices {
		offices[i] = map[string]any{"address": map[string]any{"addressLocality": fmt.Sprintf("%d%s", i, strings.Repeat("ö", 400))}}
	}
	jobs := jlFetchPages(t, jlJobPage(jlJSON(map[string]any{
		"@type":                "JobPosting",
		"title":                strings.Repeat("é", 400),
		"description":          "<p>" + strings.Repeat("a", 100_050) + "</p>",
		"occupationalCategory": strings.Repeat("x", 400),
		"employmentType":       strings.Repeat("y", 150),
		"jobLocation":          offices,
	})))
	if len(jobs) != 1 {
		t.Fatalf("got %d jobs, want 1", len(jobs))
	}
	job := jobs[0]
	fields := []struct {
		name     string
		text     string
		maxRunes int
	}{
		{"Title", job.Title, 300},
		{"Description", job.Description, 100_000},
		{"Department", job.Departments[0], 300},
		{"EmploymentType", job.EmploymentType, 100},
		{"Office", job.Offices[0], 300},
		{"Location", job.Location, 1000},
	}
	for _, field := range fields {
		if n := utf8.RuneCountInString(field.text); n != field.maxRunes {
			t.Errorf("%s has %d runes, want %d", field.name, n, field.maxRunes)
		}
		if !strings.HasSuffix(field.text, "…") || !utf8.ValidString(field.text) {
			t.Errorf("%s = %.40q...%q, want valid UTF-8 ending with …", field.name, field.text, field.text[max(0, len(field.text)-8):])
		}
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
// page loop (here: the pause would pass it), the pages read so far are saved.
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
	if err != nil && !strings.Contains(err.Error(), "stopped by the fetch deadline after 1 of 3 job pages") {
		t.Errorf("err = %q, want it to contain %q", err, "stopped by the fetch deadline after 1 of 3 job pages")
	}
	jlWantRequests(t, s, "/list", "/jobs/a")

	// A new process reads only b and c.
	s.forget()
	clock.t = clock.t.Add(30 * time.Minute)
	if jobs := jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list"))); len(jobs) != 3 {
		t.Errorf("got %d jobs, want 3", len(jobs))
	}
	jlWantRequests(t, s, "/list", "/jobs/b", "/jobs/c")
}

// newJLWithTimeout is newJL with a client whose Timeout (for one request)
// is timeout.
func newJLWithTimeout(s *jlSite, timeout time.Duration, cfg JSONLDConfig, clock *jlClock) *JSONLD {
	client := *s.server.Client()
	client.Timeout = timeout
	j := NewJSONLD(&client, 0, cfg)
	j.pageDelay = 0
	j.now = clock.now
	return j
}

// TestJSONLDFetch_StopWithACompleteCache (F4): when the page loop stops
// early (the deadline, a cancel) but every listed page has an entry, the
// old entries give the whole board, as after a 429.
func TestJSONLDFetch_StopWithACompleteCache(t *testing.T) {
	setup := func(t *testing.T) (*jlSite, string, *jlClock) {
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a", "/jobs/b")
		dir := t.TempDir()
		clock := &jlClock{jlStart}
		jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 0))
		s.handle("/jobs/a", jlHTML(jlJobPage(jlPosting("A v2"))))
		clock.t = jlStart.Add(25 * time.Hour) // both entries are old
		s.forget()
		return s, dir, clock
	}
	wantOldTitles := func(t *testing.T, jobs []Job) {
		t.Helper()
		if want := []string{"Job /jobs/a", "Job /jobs/b"}; !slices.Equal(jlTitles(jobs), want) {
			t.Errorf("titles = %q, want the old entries %q", jlTitles(jobs), want)
		}
	}

	t.Run("cancelled while a page is read", func(t *testing.T) {
		s, dir, clock := setup(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.handle("/jobs/a", func(w http.ResponseWriter, r *http.Request) {
			jlHTML(jlJobPage(jlPosting("A v2")))(w, r)
			cancel()
		})

		// The answer that came with the cancel is not trusted.
		wantOldTitles(t, jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(ctx, s.url("/list"))))
	})

	t.Run("deadline closer than one more page", func(t *testing.T) {
		s, dir, clock := setup(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		j := newJLWithTimeout(s, time.Minute, JSONLDConfig{CacheDir: dir}, clock)
		wantOldTitles(t, jlOK(t)(j.Fetch(ctx, s.url("/list"))))
		jlWantRequests(t, s, "/list")
	})
}

// TestJSONLDFetch_NoPageStartedTooCloseToTheDeadline (F4): a page that may
// take the client's whole Timeout (plus the pause) is not started when the
// deadline is closer: it would be cut off and wasted.
func TestJSONLDFetch_NoPageStartedTooCloseToTheDeadline(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	slug := s.url("/list")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	j := newJLWithTimeout(s, time.Minute, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs, err := j.Fetch(ctx, slug)
	jlMustFail(t, jobs, err)
	if want := "jsonld " + slug + ": not finished: stopped by the fetch deadline after 0 of 2 job pages"; err != nil && err.Error() != want {
		t.Errorf("err =\n  %q\nwant\n  %q", err, want)
	}
	jlWantRequests(t, s, "/list")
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

// TestJSONLDFetch_RelativeURLsAfterAListRedirect (F6): relative URLs of the
// list resolve against the page actually reached, not against the slug:
// /careers/ → 302 /en/jobs/ with item "1" is /en/jobs/1.
func TestJSONLDFetch_RelativeURLsAfterAListRedirect(t *testing.T) {
	s := newJLSite(t)
	s.handle("/careers/", jlRedirect("/en/jobs/"))
	s.handle("/en/jobs/", jlHTML(jlItemListPage(map[string]any{
		"itemListElement": []any{jlListItem(1, "1")},
	})))
	s.handle("/en/jobs/1", jlHTML(jlJobPage(jlPosting("One"))))
	s.handle("/careers/1", jlHTML(jlJobPage(jlPosting("Wrong page"))))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/careers/")))
	if want := []string{s.url("/en/jobs/1")}; !slices.Equal(jlIDs(jobs), want) {
		t.Errorf("SourceJobIDs = %q, want %q", jlIDs(jobs), want)
	}
	jlWantRequests(t, s, "/careers/", "/en/jobs/", "/en/jobs/1")
}

// TestJSONLDDeepNestingIsCheap (F9): a block nested ~9,990 levels deep
// (encoding/json allows 10,000) must not cost one decode per level: that
// is quadratic, seconds of CPU per page. Nodes below jsonLDMaxDepth are
// ignored; the JobPosting is still found.
func TestJSONLDDeepNestingIsCheap(t *testing.T) {
	if jsonLDMaxDepth != 16 {
		t.Fatalf("jsonLDMaxDepth = %d, want 16", jsonLDMaxDepth)
	}
	const levels = 9990
	deep := func(open, inner, close string) string {
		return strings.Repeat(open, levels) + inner + strings.Repeat(close, levels)
	}
	cases := map[string][]string{
		"mainEntity in mainEntity": {
			`{"@type":"WebPage","mainEntity":` + deep(`{"@type":"WebPage","mainEntity":`, `{"@type":"WebPage"}`, `}`) + `}`,
			jlPosting("Deep"),
		},
		"@type in nested arrays": {
			`{"@type":` + deep(`[`, `"Thing"`, `]`) + `}`,
			jlPosting("Deep"),
		},
		"name in nested objects": {
			`{"@type":"JobPosting","title":"Deep","industry":` + deep(`{"name":`, `"Compute"`, `}`) + `}`,
		},
		"address in nested arrays": {
			`{"@type":"JobPosting","title":"Deep","jobLocation":{"@type":"Place","address":` + deep(`[`, `{"addressLocality":"Leipzig"}`, `]`) + `}}`,
		},
	}
	// Without the depth limit each case took 2-7 s (and far more with the
	// race detector, which makes the code 5-20 times slower).
	limit := time.Second
	if jlRaceEnabled() {
		limit = 5 * time.Second
	}
	for name, blocks := range cases {
		t.Run(name, func(t *testing.T) {
			page := []byte(jlJobPage(blocks...))
			start := time.Now()
			posting, found, err := firstJobPosting(page)
			elapsed := time.Since(start)
			if err != nil || !found {
				t.Fatalf("firstJobPosting: found=%v err=%v, want the JobPosting", found, err)
			}
			if title := posting.toJob().Title; title != "Deep" {
				t.Errorf("title = %q, want %q", title, "Deep")
			}
			if elapsed > limit {
				t.Errorf("took %v, want well under %v", elapsed, limit)
			}
		})
	}
}

// jlRaceEnabled reports whether the test binary runs with the race
// detector (go test -race).
func jlRaceEnabled() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range info.Settings {
		if setting.Key == "-race" {
			return setting.Value == "true"
		}
	}
	return false
}

// TestJSONLDFetch_SiteTextInErrorsIsShortAndQuoted (F12): text the site
// chose (a bad URL, numberOfItems, a redirect's host) appears in an error
// cut to 200 bytes and quoted, so hidden characters show as escapes.
func TestJSONLDFetch_SiteTextInErrorsIsShortAndQuoted(t *testing.T) {
	long := strings.Repeat("x", 1000) + "\u202e"
	cases := map[string]func(s *jlSite){
		"bad URL in the list": func(s *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"itemListElement": []any{jlListItem(1, s.url("/jobs/%zz"+long))},
			})))
		},
		"numberOfItems not a number": func(s *jlSite) {
			s.handle("/list", jlHTML(jlItemListPage(map[string]any{
				"numberOfItems":   long,
				"itemListElement": []any{jlListItem(1, "/jobs/1")},
			})))
		},
		"redirect to another host": func(s *jlSite) {
			s.serveBoard("/list", "/jobs/1")
			s.handle("/jobs/1", jlRedirect("https://"+long+".example.org/jobs/1"))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			s := newJLSite(t)
			setup(s)
			j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

			jobs, err := j.Fetch(context.Background(), s.url("/list"))
			jlMustFail(t, jobs, err)
			if err == nil {
				return
			}
			if n := len(err.Error()); n > 600 {
				t.Errorf("error has %d bytes, want the site's text cut to 200: %.300q", n, err)
			}
			if strings.ContainsRune(err.Error(), '\u202e') {
				t.Errorf("error holds a raw U+202E: %.300q", err)
			}
		})
	}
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
		// F13: a non-ASCII host is another host; Unicode case folding
		// (U+017F "ſ" → "s", U+212A Kelvin "K" → "k") must not match.
		{"https://jobs.example.com/sitemap.xml", "https://job\u017f.example.com/jobs/1", false},
		{"https://jobs.example.com/sitemap.xml", "https://jobs.example.com/jobs/\u017f", true},
		{"https://k.example.com/sitemap.xml", "https://\u212a.example.com/jobs/1", false},
		{"https://jöbs.example.com/sitemap.xml", "https://jöbs.example.com/jobs/1", false},
	}
	for _, tc := range cases {
		if got := isOnBoardHost(mustParse(tc.board), mustParse(tc.candidate)); got != tc.want {
			t.Errorf("isOnBoardHost(%q, %q) = %v, want %v", tc.board, tc.candidate, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Failed page reads are never silent (#31, point 1)
// ---------------------------------------------------------------------------
//
// A site may still serve its list while its job pages fail (a firewall
// answers 403, timeouts). One fetch then says how many page reads failed
// and why the first one did:
//
//	the board is not whole      error  "not finished: ...; 2 of 3 page reads failed, first: <url>: <reason>"   (TestJSONLDFetch_NotFinishedErrorWording)
//	3 or more reads failed, and more than the board has fresh jobs (isBlockedBoard)
//	                            error  "4 of 4 page reads failed, first: ..."     the poller counts a failure
//	fewer failed                jobs, and the same text in one log line
//
// An error never delists a job, and the page cache keeps every old entry.

func TestJSONLDFetch_FewFailedPageReadsAreLogged(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c", "/jobs/d")
	dir, clock := t.TempDir(), &jlClock{jlStart}
	jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 0))
	captured := jlCaptureLog(t)

	// A refresh without a failed read logs nothing.
	jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 25*time.Hour))
	if logged := captured.String(); logged != "" {
		t.Errorf("log = %q, want nothing", logged)
	}

	// 2 of 4 reads fail: still the whole board, and one log line.
	s.handle("/jobs/b", jlStatus(http.StatusForbidden))
	s.handle("/jobs/c", jlStatus(http.StatusForbidden))
	jobs := jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 50*time.Hour))
	if len(jobs) != 4 {
		t.Errorf("got %d jobs, want 4 (b and c from their old entries)", len(jobs))
	}
	want := "jsonld " + s.url("/list") + ": 2 of 4 page reads failed, first: " + s.url("/jobs/b") + ": unexpected status 403\n"
	if logged := captured.String(); !strings.HasSuffix(logged, want) || strings.Count(logged, "\n") != 1 {
		t.Errorf("log =\n  %q\nwant one line that ends with\n  %q", logged, want)
	}
}

func TestJSONLDFetch_SiteThatBlocksJobPagesFailsTheBoard(t *testing.T) {
	paths := []string{"/jobs/a", "/jobs/b", "/jobs/c", "/jobs/d"}
	s := newJLSite(t)
	s.serveBoard("/list", paths...)
	dir, clock := t.TempDir(), &jlClock{jlStart}
	jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 0))
	for _, path := range paths {
		s.handle(path, jlStatus(http.StatusForbidden))
	}
	wantErr := "jsonld " + s.url("/list") + ": 4 of 4 page reads failed, first: " + s.url("/jobs/a") + ": unexpected status 403" +
		"; more page reads failed than the board has fresh jobs (0), so the board fails (its old entries are kept)"

	// Every poll while the site blocks (here two in a row): the board
	// fails, so the poller counts it (consecutive_failures) and delists
	// nothing. The pages keep their old read time, so every poll tries
	// all of them again.
	for _, at := range []time.Duration{25 * time.Hour, 25*time.Hour + 30*time.Minute} {
		jobs, err := jlFetchAt(s, dir, clock, JSONLDConfig{}, at)
		jlMustFail(t, jobs, err)
		if err.Error() != wantErr {
			t.Errorf("at %v: err =\n  %q\nwant\n  %q", at, err, wantErr)
		}
		if errors.Is(err, ErrRateLimited) || errors.Is(err, ErrNotFound) {
			t.Errorf("at %v: err = %v; a blocked board is a plain error", at, err)
		}
		jlWantRequests(t, s, append([]string{"/list"}, paths...)...)
	}

	// The block ends: the next fetch has the whole board.
	s.serveBoard("/list", paths...)
	if jobs := jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 26*time.Hour)); len(jobs) != 4 {
		t.Errorf("got %d jobs after the block, want 4", len(jobs))
	}
}

// TestJSONLDFetch_FewBrokenPagesNeverFailTheBoard: a broken page keeps its
// old entry and is tried again on every poll; a healthy page is read once
// a day. So most polls read the broken pages only, and all of those reads
// fail. The board must still succeed: its other jobs are fresh.
//
//	day 0          20 pages read
//	day 1 + 1 h    20 read, 3 fail   17 fresh jobs  →  jobs, one log line
//	30 min later    3 read, 3 fail   17 fresh jobs  →  jobs, one log line
//	a new URL       4 read, 3 fail   18 fresh jobs  →  jobs, the new one too
func TestJSONLDFetch_FewBrokenPagesNeverFailTheBoard(t *testing.T) {
	paths := make([]string, 20)
	for i := range paths {
		paths[i] = fmt.Sprintf("/jobs/%d", i)
	}
	s := newJLSite(t)
	s.serveBoard("/list", paths...)
	dir, clock := t.TempDir(), &jlClock{jlStart}
	jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 0))

	brokenPaths := paths[:3]
	breakPages := func() {
		for _, path := range brokenPaths {
			s.handle(path, jlStatus(http.StatusInternalServerError))
		}
	}
	breakPages()
	captured := jlCaptureLog(t)
	// wantLogLine checks the last log line: "<tried> page reads failed".
	wantLogLine := func(triedCount int) {
		t.Helper()
		want := fmt.Sprintf("jsonld %s: 3 of %d page reads failed, first: %s: unexpected status 500\n", s.url("/list"), triedCount, s.url("/jobs/0"))
		if logged := captured.String(); !strings.HasSuffix(logged, want) {
			t.Errorf("log =\n  %q\nwant its last line to end with\n  %q", logged, want)
		}
	}

	// Day 1 + 1 h: every page is old and read again; 3 of them fail.
	jobs := jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 25*time.Hour))
	if len(jobs) != 20 {
		t.Errorf("day 1: got %d jobs, want 20 (the 3 broken pages from their old entries)", len(jobs))
	}
	wantLogLine(20)

	// 30 min later: only the 3 broken pages are read, and all 3 fail.
	jobs = jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 25*time.Hour+30*time.Minute))
	if len(jobs) != 20 {
		t.Errorf("30 min later: got %d jobs, want 20", len(jobs))
	}
	jlWantRequests(t, s, append([]string{"/list"}, brokenPaths...)...)
	wantLogLine(3)

	// A new job is listed: it is read and returned on the next poll.
	s.serveBoard("/list", append(slices.Clone(paths), "/jobs/new")...)
	breakPages() // serveBoard made every page healthy again
	jobs = jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 26*time.Hour))
	if len(jobs) != 21 || !slices.Contains(jlIDs(jobs), s.url("/jobs/new")) {
		t.Errorf("a new job is listed: got %d jobs %q, want 21 with %q", len(jobs), jlIDs(jobs), s.url("/jobs/new"))
	}
	wantLogLine(4)
}

func TestJobPagesReadIsBlockedBoard(t *testing.T) {
	cases := []struct {
		name                       string
		failedCount, freshJobCount int
		want                       bool
	}{
		{"no failure", 0, 50, false},
		{"two broken pages must not fail the board, even without a fresh job", 2, 0, false},
		{"three failed, no fresh job", 3, 0, true},
		{"three failed, two fresh jobs", 3, 2, true},
		{"three failed, as many fresh jobs", 3, 3, false},
		{"four failed, three fresh jobs", 4, 3, true},
		{"a board of 40 pages, blocked for a day", 40, 0, true},
		{"3 broken pages of 40", 3, 37, false},
		{"a new board: 48 of 50 pages failed (the staging test)", 48, 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pages := jobPagesRead{failedCount: tc.failedCount}
			if got := pages.isBlockedBoard(tc.freshJobCount); got != tc.want {
				t.Errorf("isBlockedBoard(%d) with %d failed reads = %v, want %v", tc.freshJobCount, tc.failedCount, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Crawl-delay of robots.txt, and pages planned by the deadline (#31, point 2)
// ---------------------------------------------------------------------------

// jlText answers with a plain text body, as a robots.txt is served.
func jlText(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(body))
	}
}

func TestCrawlDelayOf(t *testing.T) {
	cases := []struct {
		name      string
		robotsTxt string
		want      time.Duration
	}{
		// --- the value ---
		{"whole seconds", "User-agent: *\nCrawl-delay: 5\n", 5 * time.Second},
		{"a part of a second", "User-agent: *\nCrawl-delay: 0.5\n", 500 * time.Millisecond},
		{"above the cap: cut to it", "User-agent: *\nCrawl-delay: 3600\n", 10 * time.Second},
		{"too big for a duration: cut to the cap", "User-agent: *\nCrawl-delay: 1e300\n", 10 * time.Second},
		{"zero asks for none", "User-agent: *\nCrawl-delay: 0\n", 0},
		{"negative asks for none", "User-agent: *\nCrawl-delay: -5\n", 0},
		{"not a number asks for none", "User-agent: *\nCrawl-delay: slow\n", 0},
		{"NaN asks for none", "User-agent: *\nCrawl-delay: NaN\n", 0},
		{"the first Crawl-delay of a group counts", "User-agent: *\nCrawl-delay: 2\nCrawl-delay: 9\n", 2 * time.Second},

		// --- how it is written ---
		{"no Crawl-delay line", "User-agent: *\nDisallow: /admin\n", 0},
		{"keys in any case, spaces around", "USER-AGENT :  *  \n  crawl-DELAY :  5  \n", 5 * time.Second},
		{"comments and blank lines", "# robots\n\nUser-agent: * # everyone\n\nCrawl-delay: 5 # seconds\n", 5 * time.Second},
		{"a Crawl-delay in a comment is not read", "User-agent: *\n# Crawl-delay: 5\n", 0},
		{"Windows line ends", "User-agent: *\r\nCrawl-delay: 5\r\n", 5 * time.Second},
		{"a byte order mark at the start", "\xEF\xBB\xBFUser-agent: *\nCrawl-delay: 5\n", 5 * time.Second},
		{"an HTML page is not a robots.txt", "<!doctype html><html><body>Crawl-delay 5</body></html>", 0},
		{"a Crawl-delay before any User-agent belongs to nobody", "Crawl-delay: 5\nUser-agent: *\nDisallow:\n", 0},

		// --- which group ---
		{"a group for another client only", "User-agent: otherbot\nCrawl-delay: 30\n", 0},
		{"the group for everyone, after another client's", "User-agent: otherbot\nCrawl-delay: 30\n\nUser-agent: *\nCrawl-delay: 5\n", 5 * time.Second},
		{"two names share one group", "User-agent: otherbot\nUser-agent: *\nDisallow: /x\nCrawl-delay: 4\n", 4 * time.Second},
		{"a User-agent line after a rule starts a new group", "User-agent: *\nDisallow:\nUser-agent: otherbot\nCrawl-delay: 9\n", 0},
		{"this client's own group wins over everyone's", "User-agent: *\nCrawl-delay: 7\n\nUser-agent: gogetjob\nCrawl-delay: 2\n", 2 * time.Second},
		{"this client's name in any case", "User-agent: GoGetJob\nCrawl-delay: 2\n\nUser-agent: *\nCrawl-delay: 7\n", 2 * time.Second},
		{"own group without a Crawl-delay: everyone's is not ours", "User-agent: gogetjob\nDisallow:\n\nUser-agent: *\nCrawl-delay: 7\n", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := crawlDelayOf([]byte(tc.robotsTxt)); got != tc.want {
				t.Errorf("crawlDelayOf(%q) = %v, want %v", tc.robotsTxt, got, tc.want)
			}
		})
	}
}

func TestRobotsUserAgentIsTheProductOfUserAgent(t *testing.T) {
	if product, _, _ := strings.Cut(userAgent, "/"); product != robotsUserAgent {
		t.Errorf("robotsUserAgent = %q, want the product name of userAgent %q", robotsUserAgent, userAgent)
	}
}

// TestJSONLDFetch_CrawlDelay reads a board of three pages, so with two
// pauses. The list is not at the root of the site: robots.txt still is.
func TestJSONLDFetch_CrawlDelay(t *testing.T) {
	const crawlDelay = 200 * time.Millisecond
	const robotsTxt = "User-agent: *\nCrawl-delay: 0.2\n"
	other := newJLSite(t) // another host
	other.handle("/robots.txt", jlText(robotsTxt))
	cases := []struct {
		name      string
		robots    http.HandlerFunc // the site's answer for /robots.txt; nil = 404
		pageDelay time.Duration
		wantPause bool // crawlDelay or more between two pages; false = less
	}{
		{"a site with Crawl-delay N gets N seconds between two pages", jlText(robotsTxt), 0, true},
		// The next two rows fail when robots.txt is not read, and when the shorter pause wins.
		{"a Crawl-delay longer than page_delay wins", jlText(robotsTxt), crawlDelay / 10, true},
		{"a Crawl-delay shorter than page_delay keeps page_delay", jlText("User-agent: *\nCrawl-delay: 0.01\n"), crawlDelay, true},

		// --- other sites keep page_delay (here 0) ---
		{"no robots.txt (404)", nil, 0, false},
		{"robots.txt answers 500", jlStatus(500), 0, false},
		{"robots.txt redirects to another host: not followed", jlRedirect(other.url("/robots.txt")), 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newJLSite(t)
			if tc.robots != nil {
				s.handle("/robots.txt", tc.robots)
			}
			s.serveBoard("/careers/sitemap.xml", "/jobs/a", "/jobs/b", "/jobs/c")
			j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
			j.pageDelay = tc.pageDelay

			jlOK(t)(j.Fetch(context.Background(), s.url("/careers/sitemap.xml")))
			jlWantRequests(t, s, "/careers/sitemap.xml", "/jobs/a", "/jobs/b", "/jobs/c")
			if onSite, onOther := s.robotsRequests(), other.robotsRequests(); onSite != 1 || onOther != 0 {
				t.Errorf("%d requests for /robots.txt on the site and %d on the other host, want 1 and 0", onSite, onOther)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			for i := 2; i < len(s.times); i++ { // times[0] is the list, times[1] the first page
				if gap := s.times[i].Sub(s.times[i-1]); (gap >= crawlDelay) != tc.wantPause {
					t.Errorf("page %d came %v after the page before; %v or more: want %v", i, gap, crawlDelay, tc.wantPause)
				}
			}
		})
	}
}

func TestJSONLDFetch_NoRobotsRequestForFewerThanTwoPages(t *testing.T) {
	// No pause is needed, so robots.txt is not requested.
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a")
	dir, clock := t.TempDir(), &jlClock{jlStart}
	jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 0))         // one page to read
	jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, time.Hour)) // none
	if n := s.robotsRequests(); n != 0 {
		t.Errorf("%d requests for /robots.txt, want 0", n)
	}
}

// A 429 on robots.txt must not stop the page reads: a site that always
// answers 429 there would never show a new job, and no failure would be
// counted. It is read as the longest Crawl-delay instead.
func TestJSONLDReadCrawlDelay_RateLimitedRobotsTxtGivesTheLongestCrawlDelay(t *testing.T) {
	s := newJLSite(t)
	s.handle("/robots.txt", jlStatus(http.StatusTooManyRequests))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
	board, err := parseJSONLDSlug(s.url("/careers/sitemap.xml"))
	if err != nil {
		t.Fatal(err)
	}

	crawlDelay, err := j.readCrawlDelay(context.Background(), j.clientOnBoardHost(board), board)
	if err != nil || crawlDelay != jsonLDMaxCrawlDelay {
		t.Errorf("readCrawlDelay = %v, %v; want %v (jsonLDMaxCrawlDelay) and no error", crawlDelay, err, jsonLDMaxCrawlDelay)
	}
	if n := s.robotsRequests(); n != 1 {
		t.Errorf("%d requests for /robots.txt, want 1", n)
	}

	// Only a context that ended is an error.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := j.readCrawlDelay(cancelled, j.clientOnBoardHost(board), board); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled context: err = %v, want context.Canceled", err)
	}
}

// TestJSONLDFetch_RateLimitedRobotsTxtStillReadsPages: after a 429 on
// robots.txt the pages are read, jsonLDMaxCrawlDelay (10 s) apart. The
// test does not wait for that: with a 5 s deadline only the first page is
// planned, and a first page needs no pause.
func TestJSONLDFetch_RateLimitedRobotsTxtStillReadsPages(t *testing.T) {
	s := newJLSite(t)
	s.handle("/robots.txt", jlStatus(http.StatusTooManyRequests))
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	j := newJLWithTimeout(s, 200*time.Millisecond, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	jobs, err := j.Fetch(ctx, s.url("/list"))
	jlMustFail(t, jobs, err)
	if want := "jsonld " + s.url("/list") + ": not finished: stopped by the fetch deadline after 1 of 2 job pages"; err.Error() != want {
		t.Errorf("err =\n  %q\nwant\n  %q", err, want)
	}
	if errors.Is(err, ErrRateLimited) {
		t.Errorf("err = %v; a 429 on robots.txt is not a rate limit of the board", err)
	}
	jlWantRequests(t, s, "/list", "/jobs/a")
}

func TestPagesThatFitIn(t *testing.T) {
	cases := []struct {
		name                            string
		timeLeft, pause, requestTimeout time.Duration
		want                            int
	}{
		{"the default: 1 s pause in 5 min (more than the 200 of PagesPerFetch)", 5 * time.Minute, time.Second, 10 * time.Second, 208},
		{"Crawl-delay 5 s in 5 min", 5 * time.Minute, 5 * time.Second, 10 * time.Second, 54},
		{"room for the request timeout only: one page", 10 * time.Second, time.Second, 10 * time.Second, 1},
		{"one pause and one page more", 11400 * time.Millisecond, time.Second, 10 * time.Second, 2},
		{"just short of one page more", 11399 * time.Millisecond, time.Second, 10 * time.Second, 1},
		{"less than the request timeout: no page", 9 * time.Second, time.Second, 10 * time.Second, 0},
		{"no pause: a page still costs its typical time", 10 * time.Second, 0, 0, 26},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pagesThatFitIn(tc.timeLeft, tc.pause, tc.requestTimeout); got != tc.want {
				t.Errorf("pagesThatFitIn(%v, %v, %v) = %d, want %d", tc.timeLeft, tc.pause, tc.requestTimeout, got, tc.want)
			}
		})
	}
}

func TestPagesThatFitBeforeDeadline(t *testing.T) {
	t.Run("no deadline fits any number", func(t *testing.T) {
		if got := pagesThatFitBeforeDeadline(context.Background(), time.Hour, time.Minute); got < jsonLDMaxJobURLs {
			t.Errorf("pagesThatFitBeforeDeadline = %d, want at least a whole board (%d)", got, jsonLDMaxJobURLs)
		}
	})

	t.Run("the worker's pause counts when it is longer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		withoutPacer := pagesThatFitBeforeDeadline(ctx, time.Second, 0)
		withPacer := pagesThatFitBeforeDeadline(WithRequestPacer(ctx, NewRequestPacer(9*time.Second)), time.Second, 0)
		if withoutPacer < 2000 || withPacer > 400 {
			t.Errorf("pagesThatFitBeforeDeadline = %d without a pacer and %d with a 9 s pacer, want about 2572 and 383", withoutPacer, withPacer)
		}
	})
}

// TestJSONLDFetch_PlansOnlyThePagesThatFit: with a deadline, the page loop
// plans only as many pages as fit, instead of running into the deadline.
//
//	3 s deadline, 200 ms pause, 200 ms client timeout:
//	1 + (3 s − 200 ms) / (200 ms + 400 ms) = 5 pages
//
// A slow machine plans fewer: the list and robots.txt requests take from
// the 3 s. So the test wants some pages, not all 10 (reading all 10 would
// take 2 s and fit), and not exactly 5.
func TestJSONLDFetch_PlansOnlyThePagesThatFit(t *testing.T) {
	s := newJLSite(t)
	paths := make([]string, 10)
	for i := range paths {
		paths[i] = fmt.Sprintf("/jobs/%d", i)
	}
	s.serveBoard("/list", paths...)
	j := newJLWithTimeout(s, 200*time.Millisecond, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})
	j.pageDelay = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	jobs, err := j.Fetch(ctx, s.url("/list"))
	jlMustFail(t, jobs, err)
	pageCount := s.hits() - 1 // without the list
	if pageCount < 1 || pageCount >= len(paths) {
		t.Fatalf("%d of %d job pages requested, want some but not all (5 on a fast machine); err = %v", pageCount, len(paths), err)
	}
	if want := fmt.Sprintf("jsonld %s: not finished: stopped by the fetch deadline after %d of 10 job pages", s.url("/list"), pageCount); err.Error() != want {
		t.Errorf("err =\n  %q\nwant\n  %q", err, want)
	}
	jlWantRequests(t, s, append([]string{"/list"}, paths[:pageCount]...)...)
	if ctx.Err() != nil {
		t.Errorf("the fetch ran into its deadline; the plan must end before it")
	}
}

// ---------------------------------------------------------------------------
// Language versions of one job are one job (#31, point 4)
// ---------------------------------------------------------------------------
//
// A listed page is a later version of another listed page (its base) when
// both blocks have the same absolute "@id" and its URL lies under the
// base's URL. Only the base is returned as a job:
//
//	/job/2      "@id" ".../job/2#posting"   ← the base
//	/job/2/fr   "@id" ".../job/2#posting"   ← a later version: not a job of its own
//
// The same "@id" on unrelated paths (/jobs/0, /jobs/1) is two jobs.

// jlSharedPostingID is the "@id" that the pages of one job share. Made up.
const jlSharedPostingID = "https://jobs.example.com/job/2#posting"

// jlPostingWithID is a JobPosting block with a title and the "@id" id (any
// JSON value; nil = no "@id").
func jlPostingWithID(title string, id any) string {
	posting := map[string]any{"@context": "https://schema.org", "@type": "JobPosting", "title": title}
	if id != nil {
		posting["@id"] = id
	}
	return jlJSON(posting)
}

// jlJobPathsOf serves one job page per listed path (its block has the
// "@id" idOf(path); nil = none), lists the paths in the given order, and
// returns the paths of the jobs a new client reads.
func jlJobPathsOf(t *testing.T, idOf func(path string) any, listedPaths ...string) []string {
	t.Helper()
	s := newJLSite(t)
	urls := make([]string, len(listedPaths))
	for i, path := range listedPaths {
		urls[i] = s.url(path)
		s.handle(path, jlHTML(jlJobPage(jlPostingWithID("Job "+path, idOf(path)))))
	}
	s.handle("/list", jlXML(jlURLSet(urls...)))
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	jobs := jlOK(t)(j.Fetch(context.Background(), s.url("/list")))
	jobPaths := make([]string, len(jobs))
	for i, job := range jobs {
		jobPaths[i] = strings.TrimPrefix(job.SourceJobID, s.server.URL)
	}
	return jobPaths
}

// jlSameIDOnEveryPage is an idOf for jlJobPathsOf.
func jlSameIDOnEveryPage(string) any { return jlSharedPostingID }

func TestJSONLDFetch_SamePostingIDUnderOnePathIsOneJob(t *testing.T) {
	s := newJLSite(t)
	s.handle("/job/2", jlHTML(jlJobPage(jlPostingWithID("Fabric Engineer", jlSharedPostingID))))
	s.handle("/job/2/fr", jlHTML(jlJobPage(jlPostingWithID("Ingénieur Fabric", jlSharedPostingID))))
	s.handle("/job/3", jlHTML(jlJobPage(jlPostingWithID("Storage Engineer", "https://jobs.example.com/job/3#posting"))))
	s.handle("/list", jlXML(jlURLSet(s.url("/job/2"), s.url("/job/2/fr"), s.url("/job/3"))))
	dir, clock := t.TempDir(), &jlClock{jlStart}

	jobs := jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 0))
	if want := []string{s.url("/job/2"), s.url("/job/3")}; !slices.Equal(jlIDs(jobs), want) {
		t.Errorf("SourceJobIDs = %q, want %q (the base only)", jlIDs(jobs), want)
	}
	// Both versions are read and cached: the later one costs no request per poll.
	jlWantRequests(t, s, "/list", "/job/2", "/job/2/fr", "/job/3")

	// A new process, from the page cache, and the list order changed: the
	// base is still the job.
	s.handle("/list", jlXML(jlURLSet(s.url("/job/2/fr"), s.url("/job/2"), s.url("/job/3"))))
	jobs = jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, time.Hour))
	if want := []string{"Fabric Engineer", "Storage Engineer"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("list order changed: titles = %q, want %q", jlTitles(jobs), want)
	}
	jlWantRequests(t, s, "/list")

	// The base leaves the list: its version is a job again.
	s.handle("/list", jlXML(jlURLSet(s.url("/job/2/fr"), s.url("/job/3"))))
	jobs = jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 2*time.Hour))
	if want := []string{s.url("/job/2/fr"), s.url("/job/3")}; !slices.Equal(jlIDs(jobs), want) {
		t.Errorf("the base left the list: SourceJobIDs = %q, want %q", jlIDs(jobs), want)
	}

	// The base is listed again, then its page closes (404, three polls in
	// a row): its version is the job.
	s.handle("/list", jlXML(jlURLSet(s.url("/job/2"), s.url("/job/2/fr"), s.url("/job/3"))))
	jobs = jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 3*time.Hour))
	if want := []string{"Fabric Engineer", "Storage Engineer"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("the base is listed again: titles = %q, want %q", jlTitles(jobs), want)
	}
	s.handle("/job/2", jlStatus(404))
	for poll := 1; poll <= jsonLDMissesBeforeNoJob; poll++ {
		jobs = jlOK(t)(jlFetchAt(s, dir, clock, JSONLDConfig{}, 25*time.Hour+time.Duration(poll)*time.Minute))
	}
	if want := []string{"Ingénieur Fabric", "Storage Engineer"}; !slices.Equal(jlTitles(jobs), want) {
		t.Errorf("the base's page closed: titles = %q, want %q", jlTitles(jobs), want)
	}
}

// TestJSONLDFetch_LaterVersionLiesUnderItsBase: every page here has the
// same "@id", so only the paths decide.
func TestJSONLDFetch_LaterVersionLiesUnderItsBase(t *testing.T) {
	cases := []struct {
		name        string
		listedPaths []string
		wantJobs    []string // paths
	}{
		// --- one job ---
		{"a page under the job's URL is a version of it", []string{"/job/2", "/job/2/fr"}, []string{"/job/2"}},
		{"list order does not matter: the base is kept", []string{"/job/2/fr", "/job/2"}, []string{"/job/2"}},
		{"two versions of one base", []string{"/job/2/de", "/job/2", "/job/2/fr"}, []string{"/job/2"}},
		{"a version two folders under its base", []string{"/job/2", "/job/2/lang/fr"}, []string{"/job/2"}},
		{"a version of a version", []string{"/job/2/fr/print", "/job/2/fr", "/job/2"}, []string{"/job/2"}},
		{"the base is listed with a slash at its end", []string{"/job/2/", "/job/2/fr"}, []string{"/job/2/"}},

		// --- different jobs ---
		{"the base is not listed: the version is a job", []string{"/job/2/fr"}, []string{"/job/2/fr"}},
		{"two versions without their base are two jobs", []string{"/job/2/fr", "/job/2/de"}, []string{"/job/2/fr", "/job/2/de"}},
		{"unrelated paths", []string{"/jobs/a", "/jobs/b"}, []string{"/jobs/a", "/jobs/b"}},
		{"a longer name is not a path under the base", []string{"/job/2", "/job/20", "/job/2-fr"}, []string{"/job/2", "/job/20", "/job/2-fr"}},
		{"the home page is never a base", []string{"/", "/job/2"}, []string{"/", "/job/2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := jlJobPathsOf(t, jlSameIDOnEveryPage, tc.listedPaths...); !slices.Equal(got, tc.wantJobs) {
				t.Errorf("listed %q: jobs = %q, want %q", tc.listedPaths, got, tc.wantJobs)
			}
		})
	}
}

// TestJSONLDFetch_OnePostingIDOnEveryPageKeepsEveryJob: a site's template
// may put one "@id" on every job page. It names the site, not a job:
// trusting it alone would turn the whole board into one job.
func TestJSONLDFetch_OnePostingIDOnEveryPageKeepsEveryJob(t *testing.T) {
	paths := make([]string, 10)
	for i := range paths {
		paths[i] = fmt.Sprintf("/jobs/%d", i)
	}
	if got := jlJobPathsOf(t, jlSameIDOnEveryPage, paths...); !slices.Equal(got, paths) {
		t.Errorf("10 jobs share an @id: jobs = %q, want all 10: %q", got, paths)
	}
}

// TestJSONLDFetch_PagesThatAreNotVersionsOfOneJob: /job/2/fr lies under
// /job/2, so only the "@id"s decide.
func TestJSONLDFetch_PagesThatAreNotVersionsOfOneJob(t *testing.T) {
	tooLongID := "https://jobs.example.com/" + strings.Repeat("x", jsonLDMaxPostingIDBytes)
	cases := []struct {
		name    string
		baseID  any // the "@id" of the block of /job/2; nil = none
		underID any // the "@id" of the block of /job/2/fr
	}{
		{"no @id, as before", nil, nil},
		{"only one page has an @id", jlSharedPostingID, nil},
		{"two different @ids", jlSharedPostingID, "https://jobs.example.com/job/2/fr#posting"},
		{"the same relative @id names each page itself", "#posting", "#posting"},
		{"the same @id that is not text", 7, 7},
		{"the same @id, longer than a posting ID may be", tooLongID, tooLongID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idOf := func(path string) any {
				if path == "/job/2" {
					return tc.baseID
				}
				return tc.underID
			}
			want := []string{"/job/2", "/job/2/fr"}
			if got := jlJobPathsOf(t, idOf, want...); !slices.Equal(got, want) {
				t.Errorf("jobs = %q, want both %q (one path under the other, but not versions of one job)", got, want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The placeholder UNAVAILABLE is read as empty (#31, point 5)
// ---------------------------------------------------------------------------

func TestJSONLDFetch_PlaceholderIsEmpty(t *testing.T) {
	// place is a jobLocation with the given address fields.
	place := func(address map[string]any) map[string]any {
		return map[string]any{"@type": "Place", "address": address}
	}
	cases := []struct {
		name               string
		posting            map[string]any // added to a JobPosting with the title "Fabric Engineer"
		wantOffices        []string
		wantEmploymentType string
		wantDescription    string
	}{
		{
			name:        "region is the placeholder: the place without it",
			posting:     map[string]any{"jobLocation": place(map[string]any{"addressLocality": "Singapore", "addressRegion": "UNAVAILABLE"})},
			wantOffices: []string{"Singapore"},
		},
		{
			name:        "any case, spaces around",
			posting:     map[string]any{"jobLocation": place(map[string]any{"addressLocality": "Singapore", "addressRegion": " Unavailable ", "addressCountry": "unavailable"})},
			wantOffices: []string{"Singapore"},
		},
		{
			name:    "every part is the placeholder: no office",
			posting: map[string]any{"jobLocation": place(map[string]any{"addressLocality": "UNAVAILABLE", "addressRegion": "UNAVAILABLE"})},
		},
		{
			name:        "the placeholder inside a longer text stays",
			posting:     map[string]any{"jobLocation": "Unavailable Island"}, // made up
			wantOffices: []string{"Unavailable Island"},
		},
		{
			name:    "employment type is the placeholder: empty",
			posting: map[string]any{"employmentType": "UNAVAILABLE"},
		},
		{
			name:               "a list of employment types: the placeholder is left out",
			posting:            map[string]any{"employmentType": []string{"UNAVAILABLE", "FULL_TIME"}},
			wantEmploymentType: "FULL_TIME",
		},
		{
			name:            "description is the placeholder: the other sections are used",
			posting:         map[string]any{"description": "UNAVAILABLE", "responsibilities": "<p>Build fabrics.</p>", "skills": "UNAVAILABLE"},
			wantDescription: "Responsibilities\nBuild fabrics.",
		},
		{
			name:    `title is the placeholder: "name" is the title`,
			posting: map[string]any{"title": "UNAVAILABLE", "name": "Fabric Engineer"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			posting := map[string]any{"@context": "https://schema.org", "@type": "JobPosting", "title": "Fabric Engineer"}
			for key, value := range tc.posting {
				posting[key] = value
			}
			jobs := jlFetchPages(t, jlJobPage(jlJSON(posting)))
			if want := []string{"Fabric Engineer"}; !slices.Equal(jlTitles(jobs), want) {
				t.Fatalf("titles = %q, want %q", jlTitles(jobs), want)
			}
			job := jobs[0]
			if !slices.Equal(job.Offices, tc.wantOffices) {
				t.Errorf("Offices = %q, want %q", job.Offices, tc.wantOffices)
			}
			if job.EmploymentType != tc.wantEmploymentType {
				t.Errorf("EmploymentType = %q, want %q", job.EmploymentType, tc.wantEmploymentType)
			}
			if job.Description != tc.wantDescription {
				t.Errorf("Description = %q, want %q", job.Description, tc.wantDescription)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The list alone, for `company add` (#31, point 7)
// ---------------------------------------------------------------------------
//
// ListJobURLs reads the list and nothing else: no job page, no robots.txt,
// no page cache. It returns the job page URLs Fetch would read.

func TestJSONLDListJobURLs(t *testing.T) {
	cases := []struct {
		name     string
		list     http.HandlerFunc
		filter   string   // the slug's "#filter"; "" = none
		wantURLs []string // paths on the fake site
		wantErr  string   // a part of the error; "" = no error
	}{
		// --- a list with job URLs ---
		{
			name:     "sitemap: every listed URL, in list order",
			list:     nil, // set below: it needs the site's URL
			wantURLs: []string{"/job/2", "/job/1"},
		},
		// --- a list without job URLs is no error: the caller warns ---
		{
			name:     "empty sitemap: no URL and no error",
			list:     jlXML(jlURLSet()),
			wantURLs: []string{},
		},
		// --- a list that cannot be read is an error ---
		{
			name:    "the list answers 404",
			list:    jlStatus(http.StatusNotFound),
			wantErr: "status 404",
		},
		{
			name:    "a filter that drops every listed URL",
			list:    nil,
			filter:  "/vacancy/",
			wantErr: "filter matches 0 of 2 urls",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newJLSite(t)
			if tc.list == nil {
				tc.list = jlXML(jlURLSet(s.url("/job/2"), s.url("/job/1")))
			}
			s.handle("/sitemap.xml", tc.list)
			slug := s.url("/sitemap.xml")
			if tc.filter != "" {
				slug += "#" + tc.filter
			}

			// No cache folder: the list alone must not need one.
			jobURLs, err := newJL(s, 0, JSONLDConfig{}, &jlClock{t: jlStart}).ListJobURLs(context.Background(), slug)

			jlWantRequests(t, s, "/sitemap.xml")
			if got := s.robotsRequests(); got != 0 {
				t.Errorf("%d requests for /robots.txt, want 0", got)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				if !strings.HasPrefix(err.Error(), "jsonld "+slug+": ") {
					t.Errorf("err = %q, want it to start with the source and the slug", err)
				}
				if jobURLs != nil {
					t.Errorf("job URLs = %q with an error, want nil", jobURLs)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			want := make([]string, len(tc.wantURLs))
			for i, path := range tc.wantURLs {
				want[i] = s.url(path)
			}
			if jobURLs == nil || !slices.Equal(jobURLs, want) {
				t.Errorf("job URLs = %#v, want %q (never nil without an error)", jobURLs, want)
			}
		})
	}
}

// Like Fetch, ListJobURLs never follows the list to another host.
func TestJSONLDListJobURLs_RedirectToAnotherHostIsRefused(t *testing.T) {
	s, other := newJLSite(t), newJLSite(t)
	s.handle("/sitemap.xml", jlRedirect(other.url("/sitemap.xml")))
	other.handle("/sitemap.xml", jlXML(jlURLSet(other.url("/job/1"))))

	jobURLs, err := newJL(s, 0, JSONLDConfig{}, &jlClock{t: jlStart}).ListJobURLs(context.Background(), s.url("/sitemap.xml"))

	if err == nil || !strings.Contains(err.Error(), "leaves the board's host") || jobURLs != nil {
		t.Errorf("job URLs = %q, err = %v, want nil and an error that says the redirect leaves the board's host", jobURLs, err)
	}
	if other.hits() != 0 {
		t.Errorf("%d requests to the other host, want 0", other.hits())
	}
}

func TestJSONLDListJobURLs_SlugThatIsNoListURLSendsNoRequest(t *testing.T) {
	s := newJLSite(t)

	jobURLs, err := newJL(s, 0, JSONLDConfig{}, &jlClock{t: jlStart}).ListJobURLs(context.Background(), "http://jobs.example.com/sitemap.xml") // made up

	if err == nil || jobURLs != nil {
		t.Fatalf("job URLs = %q, err = %v, want nil and an error", jobURLs, err)
	}
	if s.hits() != 0 {
		t.Errorf("%d requests, want 0", s.hits())
	}
}
