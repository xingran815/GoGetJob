package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Workday has no official public API. Its careers sites call an internal
// JSON API that needs no login:
//
//	POST https://{tenant}.{wdN}.myworkdayjobs.com/wday/cxs/{tenant}/{site}/jobs
//	     {"limit":20,"offset":0,"searchText":"","appliedFacets":{}}
//	GET  https://{tenant}.{wdN}.myworkdayjobs.com/wday/cxs/{tenant}/{site}{externalPath}
//
// A company is three values, written as one slug: "tenant/wdN/site", for
// example "acme/wd1/AcmeCareers".
//
// Five facts decide the design:
//
//  1. A page holds at most 20 jobs and takes about a second. A whole board
//     is slow, and past job 2,000 it cannot be listed at all.
//  2. The server can filter by country. So Fetch returns only the jobs in
//     the wanted countries (the pre-filter's location.keep words):
//
//     page 1, no filter ─▶ total, facets (the board's filters)
//     find the country facet ─▶ ids of the wanted countries
//     page 1 again, with these ids ─▶ the filtered total
//     pages at offset 20, 40, ... until that total is reached
//
//     A job that leaves the filter is delisted, like a job that is closed.
//     That also happens when a word is taken off location.keep.
//  3. Only the first page says how many jobs there are; later pages say
//     total 0. And a page after the end is the first page again, not an
//     empty page. So the end of the list is the first page's total.
//  4. The list has no description. Fetch returns jobs with an empty
//     Description; FetchDetail asks for one job's text.
//  5. A board needs many requests, so the client asks the poller for a
//     longer deadline (FetchTimeout).

const (
	workdayPageSize     = 20              // the API's maximum; more answers 400
	workdayTotalCap     = 2000            // the API never reports a higher total: the list is cut off there
	workdayFetchTimeout = 5 * time.Minute // deadline for one board: up to 100 pages of about a second each
)

// workdayBoard is a parsed slug: one careers site of one company.
type workdayBoard struct {
	tenant     string // "acme": the company's name inside Workday
	dataCenter string // "wd1": which Workday host serves the company
	site       string // "AcmeCareers": one company can have several sites
}

// workdayListRequest is the JSON body of a list request.
type workdayListRequest struct {
	Limit         int                 `json:"limit"`
	Offset        int                 `json:"offset"`
	SearchText    string              `json:"searchText"`    // always ""; searching is not used
	AppliedFacets map[string][]string `json:"appliedFacets"` // facetParameter → value ids; {} = no filter
}

// workdayFacet is one filter of a board ("Country", "Job Category", ...)
// or one of the values inside it. The API nests them:
//
//	facet    {facetParameter: "Country", values: [value, value, ...]}
//	value    {descriptor: "Japan", id: "abc123", count: 35}
//	group    {facetParameter: "locationMainGroup", values: [facet, facet]}
//
// A group is a facet whose values are facets again, so one type fits all.
type workdayFacet struct {
	FacetParameter string         `json:"facetParameter"` // the key for appliedFacets; empty on a value
	Descriptor     string         `json:"descriptor"`     // the name people see: "Country", "Japan"
	ID             string         `json:"id"`             // only on a value: what appliedFacets wants
	Count          int            `json:"count"`          // only on a value: jobs with this value
	Values         []workdayFacet `json:"values"`
}

// workdayPosting is one item of the list.
type workdayPosting struct {
	Title         string   `json:"title"`
	ExternalPath  string   `json:"externalPath"`  // "/job/Some-Place/Some-Title_JR1001"; ends in the job's id
	LocationsText string   `json:"locationsText"` // "Some Place" or "2 Locations"
	PostedOn      string   `json:"postedOn"`      // "Posted 3 Days Ago"
	BulletFields  []string `json:"bulletFields"`  // usually the job's id again; kept for later analysis
}

// workdayListPage is one answer of the list request.
//
// Total and JobPostings are pointers so that a missing field (nil) can be
// told from a real 0 or an empty list: a 200 answer of another shape must
// not pass as an empty board.
type workdayListPage struct {
	Total       *int              `json:"total"` // real only on the first page; 0 on later pages
	JobPostings *[]workdayPosting `json:"jobPostings"`
	Facets      []workdayFacet    `json:"facets"`
}

// checkedWorkdayListPage is a list page whose two fields were present.
type checkedWorkdayListPage struct {
	Total       int
	JobPostings []workdayPosting
	Facets      []workdayFacet
}

// workdayCountry is how the detail answer names a country.
type workdayCountry struct {
	Descriptor string `json:"descriptor"` // "Japan"
	ID         string `json:"id"`
	Alpha2Code string `json:"alpha2Code"` // "DE"; only inside jobRequisitionLocation
}

// workdayPostingDetail is the answer of the detail request. Only
// jobDescription is used; the rest is kept for later analysis.
type workdayPostingDetail struct {
	JobPostingInfo struct {
		ID                     string         `json:"id"`
		Title                  string         `json:"title"`
		JobDescription         string         `json:"jobDescription"` // HTML
		Location               string         `json:"location"`
		AdditionalLocations    []string       `json:"additionalLocations"`
		PostedOn               string         `json:"postedOn"`
		StartDate              string         `json:"startDate"` // a real date: "2026-11-26"
		TimeType               string         `json:"timeType"`  // "Full time"
		JobReqID               string         `json:"jobReqId"`
		JobPostingID           string         `json:"jobPostingId"`
		Country                workdayCountry `json:"country"`
		RemoteType             string         `json:"remoteType"`
		ExternalURL            string         `json:"externalUrl"`
		JobRequisitionLocation struct {
			Descriptor string         `json:"descriptor"`
			Country    workdayCountry `json:"country"`
		} `json:"jobRequisitionLocation"`
	} `json:"jobPostingInfo"`
	HiringOrganization struct {
		Name string `json:"name"`
	} `json:"hiringOrganization"`
}

// Workday fetches jobs from Workday careers sites. It follows the
// SmartRecruiters client: a paged list without description, plus FetchDetail.
type Workday struct {
	httpClient   *http.Client
	maxBodyBytes int64
	locationKeep []string         // the pre-filter's location.keep words; empty = read whole boards
	now          func() time.Time // clock for PostedAt; tests set a fixed one
}

// compile-time interface checks
var _ Source = (*Workday)(nil)
var _ DetailFetcher = (*Workday)(nil)
var _ SlowSource = (*Workday)(nil)

// NewWorkday returns a Workday client. A nil httpClient gets one with a
// 10 second timeout (for one request); maxBodyBytes <= 0 means
// DefaultMaxBodyBytes.
//
// locationKeep are the pre-filter's location.keep words ("japan",
// "remote", "tokyo", ...). Fetch returns only jobs in a country whose name
// contains one of them. With an empty list Fetch reads the whole board.
func NewWorkday(httpClient *http.Client, maxBodyBytes int64, locationKeep []string) *Workday {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	return &Workday{
		httpClient:   httpClient,
		maxBodyBytes: maxBodyBytes,
		locationKeep: locationKeep,
		now:          time.Now,
	}
}

// Name returns "workday", the companies.ats value for this source.
func (w *Workday) Name() string {
	return "workday"
}

// FetchTimeout is the deadline for fetching one board: longer than the
// poll's default, because a board is read 20 jobs at a time.
func (w *Workday) FetchTimeout() time.Duration {
	return workdayFetchTimeout
}

// CheckSlug reports whether slug has the three parts "tenant/wdN/site",
// like "acme/wd1/AcmeCareers". It sends no request: a well-formed slug of
// a board that does not exist still passes.
func (w *Workday) CheckSlug(slug string) error {
	_, err := parseWorkdaySlug(slug)
	return err
}

// Fetch returns the jobs of the board named slug ("tenant/wdN/site") that
// are in a wanted country, with an empty Description (see the header
// comment). Like the other sources, any failure returns a nil slice and an
// error; no job, or no wanted country on the board, returns an empty slice
// and nil.
//
// Any doubt about the list fails the whole fetch: a half-read board would
// delist every job that is missing.
func (w *Workday) Fetch(ctx context.Context, slug string) ([]Job, error) {
	board, err := parseWorkdaySlug(slug)
	if err != nil {
		return nil, fmt.Errorf("workday %s: %w", slug, err)
	}

	// 1. The first page without filter: is the board there, and which
	// filters does it have?
	noFilter := map[string][]string{}
	firstPage, err := w.fetchListPage(ctx, board, 0, noFilter)
	if err != nil {
		return nil, fmt.Errorf("workday %s: %w", slug, err)
	}
	if firstPage.Total == 0 && len(firstPage.JobPostings) == 0 {
		return []Job{}, nil // an empty board
	}

	// 2. With wanted countries: ask for the first page again, filtered.
	appliedFacets := noFilter
	if len(w.locationKeep) > 0 {
		wanted, err := w.findWantedCountries(slug, firstPage)
		if err != nil {
			return nil, fmt.Errorf("workday %s: %w", slug, err)
		}
		if len(wanted.ids) == 0 {
			return []Job{}, nil // the company has no job in a wanted country
		}
		appliedFacets = map[string][]string{wanted.facetParameter: wanted.ids}
		firstPage, err = w.fetchListPage(ctx, board, 0, appliedFacets)
		if err != nil {
			return nil, fmt.Errorf("workday %s: %w", slug, err)
		}
		if err := wanted.checkFilteredTotal(firstPage.Total); err != nil {
			return nil, fmt.Errorf("workday %s: %w", slug, err)
		}
	}

	// 3. Read the rest of the list, page by page.
	jobs, err := w.readAllPages(ctx, board, appliedFacets, firstPage)
	if err != nil {
		return nil, fmt.Errorf("workday %s: %w", slug, err)
	}
	return jobs, nil
}

// FetchDetail fetches the description of one job. The request is built
// from ref.URL, the job's public page, which must be on this board. Any
// failure returns a zero Detail: ErrNotFound when the job is gone (404),
// ErrRateLimited on 429.
func (w *Workday) FetchDetail(ctx context.Context, slug string, ref JobRef) (Detail, error) {
	board, err := parseWorkdaySlug(slug)
	if err != nil {
		return Detail{}, fmt.Errorf("workday %s: %w", slug, err)
	}

	// "https://acme.wd1.myworkdayjobs.com/AcmeCareers" + "/job/Some-Place/Some-Title_JR1001"
	externalPath, isOnBoard := strings.CutPrefix(ref.URL, board.jobPagesURL())
	if !isOnBoard || !strings.HasPrefix(externalPath, "/") || len(externalPath) < 2 {
		return Detail{}, fmt.Errorf("workday %s: job %s: its URL %q is not a job page of this board (want %s/...)",
			slug, ref.SourceJobID, ref.URL, board.jobPagesURL())
	}

	var posting workdayPostingDetail
	err = w.requestJSON(ctx, http.MethodGet, board.apiURL()+externalPath, nil, &posting)
	if errors.Is(err, ErrNotFound) {
		// ErrNotFound's own text says "board not found"; here it is the job.
		return Detail{}, fmt.Errorf("workday %s: job %s is gone: %w", slug, ref.SourceJobID, err)
	}
	if err != nil {
		return Detail{}, fmt.Errorf("workday %s: job %s: %w", slug, ref.SourceJobID, err)
	}

	description := htmlToLines(posting.JobPostingInfo.JobDescription)
	if description == "" {
		return Detail{}, fmt.Errorf("workday %s: job %s: the description is empty", slug, ref.SourceJobID)
	}
	return Detail{Description: description}, nil
}

// workdaySlugPart is what one of the three slug parts may contain. The
// parts go into a host name and a path, so nothing else is let through.
var workdaySlugPart = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// workdayDataCenter is the middle slug part: "wd" and a number, as in the
// host name acme.wd1.myworkdayjobs.com.
var workdayDataCenter = regexp.MustCompile(`^wd[0-9]+$`)

// parseWorkdaySlug splits "acme/wd1/AcmeCareers" into its three parts.
func parseWorkdaySlug(slug string) (workdayBoard, error) {
	parts := strings.Split(slug, "/")
	if len(parts) != 3 {
		return workdayBoard{}, fmt.Errorf("slug has %d parts, want 3: tenant/wdN/site, like acme/wd1/AcmeCareers", len(parts))
	}
	for _, part := range parts {
		if !workdaySlugPart.MatchString(part) {
			return workdayBoard{}, fmt.Errorf("slug part %q is empty or has a character other than letters, digits, - and _ (form: tenant/wdN/site)", part)
		}
	}
	if !workdayDataCenter.MatchString(parts[1]) {
		return workdayBoard{}, fmt.Errorf("slug part %q is not a Workday data center like wd1 or wd5 (form: tenant/wdN/site)", parts[1])
	}
	return workdayBoard{tenant: parts[0], dataCenter: parts[1], site: parts[2]}, nil
}

// hostURL is "https://acme.wd1.myworkdayjobs.com".
func (board workdayBoard) hostURL() string {
	return "https://" + board.tenant + "." + board.dataCenter + ".myworkdayjobs.com"
}

// apiURL is where the JSON API of the board lives:
// "https://acme.wd1.myworkdayjobs.com/wday/cxs/acme/AcmeCareers".
func (board workdayBoard) apiURL() string {
	return board.hostURL() + "/wday/cxs/" + board.tenant + "/" + board.site
}

// jobPagesURL is where the public job pages of the board live:
// "https://acme.wd1.myworkdayjobs.com/AcmeCareers".
func (board workdayBoard) jobPagesURL() string {
	return board.hostURL() + "/" + board.site
}

// fetchListPage requests the list page that starts at offset, with the
// given filter (facetParameter → value ids; empty = no filter).
func (w *Workday) fetchListPage(ctx context.Context, board workdayBoard, offset int, appliedFacets map[string][]string) (*checkedWorkdayListPage, error) {
	requestBody, err := json.Marshal(workdayListRequest{
		Limit:         workdayPageSize,
		Offset:        offset,
		SearchText:    "",
		AppliedFacets: appliedFacets,
	})
	if err != nil {
		return nil, fmt.Errorf("offset %d: encode request: %w", offset, err)
	}

	var page workdayListPage
	if err := w.requestJSON(ctx, http.MethodPost, board.apiURL()+"/jobs", requestBody, &page); err != nil {
		return nil, fmt.Errorf("offset %d: %w", offset, err)
	}
	if page.Total == nil || page.JobPostings == nil {
		return nil, fmt.Errorf("offset %d: not a job list (total or jobPostings is missing)", offset)
	}
	return &checkedWorkdayListPage{Total: *page.Total, JobPostings: *page.JobPostings, Facets: page.Facets}, nil
}

// requestJSON sends one request (with requestBody as JSON when it is not
// nil) and decodes the JSON answer into result. Its errors have no
// "workday <slug>" prefix; the caller adds it. A 404 (unknown site, or a
// job that is gone) and a 422 (unknown tenant or wrong wdN host) wrap
// ErrNotFound; a 429 wraps ErrRateLimited.
func (w *Workday) requestJSON(ctx context.Context, method, requestURL string, requestBody []byte, result any) error {
	req, err := http.NewRequestWithContext(ctx, method, requestURL, bytes.NewReader(requestBody))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	if requestBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()

	switch statusCode := resp.StatusCode; statusCode {
	case http.StatusTooManyRequests:
		return fmt.Errorf("status %d: %w", statusCode, ErrRateLimited)
	case http.StatusNotFound, http.StatusUnprocessableEntity:
		return fmt.Errorf("status %d: %w", statusCode, ErrNotFound)
	case http.StatusOK:
		// continue
	default:
		return fmt.Errorf("unexpected status %d", statusCode)
	}

	return decodeBody(resp.Body, result, w.maxBodyBytes)
}

// workdayWantedCountries is the country filter for one board, with what
// the board said about it, so the filtered answer can be checked.
type workdayWantedCountries struct {
	facetParameter    string   // the board's name for its country facet: "Country"
	ids               []string // value ids of the wanted countries; empty = none is wanted
	jobsInBiggest     int      // job count of the wanted country with the most jobs
	jobsInAllTogether int      // job counts of all wanted countries added up
}

// findWantedCountries picks, from the facets of the unfiltered first page,
// the countries whose name contains a location.keep word. A board whose
// country facet cannot be found is an error: without the filter the fetch
// would return other jobs than the last one did.
//
// It logs one line per board, so a wanted country that the board spells
// another way can be seen among the "other" names.
func (w *Workday) findWantedCountries(slug string, unfilteredFirstPage *checkedWorkdayListPage) (workdayWantedCountries, error) {
	countryFacet, found := findCountryFacet(unfilteredFirstPage.Facets)
	if !found {
		return workdayWantedCountries{}, fmt.Errorf("no country facet among the board's facets %q, so the wanted countries cannot be asked for",
			facetParameters(unfilteredFirstPage.Facets))
	}

	// Every job has a country, so the counts of the real country facet add
	// up to at least the board's total. A facet that only looks like one
	// (two offices in city states) does not, and "none of its values is
	// wanted" would then delist the whole company.
	jobsInAllCountries := 0
	for _, country := range countryFacet.Values {
		jobsInAllCountries += country.Count
	}
	if jobsInAllCountries < unfilteredFirstPage.Total {
		return workdayWantedCountries{}, fmt.Errorf("facet %s looks like the country facet, but its values cover only %d of %d jobs",
			countryFacet.FacetParameter, jobsInAllCountries, unfilteredFirstPage.Total)
	}

	wanted := workdayWantedCountries{facetParameter: countryFacet.FacetParameter}
	var wantedNames, otherNames []string
	for _, country := range countryFacet.Values {
		if !containsAnyPhrase(country.Descriptor, w.locationKeep) {
			otherNames = append(otherNames, country.Descriptor)
			continue
		}
		if country.ID == "" {
			return workdayWantedCountries{}, fmt.Errorf("country %q in facet %s has no id", country.Descriptor, countryFacet.FacetParameter)
		}
		wanted.ids = append(wanted.ids, country.ID)
		wanted.jobsInBiggest = max(wanted.jobsInBiggest, country.Count)
		wanted.jobsInAllTogether += country.Count
		wantedNames = append(wantedNames, country.Descriptor)
	}
	log.Printf("workday: country filter board=%s facet=%s wanted=%q other=%q",
		slug, countryFacet.FacetParameter, wantedNames, otherNames)
	return wanted, nil
}

// checkFilteredTotal compares the total of the filtered first page with
// the job counts the board gave for the wanted countries a moment before.
// A job counts once per country it is in, so the total must lie between
// the biggest country and all countries added up:
//
//	wanted: Japan 35, Brazil 3  →  the total must be 35 ... 38
//
// A total outside (0 jobs although Japan has 35; or the whole board,
// because the server ignored the filter) is not the list we asked for.
func (wanted workdayWantedCountries) checkFilteredTotal(filteredTotal int) error {
	if filteredTotal < wanted.jobsInBiggest || filteredTotal > wanted.jobsInAllTogether {
		return fmt.Errorf("the filtered list has %d jobs, but the wanted countries in facet %s have between %d and %d",
			filteredTotal, wanted.facetParameter, wanted.jobsInBiggest, wanted.jobsInAllTogether)
	}
	return nil
}

// facetParameters lists the names of all facets, for an error message.
func facetParameters(facets []workdayFacet) []string {
	names := []string{}
	for _, facet := range flattenFacets(facets) {
		names = append(names, facet.FacetParameter)
	}
	return names
}

// findCountryFacet looks for the facet whose values are countries. Boards
// name it differently ("Country", "locationHierarchy1") and some put it
// inside a group, so it is recognised by its values: at least half of them
// are country names. With several such facets the one with the most
// countries wins.
//
// A facet of cities does not pass: "Singapore" alone among 50 places is
// not half.
func findCountryFacet(facets []workdayFacet) (countryFacet workdayFacet, found bool) {
	mostCountries := 0
	for _, facet := range flattenFacets(facets) {
		countries := 0
		for _, value := range facet.Values {
			if isCountryName(value.Descriptor) {
				countries++
			}
		}
		isCountryFacet := countries > 0 && 2*countries >= len(facet.Values)
		if isCountryFacet && countries > mostCountries {
			countryFacet, found, mostCountries = facet, true, countries
		}
	}
	return countryFacet, found
}

// flattenFacets returns the facets that can be filtered by: every facet
// with a facetParameter, also the ones inside a group.
func flattenFacets(facets []workdayFacet) []workdayFacet {
	var flat []workdayFacet
	for _, facet := range facets {
		if facet.FacetParameter == "" {
			continue // a plain value, not a facet
		}
		flat = append(flat, facet)
		flat = append(flat, flattenFacets(facet.Values)...)
	}
	return flat
}

// containsAnyPhrase reports whether text contains one of the phrases as
// whole words, ignoring case: the pre-filter's rule for location words.
//
//	"The Bahamas" contains "bahamas"; "Russia" does not contain "us".
func containsAnyPhrase(text string, phrases []string) bool {
	textWords := splitIntoLowerWords(text)
	for _, phrase := range phrases {
		phraseWords := splitIntoLowerWords(phrase)
		if len(phraseWords) == 0 {
			continue
		}
		for start := 0; start+len(phraseWords) <= len(textWords); start++ {
			if slices.Equal(textWords[start:start+len(phraseWords)], phraseWords) {
				return true
			}
		}
	}
	return false
}

// splitIntoLowerWords cuts text at everything that is not a letter, like
// the pre-filter's splitWords: "Korea, Republic of" → ["korea" "republic" "of"].
func splitIntoLowerWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r)
	})
}

// readAllPages turns the first page and all pages after it into jobs. The
// list must hold exactly firstPage.Total different jobs; anything else is
// an error, because a successful fetch delists every job it does not
// contain:
//
//	total at the cap (2000)        → the list is cut off
//	total below 0                  → not a count
//	an empty page before the end   → would end the list early
//	a job seen before              → the board changed while reading, or we
//	                                 are past the end (the first page again)
//	an item without an id          → cannot be saved
//	more or fewer jobs than total  → the board changed while reading
//
// Two cases stay unseen, because only the first page says the total: a
// total that is too low, and a job that closes on a page already read
// while a new one opens on a page still to come. The job that is skipped
// then is delisted by this poll and listed again by the next.
func (w *Workday) readAllPages(ctx context.Context, board workdayBoard, appliedFacets map[string][]string, firstPage *checkedWorkdayListPage) ([]Job, error) {
	total := firstPage.Total
	if total >= workdayTotalCap {
		return nil, fmt.Errorf("the list has %d or more jobs and is cut off there; it needs a narrower filter", workdayTotalCap)
	}

	if total < 0 {
		return nil, fmt.Errorf("the first page says total %d, which is not a count", total)
	}

	today := w.now().UTC()
	jobs := make([]Job, 0, total) // non-nil even when empty
	seenIDs := make(map[string]bool, total)
	page := firstPage
	offset := 0

	for {
		if len(page.JobPostings) == 0 && len(jobs) < total {
			return nil, fmt.Errorf("empty page at offset %d, but the first page said %d jobs", offset, total)
		}

		for i, posting := range page.JobPostings {
			job := posting.toJob(board, today)
			if job.SourceJobID == "" {
				return nil, fmt.Errorf("item %d on the page at offset %d has no id in its path %q", i+1, offset, posting.ExternalPath)
			}
			if seenIDs[job.SourceJobID] {
				return nil, fmt.Errorf("job %s on the page at offset %d was already on an earlier page: the board changed while reading",
					job.SourceJobID, offset)
			}
			seenIDs[job.SourceJobID] = true
			jobs = append(jobs, job)
		}

		// The next page starts after the items we received, not after the
		// page size: a short page must not skip items.
		offset += len(page.JobPostings)
		if len(jobs) >= total {
			break
		}

		var err error
		page, err = w.fetchListPage(ctx, board, offset, appliedFacets)
		if err != nil {
			return nil, err
		}
	}

	if len(jobs) != total {
		return nil, fmt.Errorf("read %d jobs, but the first page said %d: the board changed while reading", len(jobs), total)
	}
	return jobs, nil
}

// toJob converts one list item to our Job. Description stays empty, and
// the list has no department and no employment type. today is the clock
// for PostedAt. A posting without a usable path gets an empty SourceJobID.
func (posting workdayPosting) toJob(board workdayBoard, today time.Time) Job {
	externalPath := strings.TrimSpace(posting.ExternalPath)
	if !strings.HasPrefix(externalPath, "/") {
		externalPath = "" // not a path: no id and no page
	}

	location := strings.TrimSpace(posting.LocationsText)
	var offices []string
	if location != "" {
		offices = []string{location}
	}

	return Job{
		SourceJobID: jobIDFromExternalPath(externalPath),
		Title:       strings.TrimSpace(posting.Title),
		Location:    location,
		Offices:     offices,
		URL:         board.jobPagesURL() + externalPath,
		PostedAt:    postedAtFromRelativeText(posting.PostedOn, today),
	}
}

// jobIDFromExternalPath returns the requisition number at the end of the
// path. It stays the same when the title changes.
//
//	"/job/Some-Place/Some-Title_JR1001" → "JR1001"
//	"/job/Some-Place/JR1001"            → "JR1001" (no "_": the last segment)
func jobIDFromExternalPath(externalPath string) string {
	lastSegment := externalPath[strings.LastIndex(externalPath, "/")+1:]
	return lastSegment[strings.LastIndex(lastSegment, "_")+1:]
}

// workdayPostedDaysAgo matches "Posted 9 Days Ago" and "Posted 1 Day Ago",
// but not "Posted 30+ Days Ago".
var workdayPostedDaysAgo = regexp.MustCompile(`(?i)^posted (\d+) days? ago$`)

// postedAtFromRelativeText computes the posting date from Workday's
// relative text, as a UTC date at 00:00 in RFC 3339.
//
//	today = 2026-11-29:
//	"Posted Today"        → "2026-11-29T00:00:00Z"
//	"Posted Yesterday"    → "2026-11-28T00:00:00Z"
//	"Posted 9 Days Ago"   → "2026-11-20T00:00:00Z"
//	"Posted 30+ Days Ago" → "" (the real date is unknown), like any other text
func postedAtFromRelativeText(postedOn string, today time.Time) string {
	postedOn = strings.TrimSpace(postedOn)
	daysAgo := 0
	switch {
	case strings.EqualFold(postedOn, "Posted Today"):
		daysAgo = 0
	case strings.EqualFold(postedOn, "Posted Yesterday"):
		daysAgo = 1
	default:
		match := workdayPostedDaysAgo.FindStringSubmatch(postedOn)
		if match == nil {
			return ""
		}
		days, err := strconv.Atoi(match[1])
		if err != nil {
			return "" // a number too long to be a day count
		}
		daysAgo = days
	}

	midnight := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	return midnight.AddDate(0, 0, -daysAgo).Format(time.RFC3339)
}
