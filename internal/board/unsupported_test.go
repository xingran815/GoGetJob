package board

// Rules of a website whose jobs are in a system without a client (issue #104):
//
//	system   the registered name of the host that shows the jobs, or "custom"
//	address  where the jobs are: on the job system, else the careers page
//	later    an address that a new client knows becomes a board

import (
	"strings"
	"testing"

	"gogetjob/internal/source"
)

func TestSystemName(t *testing.T) {
	for host, want := range map[string]string{
		"":                          "custom",
		"jobs.example-ats.test":     "example-ats.test",
		"example-ats.test":          "example-ats.test",
		"a.b.Example-ATS.test.":     "example-ats.test",
		"jobs.example-ats.co.uk":    "example-ats.co.uk",
		"example-ats.co.uk":         "example-ats.co.uk",
		"jobs.co.test":              "co.test", // "co" is part of the ending only before a country
		"jobs.example.de":           "example.de",
		"192.0.2.17":                "192.0.2.17",
		"jobs.example\u009b2J.test": "custom",
	} {
		if got := (Resolution{JobSystem: host}).SystemName(); got != want {
			t.Errorf("system of %q = %q, want %q", host, got, want)
		}
	}
}

func TestResolve_SaysWhereTheJobsAreWhenThereIsNoBoard(t *testing.T) {
	const jobSystemPage = "https://jobs.example-ats.test/example-co"
	const careersLink = `<a href="/careers#open">Careers</a>`
	tests := []struct {
		name              string
		website           string
		pages             map[string]string
		wantJobSystemPage string
		wantCareersPage   string
	}{
		{"nothing points anywhere", homeURL, map[string]string{homeURL: ""}, "", ""},
		{"a careers page on the own site", homeURL, map[string]string{homeURL: careersLink, careersURL: ""}, "", careersURL},
		{"the first of two careers pages", homeURL, map[string]string{homeURL: careersLink + `<a href="/jobs">Jobs</a>`}, "", careersURL},
		{"the website is the careers page", careersURL, map[string]string{careersURL: `<a href="/jobs">Jobs</a>`}, "", careersURL},
		{"a careers page that links to a job system", homeURL, map[string]string{homeURL: careersLink, careersURL + "#open": `<a href="` + jobSystemPage + `#all">Jobs</a>`}, jobSystemPage, careersURL},
		{"a careers page that leads to a job system", homeURL, map[string]string{homeURL: careersLink, careersURL + "#open": "→ " + jobSystemPage}, jobSystemPage, careersURL},
		{"a company with its own host on the job system", homeURL, map[string]string{homeURL: `<a href="https://example-co.example-ats.test">Jobs</a>`}, "https://example-co.example-ats.test", ""},
		{"the home page of a job system names no company", homeURL, map[string]string{homeURL: `<a href="https://www.example-ats.test/">Jobs</a>`}, "", ""},
		{"a home page with the company in the query", homeURL, map[string]string{homeURL: `<a href="https://example-ats.test/?jobs=example-co">Jobs</a>`}, "https://example-ats.test/?jobs=example-co", ""},
		{"an endless address is not kept", homeURL, map[string]string{homeURL: `<a href="` + jobSystemPage + strings.Repeat("a", 500) + `">Jobs</a>`}, "", ""},
		{"a host without a dot is no job system", homeURL, map[string]string{homeURL: `<a href="https://jsonld/careers">Jobs</a>`}, "", ""},
		{"a careers page with a password is not kept", homeURL, map[string]string{homeURL: `<a href="https://me:secret@www.example.com/careers">Careers</a>`}, "", ""},
		{"nor one with a hidden character", homeURL, map[string]string{homeURL: "<a href='/careers?x=\u009b2J'>Careers</a><a href='/careers?x=\u202e'>Careers</a>"}, "", ""},
		{"nor an endless one: the next one counts", homeURL, map[string]string{homeURL: `<a href="/careers?` + strings.Repeat("a", 3000) + `">Careers</a><a href="/jobs">Jobs</a>`}, "", homeURL + "jobs"},
		{"an address with a password is not kept", homeURL, map[string]string{homeURL: `<a href="https://me:secret@jobs.example-ats.test/example-co">Jobs</a>`}, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			web := &fakeWeb{pages: tt.pages}
			got, err := web.resolver().Resolve(t.Context(), tt.website)
			if err != nil || got.ATS != "" || got.JobSystemPage != tt.wantJobSystemPage || got.CareersPage != tt.wantCareersPage {
				t.Errorf("got %+v, %v; want no board, job system page %q and careers page %q", got, err, tt.wantJobSystemPage, tt.wantCareersPage)
			}
		})
	}
}

func TestReadUnsupported(t *testing.T) {
	sources := slugCheckers()
	sources["lever"] = source.NewLever(nil, 0)
	tests := []struct {
		name, system, address string
		wantATS, wantSlug     string // "" = still no board
	}{
		{"an address that is a board now", "example-ats.test", "https://jobs.lever.co/example-co/jobs", "lever", "example-co"},
		{"also of a website on its own", "custom", "https://example-co.jobs.personio.de/", "personio", "example-co"},
		{"an address that is no board", "example-ats.test", "https://jobs.example-ats.test/example-co", "", ""},
		{"a system that is a known ATS now", "lever", "example-co", "lever", "example-co"},
		{"a known ATS, but the address names no slug", "lever", "https://www.example.com/careers", "", ""},
		{"a system whose slug is an address", "jsonld", "https://www.example.com/careers", "jsonld", "https://www.example.com/careers"},
		{"a known ATS whose client refuses the slug", "workday", "example-co", "", ""},
		{"an unknown ATS with a slug", "example-ats.test", "example-co", "", ""},
		{"a broken address", "custom", "https://exa mple/%zz", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ats, slug, isBoard := ReadUnsupported(sources, tt.system, tt.address)
			if ats != tt.wantATS || slug != tt.wantSlug || isBoard != (tt.wantATS != "") {
				t.Errorf("got %q %q %t, want %q %q", ats, slug, isBoard, tt.wantATS, tt.wantSlug)
			}
		})
	}
}

func TestIsSamePage(t *testing.T) {
	for _, other := range []string{"https://example.com", "http://Example.com/", "https://www.example.com/#top"} {
		if !IsSamePage("https://www.example.com/", other) {
			t.Errorf("%s is another page than www.example.com, want the same", other)
		}
	}
	for _, other := range []string{"https://example.com/about", "https://example.org", "https://jobs.example.com", "https://example.com/?company=2", "https://%zz", ""} {
		if IsSamePage("https://www.example.com/", other) {
			t.Errorf("%q is the same page as www.example.com, want another", other)
		}
	}
	if !IsSameHost("https://www.example.com/a", "https://example.com/b") || IsSameHost("https://a.test/", "https://b.test/") || IsSameHost("", "") {
		t.Error("IsSameHost: want the host to decide, and no address to have none")
	}
}
