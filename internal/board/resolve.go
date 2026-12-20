package board

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"gogetjob/internal/source"
	"gogetjob/internal/util"
)

// DefaultResolveMaxRequests is Resolver.MaxRequests when the config file does
// not set it (discover.resolve_max_requests).
const DefaultResolveMaxRequests = 5

// maxCareersPages is how many careers pages of one website are read.
const maxCareersPages = 3

// Resolver finds the job board of a company from its website (#103).
type Resolver struct {
	Sources     map[string]source.Source // the ATS clients, which check the form of a slug
	Pages       *source.PageReader
	Pacer       *source.RequestPacer // the pause between two requests; nil = none
	MaxRequests int                  // for one website, redirects too
}

// Resolution is what a website says about its job board.
type Resolution struct {
	ATS, Slug   string  // the board; "" = none found
	Name        string  // title of the first page, else the website's host; "" when the address itself is a board
	JobSystem   string  // without a board: host of the job system that the pages point to, as they wrote it; "" = none
	UnreadPages []error // without a board: the careers pages that could not be read, and why

	// Without a board: where its jobs are, "" = not known. Both without "#part".
	JobSystemPage string // the page of the company on JobSystem
	CareersPage   string // on the company's own site
}

// Resolve looks for the board of website, an https address:
//
//  1. the address itself is a board;
//  2. a link, frame or script on the page names one, the first one counts;
//  3. the same on at most maxCareersPages careers pages of the same site, also
//     ones that only a careers page links to;
//  4. one of these pages is itself a job list the JSON-LD client can read.
//
// No board is no error. A website whose first page cannot be read is one.
func (r Resolver) Resolve(ctx context.Context, website string) (Resolution, error) {
	address, err := url.Parse(website)
	if err != nil {
		return Resolution{}, errors.New("not a web address") // the error of Parse repeats it, with a password in it
	}
	// 1. The address itself.
	if ats, slug, isBoard := ReadAddress(r.Sources, address); isBoard {
		return Resolution{ATS: ats, Slug: slug}, nil
	}

	search := websiteSearch{Resolver: r, sites: []string{siteOf(address)}, toRead: []*url.URL{address}}
	search.found.Name = siteOf(address)
	ctx = source.WithRequestPacer(ctx, r.Pacer)
	for i := 0; i < len(search.toRead); i++ { // readPage makes toRead longer
		// 2. and 3. The page names a board.
		err := search.readPage(ctx, search.toRead[i], i == 0)
		if search.found.ATS != "" {
			return Resolution{ATS: search.found.ATS, Slug: search.found.Slug, Name: search.found.Name}, nil
		}
		if err == nil {
			continue
		}
		if i == 0 || ctx.Err() != nil {
			return Resolution{}, err
		}
		search.found.UnreadPages = append(search.found.UnreadPages, err)
		if errors.Is(err, source.ErrRateLimited) || errors.Is(err, errNoRequestLeft) {
			break
		}
	}
	// 4. A page is a job list.
	if search.jobList != "" {
		return Resolution{ATS: "jsonld", Slug: search.jobList, Name: search.found.Name}, nil
	}
	search.found.CareersPage = search.careersPage()
	return search.found, nil
}

// errNoRequestLeft ends a search: it has sent MaxRequests requests.
var errNoRequestLeft = errors.New("the limit of requests is reached")

// websiteSearch is one Resolve.
type websiteSearch struct {
	Resolver
	sites            []string   // hosts that are the website, without "www."
	toRead           []*url.URL // the website, then at most maxCareersPages careers pages, in the order they were found
	requestsSent     int
	found            Resolution
	jobList          string // address of a page that is a job list; "" = none yet
	isCareersJobList bool   // jobList is a careers page: no other one is better
}

// readPage reads the page at address, over its redirects, and saves what it
// says about the board. An address that is a board is not asked.
func (s *websiteSearch) readPage(ctx context.Context, address *url.URL, isFirst bool) error {
	for {
		if s.foundBoard(address) {
			return nil
		}
		if isJobSite(address) {
			return fmt.Errorf("%s: shows the jobs of many companies, such a site is not read", shownAddress(address))
		}
		if s.requestsSent >= s.MaxRequests {
			return fmt.Errorf("%s: %w: %d requests", shownAddress(address), errNoRequestLeft, s.MaxRequests)
		}
		s.requestsSent++
		page, redirectTo, err := s.Pages.Read(ctx, address)
		if err != nil {
			return fmt.Errorf("%s: %w", shownAddress(address), err)
		}
		if redirectTo == nil {
			s.searchPage(page, isFirst)
			return nil
		}
		// Where a careers page leads to is a job system, except that a move of
		// the whole website keeps the path.
		if !isFirst || isAboutJobs(address.Path) && redirectTo.Path != address.Path {
			s.noteJobSystem(source.PageLink{URL: redirectTo, Text: "careers"})
		}
		if isFirst {
			s.sites = append(s.sites, siteOf(redirectTo)) // the company moved to this host
		}
		address = redirectTo
	}
}

// shownAddress returns address for an error: without its password, and cut off
// so that the reason after it is still read.
func shownAddress(address *url.URL) string {
	return util.Truncate(address.Redacted(), 300)
}

// careersPage returns the first careers page of the website that can be stored,
// which may be the website itself; "" = none.
func (s *websiteSearch) careersPage() string {
	for i, page := range s.toRead {
		if i == 0 && !isAboutJobs(page.Path) {
			continue
		}
		if address := storableAddress(page); address != "" {
			return address
		}
	}
	return ""
}

// searchPage looks for a board on page, else it saves its careers links, the
// job system it points to, and whether it is a job list.
func (s *websiteSearch) searchPage(page source.Page, isFirst bool) {
	if isFirst && page.Title != "" {
		s.found.Name = page.Title
	}
	for _, link := range page.Links {
		if s.foundBoard(link.URL) {
			return
		}
	}

	for _, link := range page.Links {
		if link.IsScript {
			continue
		}
		s.noteJobSystem(link)
		if link.URL.Scheme == "http" { // an old link; only https is asked
			link.URL.Scheme, link.URL.Host = "https", strings.TrimSuffix(link.URL.Host, ":80")
		}
		if len(s.toRead) <= maxCareersPages && s.isOnSite(link.URL) && link.URL.Scheme == "https" && isAboutJobs(link.Text, link.URL.Path) && !s.isKnown(link.URL, page.URL) {
			s.toRead = append(s.toRead, link.URL)
		}
	}

	isCareersPage := !isFirst || isAboutJobs(page.URL.Path)
	if s.jobList == "" || isCareersPage && !s.isCareersJobList {
		if isJobList(page, isCareersPage) {
			s.jobList, s.isCareersJobList = page.URL.String(), isCareersPage
		}
	}
}

// isJobList reports whether the JSON-LD client can read page as its list. A
// list on another page than a careers page may be one of products or news, so
// one of its addresses must be about jobs.
func isJobList(page source.Page, isCareersPage bool) bool {
	listURL := page.URL.String()
	jobURLs, err := page.ListJobURLs()
	if err != nil || len(jobURLs) == 0 || namesOnlyItsOwnPage(listURL, jobURLs) || !isUsableSlug(listURL) {
		return false
	}
	return isCareersPage || slices.ContainsFunc(jobURLs, func(jobURL string) bool { return isAboutJobs(jobURL) })
}

// foundBoard saves the board that address names, and reports whether it does.
func (s *websiteSearch) foundBoard(address *url.URL) bool {
	ats, slug, isBoard := ReadAddress(s.Sources, address)
	if isBoard {
		s.found.ATS, s.found.Slug = ats, slug
	}
	return isBoard
}

// pageKey is the same text for every way to write the address of one page: with
// or without "www." or a slash at the end.
func pageKey(address *url.URL) string {
	return siteOf(address) + strings.TrimSuffix(address.EscapedPath(), "/") + "?" + address.RawQuery
}

// isKnown reports whether link is the page it stands on or in toRead already.
func (s *websiteSearch) isKnown(link, page *url.URL) bool {
	isLink := func(other *url.URL) bool { return pageKey(other) == pageKey(link) }
	return isLink(page) || slices.ContainsFunc(s.toRead, isLink)
}

// jobSites are sites where many companies show their jobs: no job system of
// one company, and never asked.
var jobSites = []string{"linkedin.com", "indeed.com", "glassdoor.com", "glassdoor.de", "xing.com", "kununu.com", "facebook.com"}

// isJobSite reports whether address is on one of jobSites.
func isJobSite(address *url.URL) bool {
	return slices.ContainsFunc(jobSites, func(site string) bool { return isSameSite(siteOf(address), site) })
}

// noteJobSystem saves the host and the address of link when it is the first one
// of another site that is about jobs. "Join" alone does not count there: it is
// more often a newsletter or a chat. A host without a dot is none: "https://lever/"
// would give the system the name of a client.
func (s *websiteSearch) noteJobSystem(link source.PageLink) {
	host := siteOf(link.URL)
	isWebAddress := strings.Contains(host, ".") && (link.URL.Scheme == "https" || link.URL.Scheme == "http")
	if s.found.JobSystem != "" || !isWebAddress || s.isOnSite(link.URL) || isJobSite(link.URL) {
		return
	}
	if words := strings.ToLower(link.Text + " " + host + " " + link.URL.Path); jobWords.MatchString(splitAddressWords.Replace(words)) {
		s.found.JobSystem, s.found.JobSystemPage = link.URL.Hostname(), companyPage(link.URL)
	}
}

var (
	// jobWords and joinWord are the words of a careers link, also inside a
	// longer word ("/ourcareers", "/joinus"). Not counted: "bestellen" (to
	// order), "joint".
	jobWords = regexp.MustCompile(`career|jobs|karriere|\b(?:offene)?stellen|vacatures|work ?with ?us`)
	joinWord = regexp.MustCompile(`\bjoin(?:\b|us|our|ing)`)
	// splitAddressWords makes words of "/work-with-us" and "open_jobs".
	splitAddressWords = strings.NewReplacer("-", " ", "_", " ")
)

// isAboutJobs reports whether one of texts has a word of a careers link.
func isAboutJobs(texts ...string) bool {
	words := splitAddressWords.Replace(strings.ToLower(strings.Join(texts, " ")))
	return jobWords.MatchString(words) || joinWord.MatchString(words)
}

// siteOf returns the host of address in lower case, without "www." and without
// the dot that may end a host name ("example.com.").
func siteOf(address *url.URL) string {
	return strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(address.Hostname()), "."), "www.")
}

// isOnSite reports whether address is on the website or a subdomain of it.
func (s *websiteSearch) isOnSite(address *url.URL) bool {
	host := siteOf(address)
	return slices.ContainsFunc(s.sites, func(site string) bool { return isSameSite(host, site) })
}

// isSameSite reports whether host is site or a subdomain of it.
func isSameSite(host, site string) bool {
	return host == site || strings.HasSuffix(host, "."+site)
}
