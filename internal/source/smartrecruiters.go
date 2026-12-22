package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SmartRecruiters' public postings API (no auth needed):
//
//	GET https://api.smartrecruiters.com/v1/companies/{slug}/postings?limit=100&offset=0
//	GET https://api.smartrecruiters.com/v1/companies/{slug}/postings/{id}
//
// Three facts decide the design:
//
//  1. The list has no description. Fetch returns jobs with an empty
//     Description; FetchDetail asks for one job's text (jobAd.sections),
//     and the detail stage of the poller calls it once per kept job.
//  2. An unknown board looks like an empty one: the list answers 200 with
//     {"totalFound":0,"content":[]}. So after an empty list, Fetch asks the
//     careers page https://careers.smartrecruiters.com/{slug} (without
//     following redirects): an unknown board redirects to the start page
//     https://jobs.smartrecruiters.com/. A real board answers 200, or
//     redirects to the company's own career site.
//  3. A list page holds at most 100 jobs, so a board needs several requests.
//
// A job's public page needs no request: https://jobs.smartrecruiters.com/
// {company.identifier}/{id}.

// maxSmartRecruitersPages stops the page loop even if the API keeps
// answering with new items. At 100 jobs per page it is far above any board.
// The real limit is lower: the pages are read one after another inside the
// fetch deadline (smartRecruitersFetchTimeout), about 1.3 s per page with
// the poll's 1 s pause, so a board above roughly 9,000 jobs fails every
// poll until that deadline is raised.
const maxSmartRecruitersPages = 1000

// smartRecruitersFetchTimeout is the deadline for one Fetch: every list
// page after the first waits the poll's pause (poll.request_delay) first.
const smartRecruitersFetchTimeout = 2 * time.Minute

// smartRecruitersLabel is the {id, label} pair that the API uses for
// department, function, type of employment, experience level and industry.
type smartRecruitersLabel struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type smartRecruitersLanguage struct {
	Code        string `json:"code"`
	Label       string `json:"label"`
	LabelNative string `json:"labelNative"`
}

type smartRecruitersCompany struct {
	Identifier string `json:"identifier"` // part of the job page URL; may differ in case from the slug
	Name       string `json:"name"`       // kept for later analysis
}

type smartRecruitersLocation struct {
	City         string          `json:"city"`
	Region       string          `json:"region"`
	Country      string          `json:"country"`   // lower-case ISO code, e.g. "cz"
	Address      string          `json:"address"`   // kept for later analysis
	Latitude     json.RawMessage `json:"latitude"`  // kept as sent: its JSON type is not fixed
	Longitude    json.RawMessage `json:"longitude"` // same
	Remote       bool            `json:"remote"`
	Hybrid       bool            `json:"hybrid"`
	FullLocation string          `json:"fullLocation"` // e.g. "Prague, Prague, Czechia"; can be dirty
}

type smartRecruitersCustomField struct {
	FieldID    string `json:"fieldId"`
	FieldLabel string `json:"fieldLabel"`
	ValueID    string `json:"valueId"`
	ValueLabel string `json:"valueLabel"`
}

// smartRecruitersPosting is one item of the list.
type smartRecruitersPosting struct {
	ID               string                       `json:"id"`
	Name             string                       `json:"name"` // the job title
	UUID             string                       `json:"uuid"`
	JobAdID          string                       `json:"jobAdId"`
	DefaultJobAd     bool                         `json:"defaultJobAd"`
	RefNumber        string                       `json:"refNumber"` // the company's own job number
	Company          smartRecruitersCompany       `json:"company"`
	ReleasedDate     string                       `json:"releasedDate"` // RFC 3339 with milliseconds
	Location         smartRecruitersLocation      `json:"location"`
	Industry         smartRecruitersLabel         `json:"industry"` // kept for later analysis
	Department       smartRecruitersLabel         `json:"department"`
	Function         smartRecruitersLabel         `json:"function"`
	TypeOfEmployment smartRecruitersLabel         `json:"typeOfEmployment"` // "Full-time", "Intern", ...; becomes Job.EmploymentType
	ExperienceLevel  smartRecruitersLabel         `json:"experienceLevel"`  // kept for later analysis
	CustomFields     []smartRecruitersCustomField `json:"customField"`      // company-specific; kept
	Visibility       string                       `json:"visibility"`       // "PUBLIC" on every board seen
	Ref              string                       `json:"ref"`              // the API URL of the detail
	Language         smartRecruitersLanguage      `json:"language"`
}

// smartRecruitersPage is one answer of the list request.
//
// TotalFound and Content are pointers so that a missing field (nil) can be
// told from a real 0 or an empty list: a 200 answer of another shape, such
// as {"message":"..."}, must not pass as an empty board.
type smartRecruitersPage struct {
	Offset     int                       `json:"offset"`
	Limit      int                       `json:"limit"`
	TotalFound *int                      `json:"totalFound"` // can change while we page
	Content    *[]smartRecruitersPosting `json:"content"`
}

// checkedSmartRecruitersPage is a list page whose two fields were present.
type checkedSmartRecruitersPage struct {
	TotalFound int
	Content    []smartRecruitersPosting
}

type smartRecruitersSection struct {
	Title string `json:"title"`
	Text  string `json:"text"` // HTML
}

// smartRecruitersSections names the four sections of a job text. A struct
// (not a map) so the order of the description is fixed in code.
type smartRecruitersSections struct {
	CompanyDescription    smartRecruitersSection `json:"companyDescription"`
	JobDescription        smartRecruitersSection `json:"jobDescription"`
	Qualifications        smartRecruitersSection `json:"qualifications"`
	AdditionalInformation smartRecruitersSection `json:"additionalInformation"`
}

// smartRecruitersPostingDetail is the answer of the detail request. Only
// jobAd.sections is used; the rest is kept for the apply agent (Phase 5).
type smartRecruitersPostingDetail struct {
	PostingURL string `json:"postingUrl"`
	ApplyURL   string `json:"applyUrl"`
	Active     bool   `json:"active"`
	JobAd      struct {
		Sections smartRecruitersSections `json:"sections"`
	} `json:"jobAd"`
}

// SmartRecruiters fetches jobs from SmartRecruiters job boards. It follows
// the Lever and Personio clients.
type SmartRecruiters struct {
	httpClient   *http.Client
	apiURL       string // "https://api.smartrecruiters.com"
	careersURL   string // "https://careers.smartrecruiters.com": tells an unknown board from an empty one
	jobPageURL   string // "https://jobs.smartrecruiters.com": public job pages
	maxBodyBytes int64
	pageSize     int // 100, the API's maximum
}

// compile-time interface checks
var _ Source = (*SmartRecruiters)(nil)
var _ DetailFetcher = (*SmartRecruiters)(nil)
var _ JobCounter = (*SmartRecruiters)(nil)
var _ SlowSource = (*SmartRecruiters)(nil)

// NewSmartRecruiters returns a SmartRecruiters client. A nil httpClient gets
// one with a 10 second timeout; maxBodyBytes <= 0 means DefaultMaxBodyBytes.
func NewSmartRecruiters(httpClient *http.Client, maxBodyBytes int64) *SmartRecruiters {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	return &SmartRecruiters{
		httpClient:   httpClient,
		apiURL:       "https://api.smartrecruiters.com",
		careersURL:   "https://careers.smartrecruiters.com",
		jobPageURL:   "https://jobs.smartrecruiters.com",
		maxBodyBytes: maxBodyBytes,
		pageSize:     100,
	}
}

// Name returns "smartrecruiters", the companies.ats value for this source.
func (s *SmartRecruiters) Name() string {
	return "smartrecruiters"
}

// FetchTimeout is the deadline for fetching one board: longer than the
// poll's default, because a board is read 100 jobs at a time, with a pause
// before each page.
func (s *SmartRecruiters) FetchTimeout() time.Duration {
	return smartRecruitersFetchTimeout
}

// Fetch returns all published jobs on the given SmartRecruiters board, with
// an empty Description (see the header comment). Like the other sources,
// any failure returns a nil slice and an error, and an empty board returns
// an empty slice and nil.
//
// Any failed page fails the whole fetch: a half-fetched board would delist
// every job on the missing pages.
func (s *SmartRecruiters) Fetch(ctx context.Context, slug string) ([]Job, error) {
	jobs := make([]Job, 0) // non-nil even when empty
	seenIDs := make(map[string]bool)
	offset := 0
	totalFoundOnFirstPage := 0

	for pageNumber := 1; ; pageNumber++ {
		if pageNumber > maxSmartRecruitersPages {
			return nil, fmt.Errorf("smartrecruiters %s: more than %d pages", slug, maxSmartRecruitersPages)
		}

		page, err := s.fetchListPage(ctx, slug, offset)
		if err != nil {
			return nil, fmt.Errorf("smartrecruiters %s: %w", slug, err)
		}

		// The board changed while we were reading it (a job was published
		// or removed). That shifts items between pages, so a job that is
		// still listed can fall into the gap and be missing from the
		// result. Fail instead; the next poll reads the board again.
		if pageNumber == 1 {
			totalFoundOnFirstPage = page.TotalFound
		} else if page.TotalFound != totalFoundOnFirstPage {
			return nil, fmt.Errorf("smartrecruiters %s: board changed while reading (totalFound %d, then %d at offset %d)",
				slug, totalFoundOnFirstPage, page.TotalFound, offset)
		}

		// A page that ends the loop early would be a half-read board, and a
		// successful fetch delists every job it does not contain. So an
		// empty page is only accepted at the end of the list.
		if len(page.Content) == 0 && offset < page.TotalFound {
			return nil, fmt.Errorf("smartrecruiters %s: empty page at offset %d, but totalFound is %d", slug, offset, page.TotalFound)
		}

		for i, posting := range page.Content {
			job := posting.toJob(s.jobPageURL, slug)
			if job.SourceJobID == "" {
				return nil, fmt.Errorf("smartrecruiters %s: item %d on the page at offset %d has no id", slug, i+1, offset)
			}
			// One job removed and one added during the read keep totalFound
			// equal but still shift items: keep the first copy of an id.
			if seenIDs[job.SourceJobID] {
				continue
			}
			seenIDs[job.SourceJobID] = true
			jobs = append(jobs, job)
		}

		// The next page starts after the items we received, not after the
		// page size: a short page must not skip or repeat items.
		offset += len(page.Content)
		if len(page.Content) == 0 || offset >= page.TotalFound {
			break
		}
	}

	if len(jobs) == 0 {
		// Unknown boards answer like empty ones; ask the careers page.
		if err := s.checkBoardExists(ctx, slug); err != nil {
			return nil, fmt.Errorf("smartrecruiters %s: %w", slug, err)
		}
	}
	return jobs, nil
}

// CountJobs returns the number of jobs on the board named slug with one
// request, or two for an empty list: an unknown board answers like an empty
// one, so the careers page is asked too, as in Fetch.
func (s *SmartRecruiters) CountJobs(ctx context.Context, slug string) (int, error) {
	firstPage, err := s.fetchListPage(ctx, slug, 0)
	if err != nil {
		return 0, fmt.Errorf("smartrecruiters %s: %w", slug, err)
	}
	if len(firstPage.Content) == 0 && firstPage.TotalFound > 0 {
		return 0, fmt.Errorf("smartrecruiters %s: empty first page, but totalFound is %d", slug, firstPage.TotalFound)
	}
	for i, posting := range firstPage.Content {
		if posting.toJob(s.jobPageURL, slug).SourceJobID == "" {
			return 0, fmt.Errorf("smartrecruiters %s: item %d on the first page has no id", slug, i+1)
		}
	}
	if firstPage.TotalFound == 0 {
		if err := s.checkBoardExists(ctx, slug); err != nil {
			return 0, fmt.Errorf("smartrecruiters %s: %w", slug, err)
		}
	}
	return firstPage.TotalFound, nil
}

// FetchDetail fetches the description of one job. Any failure returns a
// zero Detail: ErrNotFound when the job is gone (404), ErrRateLimited on 429.
func (s *SmartRecruiters) FetchDetail(ctx context.Context, slug string, ref JobRef) (Detail, error) {
	jobID := strings.TrimSpace(ref.SourceJobID)
	if jobID == "" {
		return Detail{}, fmt.Errorf("smartrecruiters %s: job has no id", slug)
	}

	var posting smartRecruitersPostingDetail
	detailURL := s.postingsURL(slug) + "/" + url.PathEscape(jobID)
	err := s.getJSON(ctx, detailURL, &posting)
	if errors.Is(err, ErrNotFound) {
		// ErrNotFound's own text says "board not found"; here it is the job.
		return Detail{}, fmt.Errorf("smartrecruiters %s: job %s is gone: %w", slug, jobID, err)
	}
	if err != nil {
		return Detail{}, fmt.Errorf("smartrecruiters %s: job %s: %w", slug, jobID, err)
	}

	description := posting.JobAd.Sections.toDescription()
	if description == "" {
		return Detail{}, fmt.Errorf("smartrecruiters %s: job %s: all four sections are empty", slug, jobID)
	}
	return Detail{Description: description}, nil
}

// postingsURL is the list URL without query: apiURL/v1/companies/{slug}/postings.
func (s *SmartRecruiters) postingsURL(slug string) string {
	return s.apiURL + "/v1/companies/" + url.PathEscape(slug) + "/postings"
}

// fetchListPage requests the list page that starts at offset.
func (s *SmartRecruiters) fetchListPage(ctx context.Context, slug string, offset int) (*checkedSmartRecruitersPage, error) {
	pageURL := s.postingsURL(slug) + "?limit=" + strconv.Itoa(s.pageSize) + "&offset=" + strconv.Itoa(offset)
	var page smartRecruitersPage
	if err := s.getJSON(ctx, pageURL, &page); err != nil {
		return nil, fmt.Errorf("offset %d: %w", offset, err)
	}
	if page.TotalFound == nil || page.Content == nil {
		return nil, fmt.Errorf("offset %d: not a postings list (totalFound or content is missing)", offset)
	}
	return &checkedSmartRecruitersPage{TotalFound: *page.TotalFound, Content: *page.Content}, nil
}

// getJSON requests requestURL and decodes the JSON answer into result. Its
// errors have no "smartrecruiters <slug>" prefix; the caller adds it. A 404
// wraps ErrNotFound and a 429 wraps ErrRateLimited.
func (s *SmartRecruiters) getJSON(ctx context.Context, requestURL string, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	if err := WaitBeforeRequest(ctx); err != nil {
		return err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()

	switch statusCode := resp.StatusCode; statusCode {
	case http.StatusTooManyRequests:
		return fmt.Errorf("status %d (%s): %w", statusCode, retryAfterText(resp.Header), ErrRateLimited)
	case http.StatusNotFound:
		return fmt.Errorf("status %d: %w", statusCode, ErrNotFound)
	case http.StatusOK:
		// continue
	default:
		return fmt.Errorf("unexpected status %d", statusCode)
	}

	return decodeBody(resp.Body, result, s.maxBodyBytes)
}

// checkBoardExists asks the careers page whether the board is real. It
// returns nil for a real board (200), ErrNotFound for a redirect or 404,
// ErrRateLimited for 429 and a plain error for anything else. Only the
// status counts, so the body is never read.
func (s *SmartRecruiters) checkBoardExists(ctx context.Context, slug string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.careersURL+"/"+url.PathEscape(slug), nil)
	if err != nil {
		return fmt.Errorf("build careers request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	// A shallow copy keeps the caller's client (timeout, transport) but
	// stops at the first answer, so the redirect target can be read.
	clientWithoutRedirects := *s.httpClient
	clientWithoutRedirects.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	if err := WaitBeforeRequest(ctx); err != nil {
		return err
	}
	resp, err := clientWithoutRedirects.Do(req)
	if err != nil {
		return fmt.Errorf("check careers page: %w", err)
	}
	defer resp.Body.Close()

	statusCode := resp.StatusCode
	isRedirect := statusCode >= 300 && statusCode < 400
	switch {
	case statusCode == http.StatusOK:
		return nil
	case statusCode == http.StatusTooManyRequests:
		return fmt.Errorf("careers page: status %d (%s): %w", statusCode, retryAfterText(resp.Header), ErrRateLimited)
	case statusCode == http.StatusNotFound:
		return fmt.Errorf("empty list and careers page: status %d: %w", statusCode, ErrNotFound)
	case isRedirect:
		if s.isJobsStartPage(resp.Header.Get("Location")) {
			return fmt.Errorf("empty list and careers page redirects to the start page: status %d: %w", statusCode, ErrNotFound)
		}
		return nil // the company's own career site: the board exists
	default:
		return fmt.Errorf("careers page: unexpected status %d", statusCode)
	}
}

// isJobsStartPage reports whether redirectTarget is the start page of the
// job pages host (https://jobs.smartrecruiters.com/), where the careers page
// sends every unknown board. A target that cannot be read counts as the
// start page too: "unknown board" is the answer that never delists a job.
func (s *SmartRecruiters) isJobsStartPage(redirectTarget string) bool {
	target, err := url.Parse(redirectTarget)
	if err != nil || target.Host == "" {
		return true
	}
	jobPages, err := url.Parse(s.jobPageURL)
	if err != nil {
		return true
	}
	return strings.EqualFold(target.Host, jobPages.Host) && (target.Path == "" || target.Path == "/")
}

// toJob converts one list item to our Job. Description stays empty.
func (posting smartRecruitersPosting) toJob(jobPageURL, slug string) Job {
	office := posting.officeName()
	var offices []string
	if office != "" {
		offices = []string{office}
	}

	id := strings.TrimSpace(posting.ID)
	companyIdentifier := strings.TrimSpace(posting.Company.Identifier)
	if companyIdentifier == "" {
		companyIdentifier = slug
	}

	return Job{
		SourceJobID: id,
		Title:       strings.TrimSpace(posting.Name),
		Location:    posting.locationWithWorkplace(office),
		Departments: nonEmptyUniqueNames(posting.Department.Label, posting.Function.Label),
		Offices:     offices,
		URL:         jobPageURL + "/" + url.PathEscape(companyIdentifier) + "/" + url.PathEscape(id),
		PostedAt:    releasedDateInUTC(posting.ReleasedDate),
		Hidden:      posting.Visibility != "PUBLIC",

		EmploymentType: strings.TrimSpace(posting.TypeOfEmployment.Label),
	}
}

// officeName returns the cleaned place of the job: fullLocation, or when
// nothing is left of it, city, region and country code.
func (posting smartRecruitersPosting) officeName() string {
	if office := cleanLocationParts(strings.Split(posting.Location.FullLocation, ",")); office != "" {
		return office
	}
	return cleanLocationParts([]string{
		posting.Location.City,
		posting.Location.Region,
		strings.ToUpper(posting.Location.Country),
	})
}

// cleanLocationParts trims each part, drops empty parts and ".", drops
// repeats and joins the rest with ", ". Real boards send "Serbia, , Cyprus"
// and "., , Cyprus".
func cleanLocationParts(parts []string) string {
	var kept []string
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" && part != "." && !slices.Contains(kept, part) {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, ", ")
}

// locationWithWorkplace adds "; Remote" and "; Hybrid" to the office, each
// only when the word is not in it yet ("Remote - US"): the same rule as in
// the Lever client.
func (posting smartRecruitersPosting) locationWithWorkplace(office string) string {
	location := office
	if posting.Location.Remote {
		location = appendWorkplace(location, "Remote")
	}
	if posting.Location.Hybrid {
		location = appendWorkplace(location, "Hybrid")
	}
	return location
}

// appendWorkplace returns location with "; word" added, or location as it
// is when the word is already in it. An empty location becomes the word.
func appendWorkplace(location, word string) string {
	switch {
	case strings.Contains(strings.ToLower(location), strings.ToLower(word)):
		return location
	case location == "":
		return word
	default:
		return location + "; " + word
	}
}

// nonEmptyUniqueNames trims the names and drops empty ones and repeats.
func nonEmptyUniqueNames(names ...string) []string {
	var kept []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(kept, name) {
			kept = append(kept, name)
		}
	}
	return kept
}

// releasedDateInUTC turns "2026-11-27T14:49:33.288Z" into
// "2026-11-27T14:49:33Z", like the other clients store PostedAt. It returns
// "" when the date does not parse.
func releasedDateInUTC(releasedDate string) string {
	released, err := time.Parse(time.RFC3339, strings.TrimSpace(releasedDate))
	if err != nil {
		return ""
	}
	return released.UTC().Format(time.RFC3339)
}

// toDescription joins the sections into plain text, in the fixed order of
// the struct: each section's title as a heading line, then its text.
// Sections are separated by a blank line. A section without text is skipped
// completely: a title alone is not content.
func (sections smartRecruitersSections) toDescription() string {
	var parts []string
	for _, section := range []smartRecruitersSection{
		sections.CompanyDescription,
		sections.JobDescription,
		sections.Qualifications,
		sections.AdditionalInformation,
	} {
		body := htmlToLines(section.Text)
		if body == "" {
			continue
		}
		if heading := strings.TrimSpace(section.Title); heading != "" {
			body = heading + "\n" + body
		}
		parts = append(parts, body)
	}
	return strings.Join(parts, "\n\n")
}
