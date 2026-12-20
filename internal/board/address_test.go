package board

import (
	"net/url"
	"strings"
	"testing"

	"gogetjob/internal/source"
)

// slugCheckers are the clients that check the form of a slug. The clients of
// the other ATSs take any slug.
func slugCheckers() map[string]source.Source {
	return map[string]source.Source{
		"personio": source.NewPersonio(nil, 0),
		"workday":  source.NewWorkday(nil, 0, nil),
		"jsonld":   source.NewJSONLD(nil, 0, source.JSONLDConfig{}),
	}
}

// mustParse is url.Parse for an address of a test.
func mustParse(t *testing.T, address string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// The table of issue #103. All companies are made up.
func TestReadAddress_KnowsTheBoardsOfEveryClient(t *testing.T) {
	tests := []struct {
		address           string // without "https://"
		wantATS, wantSlug string
	}{
		{"boards.greenhouse.io/example-co", "greenhouse", "example-co"},
		{"job-boards.greenhouse.io/example-co", "greenhouse", "example-co"},
		{"boards.greenhouse.io/embed/job_board?for=example-co", "greenhouse", "example-co"},
		{"job-boards.greenhouse.io/embed/job_board?for=example-co", "greenhouse", "example-co"},
		{"boards.greenhouse.io/embed/job_board/js?for=example-co", "greenhouse", "example-co"},
		{"jobs.lever.co/example-co", "lever", "example-co"},
		{"jobs.ashbyhq.com/example-co", "ashby", "example-co"},
		{"example-co.jobs.personio.de", "personio", "example-co"},
		{"example-co.jobs.personio.com", "personio", "example-co"},
		{"jobs.smartrecruiters.com/ExampleCo", "smartrecruiters", "ExampleCo"},
		{"careers.smartrecruiters.com/ExampleCo", "smartrecruiters", "ExampleCo"},
		{"example.wd5.myworkdayjobs.com/ExampleCareers", "workday", "example/wd5/ExampleCareers"},
		{"example.wd5.myworkdayjobs.com/en-US/ExampleCareers", "workday", "example/wd5/ExampleCareers"},
		// --- not in the table: a page below the board, and other spellings ---
		{"jobs.lever.co/example-co/0000-1111/apply", "lever", "example-co"},
		{"example-co.jobs.personio.de/job/17", "personio", "example-co"},
		{"example.wd5.myworkdayjobs.com/en-US/ExampleCareers/job/Oslo/Engineer_JR1", "workday", "example/wd5/ExampleCareers"},
		{"Jobs.Lever.co/Example-Co", "lever", "Example-Co"},
		{"jobs.lever.co./example-co", "lever", "example-co"},
		{"jobs.ashbyhq.com/Example%20Labs", "ashby", "Example Labs"},
	}
	for _, tt := range tests {
		path, query, hasQuery := strings.Cut(tt.address, "?")
		withTrailingSlash, withQuery := path+"/", tt.address+"?source=website"
		if hasQuery {
			withTrailingSlash, withQuery = path+"/?"+query, tt.address+"&source=website"
		}
		for _, address := range []string{tt.address, "www." + tt.address, withTrailingSlash, withQuery} {
			ats, slug, isBoard := ReadAddress(slugCheckers(), mustParse(t, "https://"+address))
			if !isBoard || ats != tt.wantATS || slug != tt.wantSlug {
				t.Errorf("%s: %q %q %t, want %q %q true", address, ats, slug, isBoard, tt.wantATS, tt.wantSlug)
			}
		}
	}
}

func TestReadAddress_RefusesWhatIsNoBoard(t *testing.T) {
	tests := []struct{ name, address string }{
		// --- another site ---
		{"a job page of another site", "https://www.example.com/jobs/17"},
		{"the ATS in the path only", "https://example.com/jobs.lever.co/example-co"},
		{"a host that only ends like the ATS", "https://notjobs.lever.co/example-co"},
		{"a host that only starts like the ATS", "https://jobs.lever.co.example.com/example-co"},
		{"a host without the dot before the ATS", "https://examplejobs.personio.de"},
		{"a password in the address, which would be stored", "https://me:secret@jobs.lever.co/example-co"},
		{"no web address", "mailto:jobs@example.com"},
		// --- an ATS page without a slug ---
		{"greenhouse home page", "https://boards.greenhouse.io/"},
		{"greenhouse embed without a company", "https://boards.greenhouse.io/embed/job_board"},
		{"lever home page", "https://jobs.lever.co"},
		{"ashby home page", "https://jobs.ashbyhq.com/?source=website"},
		{"personio without a company", "https://jobs.personio.de/"},
		{"smartrecruiters home page", "https://careers.smartrecruiters.com/"},
		{"smartrecruiters apply form, whose path starts with no company", "https://jobs.smartrecruiters.com/oneclick-ui/company/ExampleCo/publication/1"},
		{"workday without a site", "https://example.wd5.myworkdayjobs.com/"},
		{"workday with only the language", "https://example.wd5.myworkdayjobs.com/en-US"},
		{"workday API, whose path starts with no site", "https://example.wd5.myworkdayjobs.com/wday/cxs/example/ExampleCareers/jobs"},
		{"ashby API", "https://jobs.ashbyhq.com/api/graphql"},
		{"workday without the data center", "https://example.myworkdayjobs.com/ExampleCareers"},
		// --- a slug its client refuses, or no client could use ---
		{"personio slug with a bad character", "https://example_co.jobs.personio.de"},
		{"two labels before personio", "https://a.b.jobs.personio.de"},
		{"workday site with a bad character", "https://example.wd5.myworkdayjobs.com/Example%20Careers"},
		{"a slash inside the slug", "https://jobs.lever.co/a%2Fb"},
		{"a path that climbs", "https://jobs.lever.co/../example-co"},
		{"a hidden character", "https://jobs.lever.co/example%1b[31m"},
		{"a line separator, which is not a control character", "https://jobs.lever.co/exa%E2%80%A8mple"},
		{"an endless slug", "https://jobs.lever.co/" + strings.Repeat("a", 501)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if ats, slug, isBoard := ReadAddress(slugCheckers(), mustParse(t, tt.address)); isBoard {
				t.Errorf("%s is %s %q, want no board", tt.address, ats, slug)
			}
		})
	}
}
