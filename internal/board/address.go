package board

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"gogetjob/internal/source"
)

// maxSlugLength is the longest slug taken from a website, in characters.
const maxSlugLength = 500

// hostATS are the hosts where the path begins with the slug.
var hostATS = map[string]string{
	"boards.greenhouse.io":        "greenhouse",
	"job-boards.greenhouse.io":    "greenhouse",
	"jobs.lever.co":               "lever",
	"jobs.ashbyhq.com":            "ashby",
	"jobs.smartrecruiters.com":    "smartrecruiters",
	"careers.smartrecruiters.com": "smartrecruiters",
}

// notSlugs are first words of a path on these hosts that name no company.
var notSlugs = map[string]bool{
	"embed":       true, // greenhouse, for a board inside another page
	"oneclick-ui": true, // smartrecruiters, the apply form
	"wday":        true, // workday, its API
	"api":         true, // ashby, its API
}

var (
	// workdayHost matches "example.wd5.myworkdayjobs.com": tenant, data center.
	workdayHost = regexp.MustCompile(`^([^.]+)\.(wd[0-9]+)\.myworkdayjobs\.com$`)
	// workdayLanguage matches the "en-US" that may stand before the site.
	workdayLanguage = regexp.MustCompile(`^[a-z]{2}-[A-Za-z]{2}$`)
)

// ReadAddress returns the board that address names, also when it is a page
// below the board. It sends no request. The slug has passed the check of its
// client in sources (CheckSlug).
//
//	https://jobs.lever.co/example-co/0000-1111                     → lever     example-co
//	https://boards.greenhouse.io/embed/job_board?for=example-co    → greenhouse example-co
//	https://example-co.jobs.personio.de                            → personio  example-co
//	https://example.wd5.myworkdayjobs.com/en-US/ExampleCareers     → workday   example/wd5/ExampleCareers
func ReadAddress(sources map[string]source.Source, address *url.URL) (ats, slug string, isBoard bool) {
	host := siteOf(address)
	path := strings.Split(strings.Trim(address.EscapedPath(), "/"), "/")
	workday := workdayHost.FindStringSubmatch(host)
	personioSlug, isPersonio := strings.CutSuffix(host, ".jobs.personio.de")
	if !isPersonio {
		personioSlug, isPersonio = strings.CutSuffix(host, ".jobs.personio.com")
	}

	switch {
	case hostATS[host] == "greenhouse" && path[0] == "embed":
		ats, slug = "greenhouse", address.Query().Get("for")
	case hostATS[host] != "":
		ats, slug = hostATS[host], pathWord(path[0])
	case isPersonio:
		ats, slug = "personio", personioSlug
	case workday != nil:
		if workdayLanguage.MatchString(path[0]) {
			path = append(path[1:], "") // "" when the language stands alone
		}
		ats, slug = "workday", workday[1]+"/"+workday[2]+"/"+pathWord(path[0])
	}
	if ats == "" || address.User != nil || !isSlugOf(sources, ats, slug) {
		return "", "", false
	}
	return ats, slug, true
}

// isSlugOf reports whether slug, found on a website, can name a board of ats.
func isSlugOf(sources map[string]source.Source, ats, slug string) bool {
	mayHaveSlash := ats == "workday" || ats == "jsonld"
	return isUsableSlug(slug) && (mayHaveSlash || !strings.Contains(slug, "/")) && CheckSlug(sources, ats, slug) == nil
}

// pathWord returns one part of a path without its escapes, "" when it names no
// company.
func pathWord(escaped string) string {
	word, err := url.PathUnescape(escaped)
	if err != nil || notSlugs[word] {
		return ""
	}
	return word
}

// isUsableSlug reports whether a slug found on a website can be stored and
// asked for, whatever its ATS: not empty, not endless, no "..", nothing hidden,
// no line separator.
func isUsableSlug(slug string) bool {
	isHidden := func(r rune) bool {
		return r == utf8.RuneError || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	}
	return strings.TrimSpace(slug) == slug && slug != "" && slug != "." && slug != ".." &&
		utf8.RuneCountInString(slug) <= maxSlugLength && !strings.ContainsFunc(slug, isHidden)
}
