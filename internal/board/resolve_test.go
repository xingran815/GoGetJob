package board

// Rules of the way from a website to its job board (issue #103):
//
//	1. the address itself is a board: no request
//	2. a link, frame or script on the page names a board
//	3. the same on at most 3 careers pages of the same site
//	4. one of these pages is itself a list of jobs: a jsonld board
//	5. else no board, with the job system the pages point to
//
//	never more than MaxRequests requests, redirects too; the pacer pauses
//	only https and only public hosts, redirects too
//
// All sites are made up and answer inside the test: no request leaves it.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"gogetjob/internal/source"
)

// fakeWeb answers requests from its pages. A host in realHosts gets the
// request through the guard, as in the real program.
type fakeWeb struct {
	pages     map[string]string // URL → HTML, or "→ <URL>" for a redirect; another URL is a 404
	realHosts []string
	asked     []string // the URL of every request
}

func (web *fakeWeb) RoundTrip(request *http.Request) (*http.Response, error) {
	address := request.URL.String()
	web.asked = append(web.asked, address)
	if slices.Contains(web.realHosts, request.URL.Hostname()) {
		return source.NewPublicOnlyTransport().RoundTrip(request)
	}
	answer := httptest.NewRecorder()
	page, isThere := web.pages[address]
	target, isRedirect := strings.CutPrefix(page, "→ ")
	switch {
	case !isThere:
		answer.WriteHeader(http.StatusNotFound)
	case isRedirect:
		answer.Header().Set("Location", target)
		answer.WriteHeader(http.StatusFound)
	case page == "429":
		answer.WriteHeader(http.StatusTooManyRequests)
	default:
		answer.WriteString(page)
	}
	response := answer.Result()
	response.Request = request
	return response, nil
}

// resolver returns a Resolver whose requests this web answers.
func (web *fakeWeb) resolver() Resolver {
	return Resolver{
		Sources:     slugCheckers(),
		Pages:       source.NewPageReader(&http.Client{Transport: web}, 0),
		MaxRequests: DefaultResolveMaxRequests,
	}
}

const (
	homeURL    = "https://www.example.com/"
	careersURL = "https://www.example.com/careers"

	// jobListPage is a page with a schema.org list of two jobs.
	jobListPage = `<html><script type="application/ld+json">{"@type":"ItemList","itemListElement":[
		{"@type":"ListItem","url":"/careers/1"},{"@type":"ListItem","url":"/careers/2"}]}</script></html>`
)

func TestResolve_FindsTheBoard(t *testing.T) {
	tests := []struct {
		name      string
		website   string // "" = homeURL
		pages     map[string]string
		want      Resolution
		wantAsked []string
	}{
		// --- 1. the address itself ---
		{"the address is a board: no request", "https://jobs.lever.co/example-co", nil,
			Resolution{ATS: "lever", Slug: "example-co"}, nil},
		{"the website leads to a board: the board is not asked", "", map[string]string{homeURL: "→ https://jobs.lever.co/example-co"},
			Resolution{ATS: "lever", Slug: "example-co", Name: "example.com"}, []string{homeURL}},
		// --- 2. the first page ---
		{"a link on the first page", "", map[string]string{homeURL: `<title>ExampleCo</title><a href="https://jobs.ashbyhq.com/exampleco">Open roles</a>`},
			Resolution{ATS: "ashby", Slug: "exampleco", Name: "ExampleCo"}, []string{homeURL}},
		{"a board in a frame", "", map[string]string{homeURL: `<iframe src="//boards.greenhouse.io/embed/job_board?x=1&amp;for=exampleco"></iframe>`},
			Resolution{ATS: "greenhouse", Slug: "exampleco", Name: "example.com"}, []string{homeURL}},
		{"a board in the address of a script", "", map[string]string{homeURL: `<script src="https://boards.greenhouse.io/embed/job_board/js?for=exampleco"></script>`},
			Resolution{ATS: "greenhouse", Slug: "exampleco", Name: "example.com"}, []string{homeURL}},
		{"a board in the text of a script", "", map[string]string{homeURL: `<script>{"jobs":"https:\/\/example.wd5.myworkdayjobs.com\/en-US\/Careers"}</script>`},
			Resolution{ATS: "workday", Slug: "example/wd5/Careers", Name: "example.com"}, []string{homeURL}},
		// --- 3. the careers pages ---
		{"a board only on the careers page", "", map[string]string{
			homeURL:    `<title>ExampleCo</title><a href="/about">About</a><a href="/careers">Careers</a>`,
			careersURL: `<title>Work here</title><a href="https://jobs.lever.co/example-co">All jobs</a>`},
			Resolution{ATS: "lever", Slug: "example-co", Name: "ExampleCo"}, []string{homeURL, careersURL}},
		{"a careers page on a subdomain, known by its text", "", map[string]string{
			homeURL:                       `<a href="https://people.example.com/"><b>Work</b>&nbsp;with us</a>`,
			"https://people.example.com/": `<a href="https://jobs.lever.co/example-co">All jobs</a>`},
			Resolution{ATS: "lever", Slug: "example-co", Name: "example.com"}, []string{homeURL, "https://people.example.com/"}},
		{"a careers page that links to another one", "", map[string]string{
			homeURL:                               `<a href="/careers">Careers</a>`,
			careersURL:                            `<a href="/careers#top">Careers</a><a href="/careers/all">All</a>`,
			"https://www.example.com/careers/all": `<a href="https://jobs.lever.co/example-co">All jobs</a>`},
			Resolution{ATS: "lever", Slug: "example-co", Name: "example.com"}, []string{homeURL, careersURL, careersURL + "/all"}},
		{"an http link to a careers page is asked by https", "", map[string]string{
			homeURL:    `<a href="http://www.example.com:80/careers">Careers</a>`,
			careersURL: `<a href="https://jobs.lever.co/example-co">All jobs</a>`},
			Resolution{ATS: "lever", Slug: "example-co", Name: "example.com"}, []string{homeURL, careersURL}},
		{"spellings of one careers page are asked once", "", map[string]string{
			homeURL:          `<a href="/careers/">1</a><a href="https://example.com/careers">2</a><a href="http://www.example.com:80/careers">3</a><a href="/jobs">4</a>`,
			careersURL + "/": "", "https://www.example.com/jobs": `<a href="https://jobs.lever.co/example-co">All jobs</a>`},
			Resolution{ATS: "lever", Slug: "example-co", Name: "example.com"}, []string{homeURL, careersURL + "/", "https://www.example.com/jobs"}},
		{"a broken careers page does not stop the next one", "", map[string]string{
			homeURL:                        `<a href="/careers">Careers</a><a href="/jobs">Jobs</a>`,
			"https://www.example.com/jobs": `<a href="https://jobs.lever.co/example-co">All jobs</a>`},
			Resolution{ATS: "lever", Slug: "example-co", Name: "example.com"}, []string{homeURL, careersURL, "https://www.example.com/jobs"}},
		{"after a move to another host, its own links are the same site", "https://example.com", map[string]string{
			"https://example.com":                "→ https://example-group.com/",
			"https://example-group.com/":         `<a href="/karriere">Karriere</a>`,
			"https://example-group.com/karriere": `<a href="https://jobs.lever.co/example-co">All jobs</a>`},
			Resolution{ATS: "lever", Slug: "example-co", Name: "example.com"},
			[]string{"https://example.com", "https://example-group.com/", "https://example-group.com/karriere"}},
		// --- 4. a list of jobs ---
		{"a JSON-LD job list", "", map[string]string{homeURL: `<a href="/careers">Careers</a>`, careersURL: jobListPage},
			Resolution{ATS: "jsonld", Slug: careersURL, Name: "example.com"}, []string{homeURL, careersURL}},
		{"a sitemap of jobs", "", map[string]string{homeURL: `<a href="/jobs.xml">Jobs</a>`,
			homeURL + "jobs.xml": `<urlset><url><loc>https://www.example.com/jobs/1</loc></url></urlset>`},
			Resolution{ATS: "jsonld", Slug: homeURL + "jobs.xml", Name: "example.com"}, []string{homeURL, homeURL + "jobs.xml"}},
		{"the first careers page with a list counts, without the fragment", careersURL + "#open", map[string]string{
			careersURL + "#open": `<a href="/jobs">Jobs</a>` + jobListPage, "https://www.example.com/jobs": jobListPage},
			Resolution{ATS: "jsonld", Slug: careersURL, Name: "example.com"}, []string{careersURL + "#open", "https://www.example.com/jobs"}},
		{"a list on the careers page comes before one on the home page", "", map[string]string{
			homeURL: `<a href="/careers">Careers</a>` + jobListPage, careersURL: jobListPage},
			Resolution{ATS: "jsonld", Slug: careersURL, Name: "example.com"}, []string{homeURL, careersURL}},
		{"a board of an ATS comes before a list", "", map[string]string{
			homeURL: `<a href="/careers">Careers</a>` + jobListPage, careersURL: `<a href="https://jobs.lever.co/example-co">All jobs</a>`},
			Resolution{ATS: "lever", Slug: "example-co", Name: "example.com"}, []string{homeURL, careersURL}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			web := &fakeWeb{pages: tt.pages}
			website := tt.website
			if website == "" {
				website = homeURL
			}

			got, err := web.resolver().Resolve(t.Context(), website)

			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got.ATS != tt.want.ATS || got.Slug != tt.want.Slug || got.Name != tt.want.Name {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
			if !slices.Equal(web.asked, tt.wantAsked) {
				t.Errorf("asked %q, want %q", web.asked, tt.wantAsked)
			}
		})
	}
}

func TestResolve_NamesTheJobSystemWhenThereIsNoBoard(t *testing.T) {
	tests := []struct {
		name, page    string
		wantJobSystem string
	}{
		{"a link to an unknown job system", `<a href="https://jobs.example-ats.test/example-co">Open positions</a>`, "jobs.example-ats.test"},
		{"a frame of an unknown job system", `<iframe src="https://example-ats.test/careers/example-co"></iframe>`, "example-ats.test"},
		{"known by the text of the link", `<a href="https://example-co.example-ats.test/">Our jobs</a>`, "example-co.example-ats.test"},
		{"a job site is no job system", `<a href="https://www.linkedin.com/company/example-co/jobs">Jobs</a>`, ""},
		{"other links are no job system", `<a href="https://news.example.test/">Join our newsletter</a><script src="https://cdn.example.test/jobs.js"></script>`, ""},
		{"a commented link is not there", `<!-- <a href="https://jobs.lever.co/example-co">Jobs</a> -->`, ""},
		{"a list that names only its own page is no job list", `<script type="application/ld+json">{"@type":"ItemList","itemListElement":[{"url":"/"}]}</script></html>`, ""},
		{"a job list that is cut off is no job list", strings.TrimSuffix(jobListPage, "</html>"), ""},
		{"a list of products on the home page is no job list", `<a href="https://jobs.example-ats.test/">Jobs</a>` +
			strings.ReplaceAll(jobListPage, "/careers/", "/products/"), "jobs.example-ats.test"},
		{"only a web address is a job system", `<a href="whatsapp://send/jobs">Share</a><a href="https://jobs.example-ats.test/">Jobs</a>`, "jobs.example-ats.test"},
		{"an empty list is no job list", `<script type="application/ld+json">{"@type":"ItemList","itemListElement":[]}</script></html>`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			web := &fakeWeb{pages: map[string]string{homeURL: tt.page}}

			got, err := web.resolver().Resolve(t.Context(), homeURL)

			if err != nil || got.ATS != "" || got.JobSystem != tt.wantJobSystem {
				t.Errorf("got %+v, %v; want no board and the job system %q", got, err, tt.wantJobSystem)
			}
			if len(web.asked) != 1 {
				t.Errorf("asked %q, want only the first page", web.asked)
			}
		})
	}

	redirects := []struct {
		name, website, target string
		wantJobSystem         string
	}{
		{"a careers page that leads to a job system", homeURL, "https://example-co.example-ats.test/", "example-co.example-ats.test"},
		{"the website is a careers page that leads to a job system", careersURL, "https://example-co.example-ats.test/", "example-co.example-ats.test"},
		{"the website moved to another host", careersURL, "https://example-group.com/careers", ""},
	}
	for _, tt := range redirects {
		t.Run(tt.name, func(t *testing.T) {
			web := &fakeWeb{pages: map[string]string{homeURL: `<a href="/careers">Careers</a>`, careersURL: "→ " + tt.target, tt.target: "no board here"}}
			got, err := web.resolver().Resolve(t.Context(), tt.website)
			if err != nil || got.ATS != "" || got.JobSystem != tt.wantJobSystem {
				t.Errorf("got %+v, %v; want no board and the job system %q", got, err, tt.wantJobSystem)
			}
		})
	}
}

func TestResolve_LimitsItsRequests(t *testing.T) {
	const fourCareersPages = `<a href="/jobs/1">1</a><a href="/jobs/2">2</a><a href="/jobs/3">3</a><a href="/jobs/4">4</a>`
	page := func(number string) string { return "https://www.example.com/jobs/" + number }
	tests := []struct {
		name        string
		maxRequests int
		pages       map[string]string
		wantAsked   []string
		wantUnread  string // the only careers page in UnreadPages, and why; "" = none
	}{
		{"at most 3 careers pages", 10, map[string]string{homeURL: fourCareersPages, page("1"): "", page("2"): "", page("3"): ""},
			[]string{homeURL, page("1"), page("2"), page("3")}, ""},
		{"at most MaxRequests", 3, map[string]string{homeURL: fourCareersPages, page("1"): "", page("2"): "", page("3"): ""},
			[]string{homeURL, page("1"), page("2")}, page("3") + ": the limit of requests is reached: 3 requests"},
		{"a redirect is a request too", 3, map[string]string{homeURL: fourCareersPages, page("1"): "→ /jobs/one", page("one"): "→ /jobs/eins"},
			[]string{homeURL, page("1"), page("one")}, "https://www.example.com/jobs/eins: the limit of requests is reached: 3 requests"},
		{"a 429 ends it", 10, map[string]string{homeURL: fourCareersPages, page("1"): "429", page("2"): ""},
			[]string{homeURL, page("1")}, page("1") + ": status 429"},
		{"a site with the jobs of many companies is not asked", 10, map[string]string{homeURL: fourCareersPages, page("1"): "→ https://www.linkedin.com/company/example-co/jobs", page("2"): "", page("3"): ""},
			[]string{homeURL, page("1"), page("2"), page("3")}, "https://www.linkedin.com/company/example-co/jobs: shows the jobs of many companies"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			web := &fakeWeb{pages: tt.pages}
			resolver := web.resolver()
			resolver.MaxRequests = tt.maxRequests

			got, err := resolver.Resolve(t.Context(), homeURL)

			if err != nil || got.ATS != "" {
				t.Errorf("got %+v, %v; want no board", got, err)
			}
			if !slices.Equal(web.asked, tt.wantAsked) {
				t.Errorf("asked %q, want %q", web.asked, tt.wantAsked)
			}
			unread := fmt.Sprint(errors.Join(got.UnreadPages...))
			if tt.wantUnread == "" && len(got.UnreadPages) > 0 || tt.wantUnread != "" && (len(got.UnreadPages) != 1 || !strings.HasPrefix(unread, tt.wantUnread)) {
				t.Errorf("not read: %s, want only %q", unread, tt.wantUnread)
			}
		})
	}

	t.Run("an endless redirect is an error", func(t *testing.T) {
		web := &fakeWeb{pages: map[string]string{homeURL: "→ " + homeURL}}
		_, err := web.resolver().Resolve(t.Context(), homeURL)
		if err == nil || !strings.Contains(err.Error(), "5 requests") || len(web.asked) != 5 {
			t.Errorf("err = %v after %d requests, want an error after 5", err, len(web.asked))
		}
	})
}

func TestIsAboutJobs(t *testing.T) {
	for _, text := range []string{"Careers", "/career", "/jobs/", "Join us", "/joinus", "Joining us", "/join-our-team", "Karriere", "/stellenangebote",
		"/offene-stellen", "Vacatures", "/work-with-us", "/workwithus", "Work with us", "/ourcareers", "/de/unternehmen_karriere"} {
		if !isAboutJobs(text) {
			t.Errorf("%q is no careers link, want one", text)
		}
	}
	// "bestellen" is to order, "vorstellen" to introduce.
	for _, text := range []string{"", "/about", "bestellen", "/vorstellen", "adjoin", "Joint venture", "How we work"} {
		if isAboutJobs(text) {
			t.Errorf("%q is a careers link, want none", text)
		}
	}
}

func TestResolve_PausesBetweenTwoRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		web := &fakeWeb{pages: map[string]string{homeURL: "→ /start", homeURL + "start": `<a href="/careers">Careers</a>`, careersURL: ""}}
		resolver := web.resolver()
		resolver.Pacer = source.NewRequestPacer(5 * time.Second)
		start := time.Now()

		_, err := resolver.Resolve(t.Context(), homeURL)

		if took := time.Since(start); err != nil || took != 10*time.Second || len(web.asked) != 3 {
			t.Errorf("%d requests in %v (err %v), want 3 in 10s: two pauses", len(web.asked), took, err)
		}
	})
}

func TestResolve_RefusesAnAddressItMustNotAsk(t *testing.T) {
	var requests atomic.Int64
	count := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) })
	privateSite, plainSite := httptest.NewTLSServer(count), httptest.NewServer(count) // both on 127.0.0.1
	defer privateSite.Close()
	defer plainSite.Close()
	localhostSite := strings.Replace(privateSite.URL, "127.0.0.1", "localhost", 1)

	tests := []struct {
		name, website string
		leadsTo       string // a redirect of homeURL
		wantErr       string
	}{
		{"an http address", plainSite.URL, "", `scheme "http"`},
		{"a private address", privateSite.URL, "", "is not a public address"},
		{"a name that leads to a private address", localhostSite, "", "is not a public address"},
		{"a redirect to a private address", homeURL, privateSite.URL, "is not a public address"},
		{"a redirect to an endless address, which every link would repeat", homeURL, privateSite.URL + "/" + strings.Repeat("a", 2000), "longer than 2000"},
		{"a redirect to an http address", homeURL, plainSite.URL, `scheme "http"`},
		{"a password in the address", "https://me:secret@www.example.com/", "", "user info"},
		{"a job site, written with a dot at the end", "https://www.linkedin.com./company/example-co", "", "shows the jobs of many companies"},
		{"no host", "https:///careers", "", "no host"},
		{"no web address", "example", "", "scheme"},
		{"a file", "file:///etc/passwd", "", `scheme "file"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			web := &fakeWeb{realHosts: []string{"127.0.0.1", "localhost"}, pages: map[string]string{homeURL: "→ " + tt.leadsTo}}

			got, err := web.resolver().Resolve(t.Context(), tt.website)

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || got.ATS != "" {
				t.Errorf("got %+v, %v; want an error with %q", got, err, tt.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Errorf("the password is in the error: %v", err)
			}
		})
	}
	if requests.Load() != 0 {
		t.Errorf("the private sites got %d requests, want 0", requests.Load())
	}
}

func TestResolve_AStopIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	web := &fakeWeb{pages: map[string]string{homeURL: ""}}
	if _, err := web.resolver().Resolve(ctx, homeURL); !errors.Is(err, context.Canceled) || len(web.asked) != 0 {
		t.Errorf("err = %v after %d requests, want context canceled and none", err, len(web.asked))
	}
}
