package source

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// Rules of a page of any website (issue #103): one request per Read, through
// the guard of public_only.go; a redirect is returned, not followed; the page
// is only searched for addresses. All pages are made up.

// readTestPage reads page, served by a fake site, with a body limit (0 = the
// default).
func readTestPage(t *testing.T, page string, maxBodyBytes int64) Page {
	t.Helper()
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(page)) }))
	defer site.Close()
	got, _, err := NewPageReader(site.Client(), maxBodyBytes).Read(t.Context(), mustParseURL(t, site.URL+"/about/"))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func mustParseURL(t *testing.T, address string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestPageReader_FindsTheAddressesOfAPage(t *testing.T) {
	tests := []struct {
		name, page string
		want       []string // "path or URL|text", a script's with "script " before it
	}{
		{"links with their text, entities decoded", `<A class="x" HREF = "/a?x=1&amp;y=2">R&amp;D <b>jobs</b>
			here</A> after <a href=b>B</a>`, []string{"/a?x=1&y=2|R&D jobs here", "/about/b|B"}},
		{"single quotes, and a > inside a value", `<a title="a > b" href='/a'>A</a>`, []string{"/a|A"}},
		{"frames, also one that a script loads later", `<iframe src="/f"></iframe><iframe data-src="/g"></iframe>`, []string{"/f|", "/g|"}},
		{"the address and the text of a script", `<script src="/s.js"></script><script>var u = "https:\u002F\u002Fjobs.example.com\/a?b=1\u0026c=2", v = 'http://x.example.com/y';</script>`,
			[]string{"script /s.js|", "script https://jobs.example.com/a?b=1&c=2|", "script http://x.example.com/y|"}},
		{"a script inside a link", `<a href="/a"><script src="/s.js"></script>Careers</a>`, []string{"/a|Careers", "script /s.js|"}},
		{"an address at the end of a sentence", `<script>{"text":"See https://jobs.example.com/a."}</script>`, []string{"script https://jobs.example.com/a|"}},
		{"a tag inside a script is no link", `<script>"<a href='/no'>"</script><a href="/yes">Yes</a>`, []string{"/yes|Yes"}},
		{"a comment is not read", `<!-- <a href="/no">No</a> --><a href="/yes">Yes</a>`, []string{"/yes|Yes"}},
		{"other tags and other attributes are no links", `<img src="/i"><link href="/l"><a data-href="/d" name="x">D</a><abbr href="/no">`, nil},
		{"a base address moves the links after it, only the first one counts", `<base target="_top"><base href="/en/"><base href="/de/"><a href="jobs">Jobs</a>`, []string{"/en/jobs|Jobs"}},
		{"an endless base address, which every link would repeat", `<base href="/` + strings.Repeat("a", 2000) + `/"><a href="jobs">Jobs</a>`, []string{"/about/jobs|Jobs"}},
		{"a base address that does not parse is left out", `<base href="https://[bad"><a href="jobs">Jobs</a>`, []string{"/about/jobs|Jobs"}},
		{"an address that does not parse is left out", `<a href="https://[bad">Bad</a><a href="/yes">Yes</a>`, []string{"/yes|Yes"}},
		{"a < that begins no tag", `1 < 2 <a href="/yes">a <3 b</a>`, []string{"/yes|a <3 b"}},
		{"a link that is never closed ends at the next one", `<a href="/a">A<a href="/b">B`, []string{"/a|A", "/b|B"}},
		{"a tag that is cut off ends the page", `<a href="/a">A</a><a href="/b`, []string{"/a|A"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page := readTestPage(t, tt.page, 0)
			var got []string
			for _, link := range page.Links {
				shown := link.URL.String() + "|" + link.Text
				if link.URL.Host == page.URL.Host {
					shown = link.URL.RequestURI() + "|" + link.Text
				}
				if link.IsScript {
					shown = "script " + shown
				}
				got = append(got, shown)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("links = %q\nwant    %q", got, tt.want)
			}
		})
	}
}

func TestPageReader_ReadsTheTitle(t *testing.T) {
	tests := []struct{ name, page, want string }{
		{"entities and line breaks", "<title lang=en>\n Example &amp;\tCo </title><svg><title>Icon</title></svg>", "Example & Co"},
		{"no title", "<p>Example</p>", ""},
		{"the title of an icon is not the one of the page", "<svg><title>Menu</title></svg>", ""},
		{"hidden characters and broken UTF-8", "<title>Ex\x1b[31mam\xffple&#x202e;</title>", "Ex [31mample"},
		{"an endless title is cut", "<title>" + strings.Repeat("ü", 600) + "</title>", strings.Repeat("ü", 500)},
	}
	for _, tt := range tests {
		if got := readTestPage(t, tt.page, 0).Title; got != tt.want {
			t.Errorf("%s: title = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestPageReader_CutsOffABodyThatIsTooLarge(t *testing.T) {
	const start = `<a href="/a">A</a>`
	page := readTestPage(t, start+strings.Repeat(" ", 100)+`<a href="/b">B</a></html>`, int64(len(start)+10))
	if len(page.Links) != 1 || page.Links[0].Text != "A" {
		t.Errorf("links = %+v, want only the first one", page.Links)
	}
}

// Every address of the list would repeat the one of the page: 20 MB of them
// could fill the memory.
func TestPage_AListWithTooManyAddressesIsNoJobList(t *testing.T) {
	const entry = "<url><loc>/a</loc></url>"
	for entryCount, wantErr := range map[int]bool{jsonLDMaxJobURLs: false, jsonLDMaxJobURLs + 1: true} {
		page := readTestPage(t, "<urlset>"+strings.Repeat(entry, entryCount)+"</urlset>", 0)
		if jobURLs, err := page.ListJobURLs(); (err != nil) != wantErr {
			t.Errorf("%d addresses: %d job URLs, err = %v, want an error: %t", entryCount, len(jobURLs), err, wantErr)
		}
	}
}

// Each of these would take minutes if the time grew with the square of the size.
func TestPageReader_IsQuickOnAHostilePage(t *testing.T) {
	const size = 4 << 20
	for _, piece := range []string{"<a href=/x>", "<a '", `<a href="`, "<script>", "<!--", "<title>", "<a ", "https://", "<script>https://a.b/</script>"} {
		start := time.Now()
		page := readTestPage(t, strings.Repeat(piece, size/len(piece)), 0)
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("%q repeated: %v", piece, took)
		}
		if len(page.Links) > maxPageLinks {
			t.Errorf("%q repeated: %d links, want at most %d", piece, len(page.Links), maxPageLinks)
		}
	}
}

func TestPageReader_Answers(t *testing.T) {
	requests := 0
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch r.URL.Path {
		case "/moved":
			w.Header().Set("Location", "/new#top")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/nowhere":
			w.WriteHeader(http.StatusFound)
		case "/slow-down":
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer site.Close()
	reader := NewPageReader(site.Client(), 0)

	_, redirectTo, err := reader.Read(t.Context(), mustParseURL(t, site.URL+"/moved"))
	if err != nil || redirectTo == nil || redirectTo.Path != "/new" || requests != 1 {
		t.Errorf("redirect to %v, %v after %d requests; want /new, not followed", redirectTo, err, requests)
	}
	for path, wantErr := range map[string]string{
		"/nowhere":   "redirect without",
		"/slow-down": `Retry-After "120"`,
		"/gone":      "unexpected status 404",
	} {
		_, redirectTo, err := reader.Read(t.Context(), mustParseURL(t, site.URL+path))
		if err == nil || redirectTo != nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: redirect %v, err = %v, want %q", path, redirectTo, err, wantErr)
		}
		if isRateLimited := errors.Is(err, ErrRateLimited); isRateLimited != (path == "/slow-down") {
			t.Errorf("%s: ErrRateLimited is %t", path, isRateLimited)
		}
	}
}

// A nil client is the one the program uses.
func TestPageReader_DefaultClientRefusesAPrivateAddress(t *testing.T) {
	requests := 0
	site := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer site.Close()
	_, _, err := NewPageReader(nil, 0).Read(context.Background(), mustParseURL(t, site.URL))
	if err == nil || !strings.Contains(err.Error(), "is not a public address") || requests != 0 {
		t.Errorf("err = %v after %d requests, want the address refused", err, requests)
	}
}
