package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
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
//  2. The server can filter by country and by "remote". So Fetch returns
//     the jobs in the wanted countries (the pre-filter's location.keep
//     words) plus the remote jobs of every country:
//
//     page 1, no filter ─▶ total, facets (the board's filters)
//     find the country facet ─▶ ids of the wanted countries
//     find the value "Remote" ─▶ the remote filter (some boards have none)
//     query 1: page 1 with the country ids, then offset 20, 40, ...
//     query 2: page 1 with the remote filter, then offset 20, 40, ...
//     merge both lists by job id
//
//     A board without a country facet is filtered by its site facet
//     ("Tokyo, Japan") instead: below, "country" then means site. A
//     board with neither is read whole if it is below the cap; the
//     pre-filter then judges.
//
//     A query at the 2,000 cap is split: its country ids in two halves,
//     each half its own query, again while a half is at the cap. A job
//     that leaves the filter is delisted, like a job that is closed. That
//     also happens when a word is taken off location.keep.
//  3. Only the first page says how many jobs there are; later pages say
//     total 0. And a page after the end is the first page again, not an
//     empty page. So the end of the list is the first page's total.
//  4. The list has no description. Fetch returns jobs with an empty
//     Description; FetchDetail asks for one job's text.
//  5. A board needs many requests, so the client asks the poller for a
//     longer deadline (FetchTimeout).

const (
	workdayPageSize     = 20               // the API's maximum; more answers 400
	workdayTotalCap     = 2000             // the API never reports a higher total: the list is cut off there
	workdayFetchTimeout = 10 * time.Minute // deadline for one board: about 300 pages of 1.9 s each (answer + the poll's pause), over all its queries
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

// workdayPostingDetail is the answer of the detail request. Used are
// jobDescription, location, additionalLocations, startDate and timeType;
// the rest is kept for later analysis.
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
var _ JobCounter = (*Workday)(nil)
var _ SlowSource = (*Workday)(nil)
var _ HostPerBoard = (*Workday)(nil)

// NewWorkday returns a Workday client. A nil httpClient gets one with a
// 10 second timeout (for one request); maxBodyBytes <= 0 means
// DefaultMaxBodyBytes.
//
// locationKeep are the pre-filter's location.keep words ("japan",
// "remote", "tokyo", ...). Fetch returns only jobs in a country (or, on a
// board without a country facet, a site) whose name contains one of them.
// With an empty list Fetch reads the whole board.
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

// BoardHost returns the host that serves the board named slug, in lower
// case (host names ignore case). Two sites of one tenant share a host:
//
//	"Acme/wd1/AcmeCareers", "acme/wd1/AcmeInternal" → "acme.wd1.myworkdayjobs.com"
//	"not-a-slug"                                     → ""
func (w *Workday) BoardHost(slug string) string {
	board, err := parseWorkdaySlug(slug)
	if err != nil {
		return "" // its requests fail before they are sent
	}
	return strings.ToLower(strings.TrimPrefix(board.hostURL(), "https://"))
}

// CheckSlug reports whether slug has the three parts "tenant/wdN/site",
// like "acme/wd1/AcmeCareers". It sends no request: a well-formed slug of
// a board that does not exist still passes.
func (w *Workday) CheckSlug(slug string) error {
	_, err := parseWorkdaySlug(slug)
	return err
}

// Fetch returns the jobs of the board named slug ("tenant/wdN/site") that
// are in a wanted country or remote, with an empty Description (see the
// header comment). Like the other sources, any failure returns a nil slice
// and an error; no job, or no wanted and no remote job on the board,
// returns an empty slice and nil.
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
	if err := firstPage.checkPaths(); err != nil {
		return nil, fmt.Errorf("workday %s: %w", slug, err)
	}

	// 2. Without location.keep words: the whole board, page by page.
	if len(w.locationKeep) == 0 {
		jobs, err := w.readAllPages(ctx, board, noFilter, firstPage)
		if err != nil {
			return nil, fmt.Errorf("workday %s: %w", slug, err)
		}
		return jobs, nil
	}

	// 3. With them: the jobs in the wanted countries plus the remote jobs.
	jobs, err := w.readFilteredBoard(ctx, board, slug, firstPage)
	if err != nil {
		return nil, fmt.Errorf("workday %s: %w", slug, err)
	}
	return jobs, nil
}

// CountJobs returns the number of jobs on the whole board named slug, in
// every country, with one request. Workday never says more than 2,000
// (workdayTotalCap).
func (w *Workday) CountJobs(ctx context.Context, slug string) (int, error) {
	board, err := parseWorkdaySlug(slug)
	if err != nil {
		return 0, fmt.Errorf("workday %s: %w", slug, err)
	}
	firstPage, err := w.fetchListPage(ctx, board, 0, map[string][]string{})
	if err != nil {
		return 0, fmt.Errorf("workday %s: %w", slug, err)
	}
	if err := firstPage.checkPaths(); err != nil {
		return 0, fmt.Errorf("workday %s: %w", slug, err)
	}
	// readAllPages refuses these totals too: the poll could not read the board.
	if firstPage.Total < 0 {
		return 0, fmt.Errorf("workday %s: the first page says total %d, which is not a count", slug, firstPage.Total)
	}
	if len(firstPage.JobPostings) == 0 && firstPage.Total > 0 {
		return 0, fmt.Errorf("workday %s: empty first page, but total is %d", slug, firstPage.Total)
	}
	return firstPage.Total, nil
}

// checkPaths is for the first page of a board without filter. One odd item
// without a path is skipped wherever it is (see readAllPages). But if no
// item of this page has a path, the list's format may have changed:
// skipping them all would delist the whole board. Checked once per board,
// not per query.
func (page *checkedWorkdayListPage) checkPaths() error {
	if len(page.JobPostings) > 0 && !slices.ContainsFunc(page.JobPostings, workdayPosting.hasPath) {
		return fmt.Errorf("none of the %d items on the first page has a path: the list's format may have changed", len(page.JobPostings))
	}
	return nil
}

// FetchDetail fetches the description, the real places, the posting date
// and the employment type of one job. The list says only "2 Locations" for
// a job with several places, "Posted 30+ Days Ago" for an older one, and
// nothing about the employment type. The request is built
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

	// Offices: the main location first, then the additional ones; empty
	// ones are left out. Location is the same list as one text, joined
	// with "; " because the pre-filter judges each ";" part on its own:
	// ["Example City" "Other City"] -> "Example City; Other City".
	mainLocation := posting.JobPostingInfo.Location
	var location []string
	for _, loc := range append([]string{mainLocation}, posting.JobPostingInfo.AdditionalLocations...) {
		loc = strings.TrimSpace(loc)
		if loc != "" {
			location = append(location, loc)
		}
	}

	return Detail{
		Description:    description,
		Location:       strings.Join(location, "; "),
		Offices:        location,
		PostedAt:       postedAtFromDate(posting.JobPostingInfo.StartDate),
		EmploymentType: strings.TrimSpace(posting.JobPostingInfo.TimeType),
	}, nil
}

// postedAtFromDate turns the detail's startDate into the format of
// Job.PostedAt (see postedAtFromRelativeText), so list and detail agree.
// Anything that is not a plain date gives "" (unknown).
//
//	"2026-11-26" → "2026-11-26T00:00:00Z"
//	""           → ""
//	"26.11.2026" → ""
func postedAtFromDate(startDate string) string {
	date, err := time.Parse(time.DateOnly, strings.TrimSpace(startDate))
	if err != nil {
		return ""
	}
	return date.Format(time.RFC3339) // time.Parse gives UTC midnight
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

// slug is the board written back as one slug, for logs:
// "acme/wd1/AcmeCareers".
func (board workdayBoard) slug() string {
	return board.tenant + "/" + board.dataCenter + "/" + board.site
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

	if err := WaitBeforeRequest(ctx); err != nil {
		return err
	}
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()

	switch statusCode := resp.StatusCode; statusCode {
	case http.StatusTooManyRequests:
		return fmt.Errorf("status %d (%s): %w", statusCode, retryAfterText(resp.Header), ErrRateLimited)
	case http.StatusNotFound, http.StatusUnprocessableEntity:
		return fmt.Errorf("status %d: %w", statusCode, ErrNotFound)
	case http.StatusOK:
		// continue
	default:
		return fmt.Errorf("unexpected status %d", statusCode)
	}

	return decodeBody(resp.Body, result, w.maxBodyBytes)
}

// workdayCountedValue is one facet value id with the job count the board
// gave for it, so a filtered answer can be checked against the count.
type workdayCountedValue struct {
	id   string // what appliedFacets wants: "abc123"
	jobs int    // the value's count: 35
}

// workdayWantedCountries is the country filter for one board, with what
// the board said about it, so the filtered answer can be checked.
type workdayWantedCountries struct {
	facetParameter string                // the board's name for its country facet: "Country", or "locations" for sites
	countries      []workdayCountedValue // the wanted countries in facet order; empty = none is wanted
}

// workdayRemoteFilter is the facet value that means "remote", found among
// the facets of the unfiltered first page.
type workdayRemoteFilter struct {
	facetParameter string // the facet that holds it: "locationHierarchy2"
	id             string // the value's id
	jobs           int    // remote jobs on the whole board: the value's count
}

// workdaySplitQuery is one filtered list request that can be split in
// halves at the cap. Every half keeps fixedFacets and gets half of the
// country ids (site ids on a board without a country facet):
//
//	countries query: {}                        + {Country: [Japan Brazil]}
//	remote query:    {Location Type: [Remote]} + {Country: [Japan Brazil]}
type workdaySplitQuery struct {
	name             string                // "countries" or "remote": for logs and errors
	fixedFacets      map[string][]string   // the filter every half keeps; {} = none
	countryParameter string                // the board's name for its country facet: "Country"
	countries        []workdayCountedValue // the country ids to apply; counts are for this query's filter
}

// readFilteredBoard returns the jobs of query 1 (the wanted countries)
// and query 2 (remote jobs in any country), merged by job id. Both
// filters are found first, so a doubt about them sends no more requests.
// A board without a usable country or site facet is read whole.
func (w *Workday) readFilteredBoard(ctx context.Context, board workdayBoard, slug string, unfilteredFirstPage *checkedWorkdayListPage) ([]Job, error) {
	// 1. The filters: the wanted countries, and the value that means remote.
	wanted, found, err := w.findWantedCountries(slug, unfilteredFirstPage)
	if err != nil {
		return nil, err
	}
	if !found {
		return w.readWholeBoard(ctx, board, slug, unfilteredFirstPage)
	}
	remote, hasRemoteFilter, err := w.findRemoteFilter(slug, unfilteredFirstPage)
	if err != nil {
		return nil, err
	}

	// 2. Query 1: the jobs in the wanted countries; no request without one.
	countryJobs := []Job{}
	if len(wanted.countries) > 0 {
		countryJobs, err = w.readSplittingAtCap(ctx, board, slug, workdaySplitQuery{
			name:             "countries",
			fixedFacets:      map[string][]string{},
			countryParameter: wanted.facetParameter,
			countries:        wanted.countries,
		})
		if err != nil {
			return nil, err
		}
	}

	// 3. Query 2: the remote jobs in every country.
	remoteJobs := []Job{}
	if hasRemoteFilter {
		remoteJobs, err = w.readRemoteJobs(ctx, board, slug, remote, wanted.facetParameter)
		if err != nil {
			return nil, err
		}
	}

	// 4. One list, every job once.
	return mergeJobsByID(countryJobs, remoteJobs), nil
}

// readWholeBoard reads a board that has no usable country or site facet
// without a filter: every job, wanted or not; the pre-filter judges them.
// That only works below the cap. At the cap the list would be cut off,
// which is an error: the jobs after the cut would be delisted.
func (w *Workday) readWholeBoard(ctx context.Context, board workdayBoard, slug string, unfilteredFirstPage *checkedWorkdayListPage) ([]Job, error) {
	if unfilteredFirstPage.Total >= workdayTotalCap {
		return nil, fmt.Errorf("no usable country or site facet among the board's facets %q, and with %d or more jobs the board cannot be read whole",
			facetParameters(unfilteredFirstPage.Facets), workdayTotalCap)
	}
	log.Printf("workday: no country or site filter board=%s facets=%q: reading the whole board (%d jobs)",
		slug, facetParameters(unfilteredFirstPage.Facets), unfilteredFirstPage.Total)
	return w.readAllPages(ctx, board, map[string][]string{}, unfilteredFirstPage)
}

// findWantedCountries picks, from the facets of the unfiltered first page,
// the countries whose name contains a location.keep word. The site facet
// is used only on a board without a country facet:
//
//	country facet that covers the board      → the wanted countries
//	country facet that does not cover it     → found is false
//	no country facet, site facet that covers → the wanted sites
//	else                                     → found is false
//
// A facet "covers" the board when its counts add up to at least the
// board's total: every job has a country or a site. A facet that only
// looks like one (two offices in city states) does not, and "none of its
// values is wanted" would then delist the whole company. Found is false
// means the board is read whole.
//
// A country facet that misses a job is not swapped for the site facet:
// site names may lack the country ("Munich (MDC)"), and every job there
// would be delisted until the country facet covers again.
//
// It logs one line per board, so a wanted country that the board spells
// another way can be seen among the "other" names.
func (w *Workday) findWantedCountries(slug string, unfilteredFirstPage *checkedWorkdayListPage) (wanted workdayWantedCountries, found bool, err error) {
	kind := "country"
	facet, isFound := findCountryFacet(unfilteredFirstPage.Facets)
	if !isFound {
		kind = "site"
		facet, isFound = findSiteFacet(unfilteredFirstPage.Facets)
	}
	if !isFound {
		return workdayWantedCountries{}, false, nil
	}

	total := unfilteredFirstPage.Total
	if covered := jobsInAllValues(facet); covered < total {
		log.Printf("workday: %s facet not used board=%s facet=%s: its values cover only %d of %d jobs",
			kind, slug, facet.FacetParameter, covered, total)
		return workdayWantedCountries{}, false, nil
	}
	wanted, err = w.pickWantedValues(slug, kind, facet)
	return wanted, err == nil, err
}

// pickWantedValues returns the values of facet whose name contains a
// location.keep word. A wanted value without an id is an error.
func (w *Workday) pickWantedValues(slug, kind string, facet workdayFacet) (workdayWantedCountries, error) {
	wanted := workdayWantedCountries{facetParameter: facet.FacetParameter}
	var wantedNames, otherNames []string
	for _, value := range facet.Values {
		if !containsAnyPhrase(value.Descriptor, w.locationKeep) {
			otherNames = append(otherNames, value.Descriptor)
			continue
		}
		if value.ID == "" {
			return workdayWantedCountries{}, fmt.Errorf("%s %q in facet %s has no id", kind, value.Descriptor, facet.FacetParameter)
		}
		wanted.countries = append(wanted.countries, workdayCountedValue{id: value.ID, jobs: value.Count})
		wantedNames = append(wantedNames, value.Descriptor)
	}
	log.Printf("workday: %s filter board=%s facet=%s wanted=%q other=%q",
		kind, slug, facet.FacetParameter, wantedNames, otherNames)
	return wanted, nil
}

// jobsInAllValues adds up the job counts of a facet's values.
func jobsInAllValues(facet workdayFacet) int {
	jobs := 0
	for _, value := range facet.Values {
		jobs += value.Count
	}
	return jobs
}

// findRemoteFilter looks, among all facets of the unfiltered first page
// (also the ones inside a group), for a value named exactly "Remote".
// A board without one is no error: it logs one line and found is false.
// Two facets with such a value, or one without an id, is a doubt.
//
//	"Remote", " remote "  → the remote value
//	"Japan, Remote"       → not it: a place, not the filter
func (w *Workday) findRemoteFilter(slug string, unfilteredFirstPage *checkedWorkdayListPage) (remote workdayRemoteFilter, found bool, err error) {
	var facetsWithRemote []string
	for _, facet := range flattenFacets(unfilteredFirstPage.Facets) {
		for _, value := range facet.Values {
			if value.FacetParameter != "" || !isRemoteName(value.Descriptor) {
				continue // a facet inside a group, or another value
			}
			facetsWithRemote = append(facetsWithRemote, facet.FacetParameter)
			remote = workdayRemoteFilter{facetParameter: facet.FacetParameter, id: value.ID, jobs: value.Count}
		}
	}

	switch {
	case len(facetsWithRemote) == 0:
		log.Printf("workday: no remote filter board=%s: remote jobs outside the wanted countries are not fetched", slug)
		return workdayRemoteFilter{}, false, nil
	case len(facetsWithRemote) > 1:
		return workdayRemoteFilter{}, false, fmt.Errorf("a value \"Remote\" is in more than one place %q, so the remote filter is unclear", facetsWithRemote)
	case remote.id == "":
		return workdayRemoteFilter{}, false, fmt.Errorf("the value \"Remote\" in facet %s has no id", remote.facetParameter)
	}
	return remote, true, nil
}

// isRemoteName reports whether a facet value's name is "Remote", ignoring
// case and outer spaces.
func isRemoteName(descriptor string) bool {
	return strings.EqualFold(strings.TrimSpace(descriptor), "Remote")
}

// readSplittingAtCap runs one filtered query: its first page, the count
// check, then all pages. A first page at the cap is not read; the query
// is split in halves instead (see readHalves).
func (w *Workday) readSplittingAtCap(ctx context.Context, board workdayBoard, slug string, query workdaySplitQuery) ([]Job, error) {
	appliedFacets := query.appliedFacets()
	firstPage, err := w.fetchListPage(ctx, board, 0, appliedFacets)
	if err != nil {
		return nil, fmt.Errorf("%s query %v: %w", query.name, appliedFacets, err)
	}
	if err := checkFilteredTotal(firstPage.Total, query.jobCounts()); err != nil {
		return nil, fmt.Errorf("%s query %v: %w", query.name, appliedFacets, err)
	}

	if firstPage.Total >= workdayTotalCap {
		return w.readHalves(ctx, board, slug, query)
	}
	jobs, err := w.readAllPages(ctx, board, appliedFacets, firstPage)
	if err != nil {
		return nil, fmt.Errorf("%s query %v: %w", query.name, appliedFacets, err)
	}
	return jobs, nil
}

// readHalves splits the query's country ids in two halves (the first
// gets the extra one), reads each half and merges them by job id. A
// single country at the cap cannot be split: that is an error.
//
//	[Japan Brazil Peru] → [Japan Brazil] + [Peru]
func (w *Workday) readHalves(ctx context.Context, board workdayBoard, slug string, query workdaySplitQuery) ([]Job, error) {
	if len(query.countries) < 2 {
		return nil, fmt.Errorf("%s query %v: one country alone has %d or more jobs and is cut off there; it cannot be split further",
			query.name, query.appliedFacets(), workdayTotalCap)
	}
	log.Printf("workday: split board=%s query=%s ids=%d", slug, query.name, len(query.countries))

	firstHalf, secondHalf := query.splitInHalves()
	firstJobs, err := w.readSplittingAtCap(ctx, board, slug, firstHalf)
	if err != nil {
		return nil, err
	}
	secondJobs, err := w.readSplittingAtCap(ctx, board, slug, secondHalf)
	if err != nil {
		return nil, err
	}
	return mergeJobsByID(firstJobs, secondJobs), nil
}

// appliedFacets is the query's filter: the fixed part plus its country
// ids. Two facets in one filter mean "both"; two ids in one facet mean
// "either". If the fixed part uses the country facet itself (a board that
// lists "Remote" among its countries), the country ids replace it: the
// half with the "Remote" id is then that same query again, still at the
// cap, and ends in the "one country at the cap" error.
func (query workdaySplitQuery) appliedFacets() map[string][]string {
	appliedFacets := make(map[string][]string, len(query.fixedFacets)+1)
	maps.Copy(appliedFacets, query.fixedFacets)
	countryIDs := make([]string, len(query.countries))
	for i, country := range query.countries {
		countryIDs[i] = country.id
	}
	appliedFacets[query.countryParameter] = countryIDs
	return appliedFacets
}

// jobCounts lists the job count of each of the query's countries, for
// checkFilteredTotal.
func (query workdaySplitQuery) jobCounts() []int {
	counts := make([]int, len(query.countries))
	for i, country := range query.countries {
		counts[i] = country.jobs
	}
	return counts
}

// splitInHalves returns two copies of the query, each with half of its
// countries in facet order; the first half gets the extra one when odd.
func (query workdaySplitQuery) splitInHalves() (firstHalf, secondHalf workdaySplitQuery) {
	middle := (len(query.countries) + 1) / 2
	firstHalf, secondHalf = query, query
	firstHalf.countries = query.countries[:middle]
	secondHalf.countries = query.countries[middle:]
	return firstHalf, secondHalf
}

// readRemoteJobs runs query 2: the remote jobs of every country. Below the
// cap it reads all pages. At the cap it splits by country, with the counts
// of the country facet in the remote-filtered first page (remote jobs per
// country; see remoteJobsPerCountry).
func (w *Workday) readRemoteJobs(ctx context.Context, board workdayBoard, slug string, remote workdayRemoteFilter, countryParameter string) ([]Job, error) {
	remoteOnly := map[string][]string{remote.facetParameter: {remote.id}}
	firstPage, err := w.fetchListPage(ctx, board, 0, remoteOnly)
	if err != nil {
		return nil, fmt.Errorf("remote query %v: %w", remoteOnly, err)
	}
	log.Printf("workday: remote filter board=%s facet=%s jobs=%d", slug, remote.facetParameter, firstPage.Total)
	if err := checkFilteredTotal(firstPage.Total, []int{remote.jobs}); err != nil {
		return nil, fmt.Errorf("remote query %v: %w", remoteOnly, err)
	}

	if firstPage.Total < workdayTotalCap {
		jobs, err := w.readAllPages(ctx, board, remoteOnly, firstPage)
		if err != nil {
			return nil, fmt.Errorf("remote query %v: %w", remoteOnly, err)
		}
		return jobs, nil
	}

	countries, err := remoteJobsPerCountry(firstPage, countryParameter, max(remote.jobs, firstPage.Total))
	if err != nil {
		return nil, fmt.Errorf("remote query %v: %w", remoteOnly, err)
	}
	return w.readHalves(ctx, board, slug, workdaySplitQuery{
		name:             "remote",
		fixedFacets:      remoteOnly,
		countryParameter: countryParameter,
		countries:        countries,
	})
}

// remoteJobsPerCountry reads the country facet of the remote-filtered
// first page: there it counts remote jobs per country. A remote job with
// no country would be lost by a split, so the counts must add up to at
// least remoteJobs; a missing facet or a country without an id is a doubt.
func remoteJobsPerCountry(remoteFirstPage *checkedWorkdayListPage, countryParameter string, remoteJobs int) ([]workdayCountedValue, error) {
	for _, facet := range flattenFacets(remoteFirstPage.Facets) {
		if facet.FacetParameter != countryParameter {
			continue
		}
		var countries []workdayCountedValue
		jobsInAllCountries := 0
		for _, country := range facet.Values {
			if country.ID == "" {
				return nil, fmt.Errorf("country %q in facet %s has no id", country.Descriptor, countryParameter)
			}
			countries = append(countries, workdayCountedValue{id: country.ID, jobs: country.Count})
			jobsInAllCountries += country.Count
		}
		if jobsInAllCountries < remoteJobs {
			return nil, fmt.Errorf("the countries in facet %s count only %d of %d remote jobs; a split would lose the rest",
				countryParameter, jobsInAllCountries, remoteJobs)
		}
		return countries, nil
	}
	return nil, fmt.Errorf("the remote list is at the cap, but has no country facet %s to split it by", countryParameter)
}

// checkFilteredTotal compares the total of a filtered first page with the
// job counts the board gave for the applied ids. A job counts once per id
// it has, so the total must lie between the biggest count and all counts
// added up:
//
//	Japan 35, Brazil 3  →  the total must be 35 ... 38
//
// A total outside (0 jobs although Japan has 35; or the whole board,
// because the server ignored the filter) is not the list we asked for.
// A total at the cap is cut off, so the lower limit is at most the cap.
// The upper limit holds at the cap too: 2000 jobs although all counts add
// up to less means the server ignored the filter.
func checkFilteredTotal(filteredTotal int, counts []int) error {
	biggest, allTogether := 0, 0
	for _, count := range counts {
		biggest = max(biggest, count)
		allTogether += count
	}

	isTooFew := filteredTotal < min(biggest, workdayTotalCap)
	isTooMany := filteredTotal > allTogether
	if isTooFew || isTooMany {
		return fmt.Errorf("the filtered list has %d jobs, but the applied values have between %d and %d",
			filteredTotal, min(biggest, workdayTotalCap), allTogether)
	}
	return nil
}

// mergeJobsByID joins job lists in order, every job id once: a job found
// by two queries is one job, and the first one seen is kept. The result is
// never nil.
func mergeJobsByID(jobLists ...[]Job) []Job {
	merged := []Job{}
	seenIDs := map[string]bool{}
	for _, jobs := range jobLists {
		for _, job := range jobs {
			if seenIDs[job.SourceJobID] {
				continue
			}
			seenIDs[job.SourceJobID] = true
			merged = append(merged, job)
		}
	}
	return merged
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

// workdaySiteFacetParameters are the names Workday boards give the facet
// of office sites: "locations" is Workday's standard, some boards say
// "Location". Unlike countries, site names have no fixed list ("Tokyo,
// Japan", "JPN-Osaka"), so the facet is recognised by its name.
var workdaySiteFacetParameters = []string{"locations", "location"}

// findSiteFacet looks for the facet of office sites, also inside a group.
// With several, the one with the most values wins.
func findSiteFacet(facets []workdayFacet) (siteFacet workdayFacet, found bool) {
	for _, facet := range flattenFacets(facets) {
		isSiteFacet := slices.ContainsFunc(workdaySiteFacetParameters, func(name string) bool {
			return strings.EqualFold(facet.FacetParameter, name)
		})
		if isSiteFacet && len(facet.Values) > len(siteFacet.Values) {
			siteFacet, found = facet, true
		}
	}
	return siteFacet, found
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
// list must hold exactly firstPage.Total different items; anything else is
// an error, because a successful fetch delists every job it does not
// contain:
//
//	total at the cap (2000)        → the list is cut off
//	total below 0                  → not a count
//	an empty page before the end   → would end the list early
//	a job seen before              → the board changed while reading, or we
//	                                 are past the end (the first page again)
//	a path without an id           → cannot be saved
//	more or fewer items than total → the board changed while reading
//
// One odd item without a path (seen: no title, only bulletFields) is
// skipped and logged. It has no id, so it was never saved, and leaving it
// out delists nothing. Fetch checks once per board that not every item
// lacks a path; a query whose only item is odd then gives no job.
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
	offset := 0 // items received so far: jobs and skipped items

	for {
		if len(page.JobPostings) == 0 && offset < total {
			return nil, fmt.Errorf("empty page at offset %d, but the first page said %d jobs", offset, total)
		}

		for i, posting := range page.JobPostings {
			if !posting.hasPath() {
				log.Printf("workday: skip item without path board=%s offset=%d bulletFields=%q",
					board.slug(), offset+i, posting.BulletFields)
				continue
			}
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
		if offset >= total {
			break
		}

		var err error
		page, err = w.fetchListPage(ctx, board, offset, appliedFacets)
		if err != nil {
			return nil, err
		}
	}

	if offset != total {
		return nil, fmt.Errorf("read %d items, but the first page said %d: the board changed while reading", offset, total)
	}
	return jobs, nil
}

// hasPath reports whether the item has an externalPath at all. One
// without (no title either, only bulletFields) cannot be saved or fetched.
func (posting workdayPosting) hasPath() bool {
	return strings.TrimSpace(posting.ExternalPath) != ""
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

// workdayPostedDaysAgo matches "Posted 9 Days Ago", "Posted 1 Day Ago" and
// "Posted 30+ Days Ago". Group 1 is the number, group 2 the "+" if any.
var workdayPostedDaysAgo = regexp.MustCompile(`(?i)^posted (\d+)(\+?) days? ago$`)

// postedAtFromRelativeText estimates the posting date from Workday's
// relative text, as a UTC date at 00:00 in RFC 3339. "N+" (more than N
// days) counts as N+1 days. Any other text gives "" (unknown).
//
//	today = 2026-11-29:
//	"Posted Today"        → "2026-11-29T00:00:00Z"
//	"Posted Yesterday"    → "2026-11-28T00:00:00Z"
//	"Posted 9 Days Ago"   → "2026-11-20T00:00:00Z"
//	"Posted 30+ Days Ago" → "2026-10-29T00:00:00Z" (31 days back)
//
// The upsert keeps a stored date unless this one looks like a repost.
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
		if match[2] == "+" {
			daysAgo++ // "30+": at least 31 days
		}
	}

	midnight := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	return midnight.AddDate(0, 0, -daysAgo).Format(time.RFC3339)
}
