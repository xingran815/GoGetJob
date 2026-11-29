package source

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Personio's public job feed (no auth needed):
//
//	GET https://{slug}.jobs.personio.de/xml
//
// It returns one XML document with every published job and its full
// description (no paging, no detail request). The feed has no URL field; a
// job's page is https://{slug}.jobs.personio.de/job/{id}. Unknown boards
// answer 404 with an HTML page. Some boards live on .jobs.personio.com
// instead, so Fetch tries that host after a 404. The feed is cached for an
// hour on Personio's side.

// personioDescription is one section of a job text, e.g. "Your tasks".
type personioDescription struct {
	Name  string `xml:"name"`  // section heading
	Value string `xml:"value"` // HTML (in CDATA)
}

type personioSalary struct {
	Min            string `xml:"min"`
	Max            string `xml:"max"`
	CurrencySymbol string `xml:"currencySymbol"`
	CurrencyCode   string `xml:"currencyCode"`
	Type           string `xml:"type"` // "yearly", ...
}

type personioPosition struct {
	ID                 string                `xml:"id"`
	Subcompany         string                `xml:"subcompany"` // legal entity; kept for later analysis
	Office             string                `xml:"office"`
	AdditionalOffices  []string              `xml:"additionalOffices>office"` // in Personio's docs; not seen on real boards yet
	Department         string                `xml:"department"`
	RecruitingCategory string                `xml:"recruitingCategory"`
	Name               string                `xml:"name"` // the job title
	Descriptions       []personioDescription `xml:"jobDescriptions>jobDescription"`
	EmploymentType     string                `xml:"employmentType"`     // "permanent", "temporary", "intern", ...; becomes Job.EmploymentType
	Seniority          string                `xml:"seniority"`          // kept for later analysis
	Schedule           string                `xml:"schedule"`           // "full-time", "part-time", "full-or-part-time"; kept
	YearsOfExperience  string                `xml:"yearsOfExperience"`  // e.g. "5-7"; kept
	Occupation         string                `xml:"occupation"`         // kept
	OccupationCategory string                `xml:"occupationCategory"` // kept
	Keywords           string                `xml:"keywords"`           // comma separated; kept
	CreatedAt          string                `xml:"createdAt"`          // RFC 3339 with offset, e.g. 2026-11-19T16:20:45+00:00
	Salary             *personioSalary       `xml:"salaryInformation"`  // optional; kept
}

// personioFeed is the whole document. XMLName makes the decoder reject any
// other root element, so an HTML page is never taken for an empty board.
type personioFeed struct {
	XMLName   xml.Name           `xml:"workzag-jobs"`
	Positions []personioPosition `xml:"position"`
	// Unexpected collects every child of the root that is not a <position>.
	// A real feed has none; Fetch treats any as a failure (see fetchFrom).
	Unexpected []personioUnexpectedElement `xml:",any"`
}

type personioUnexpectedElement struct {
	XMLName xml.Name
}

// Personio fetches jobs from Personio job boards. It follows the Lever client.
type Personio struct {
	httpClient   *http.Client
	deHost       string // format with one %s for the slug: "https://%s.jobs.personio.de"
	comHost      string // same for .com, asked after a 404 from deHost
	maxBodyBytes int64
}

// compile-time interface check: ensure Personio implements Source
var _ Source = (*Personio)(nil)

// NewPersonio returns a Personio client. A nil httpClient gets one with a
// 10 second timeout; maxBodyBytes <= 0 means DefaultMaxBodyBytes.
func NewPersonio(httpClient *http.Client, maxBodyBytes int64) *Personio {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	return &Personio{
		httpClient:   httpClient,
		deHost:       "https://%s.jobs.personio.de",
		comHost:      "https://%s.jobs.personio.com",
		maxBodyBytes: maxBodyBytes,
	}
}

// Name returns "personio", the companies.ats value for this source.
func (p *Personio) Name() string {
	return "personio"
}

// Fetch returns all published jobs on the given Personio board. Like the
// other sources, any failure returns a nil slice and an error, and an empty
// board returns an empty slice and nil.
//
// A board missing on the .de host (404) is looked up on the .com host; only
// when both answer 404 is the result ErrNotFound. Any other failure on the
// .de host is returned as is: it says nothing about the .com host.
func (p *Personio) Fetch(ctx context.Context, slug string) ([]Job, error) {
	// The slug becomes part of a host name, so check it before any request.
	if !validPersonioSlug(slug) {
		return nil, fmt.Errorf("personio %q: invalid slug (only letters, digits and - are allowed)", slug)
	}
	jobs, err := p.fetchFrom(ctx, p.deHost, slug)
	if errors.Is(err, ErrNotFound) {
		return p.fetchFrom(ctx, p.comHost, slug)
	}
	return jobs, err
}

// validPersonioSlug reports whether slug is non-empty and made only of ASCII
// letters, digits and "-".
func validPersonioSlug(slug string) bool {
	if slug == "" {
		return false
	}
	for _, r := range slug {
		isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		isDigit := r >= '0' && r <= '9'
		if !isLetter && !isDigit && r != '-' {
			return false
		}
	}
	return true
}

// fetchFrom fetches the board from one Personio host (a format string with
// one %s for the slug).
func (p *Personio) fetchFrom(ctx context.Context, host, slug string) ([]Job, error) {
	boardRoot := fmt.Sprintf(host, slug)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, boardRoot+"/xml", nil)
	if err != nil {
		return nil, fmt.Errorf("personio %s: build request: %w", slug, err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("personio %s: fetch jobs: %w", slug, err)
	}
	defer resp.Body.Close()

	switch statusCode := resp.StatusCode; statusCode {
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("personio %s: status %d: %w", slug, statusCode, ErrRateLimited)
	case http.StatusNotFound:
		return nil, fmt.Errorf("personio %s: %s: status %d: %w", slug, req.URL.Host, statusCode, ErrNotFound)
	case http.StatusOK:
		// continue
	default:
		return nil, fmt.Errorf("personio %s: unexpected status %d", slug, statusCode)
	}

	var feed personioFeed
	if err := decodeXMLBody(resp.Body, &feed, p.maxBodyBytes); err != nil {
		return nil, fmt.Errorf("personio %s: %w", slug, err)
	}
	// The decoder has already refused any other root element (XMLName).
	// Two more answers must not pass as a board, because a successful
	// fetch delists every job it does not contain:
	//   - a root with something else inside (<error>, renamed positions)
	//     would look like an empty board;
	//   - positions without an id cannot be told apart in the database.
	if len(feed.Unexpected) > 0 {
		return nil, fmt.Errorf("personio %s: unexpected element <%s> in the feed", slug, feed.Unexpected[0].XMLName.Local)
	}

	jobs := make([]Job, 0, len(feed.Positions)) // non-nil even when empty
	for i, position := range feed.Positions {
		job := position.toJob(boardRoot)
		if job.SourceJobID == "" {
			return nil, fmt.Errorf("personio %s: position %d has no id", slug, i+1)
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// toJob converts one Personio position to our Job. boardRoot is the host
// that answered, e.g. "https://acme.jobs.personio.de".
func (pp personioPosition) toJob(boardRoot string) Job {
	// Offices: the main office, then the additional ones; trimmed, no
	// repeats, no empty names.
	var offices []string
	for _, name := range append([]string{pp.Office}, pp.AdditionalOffices...) {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(offices, name) {
			offices = append(offices, name)
		}
	}

	var departments []string
	for _, name := range []string{pp.Department, pp.RecruitingCategory} {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(departments, name) {
			departments = append(departments, name)
		}
	}

	// "2026-11-19T16:20:45+00:00" -> "2026-11-19T16:20:45Z". Left empty
	// when the feed sends something else.
	var postedAt string
	if created, err := time.Parse(time.RFC3339, strings.TrimSpace(pp.CreatedAt)); err == nil {
		postedAt = created.UTC().Format(time.RFC3339)
	}

	id := strings.TrimSpace(pp.ID)
	return Job{
		SourceJobID: id,
		Title:       strings.TrimSpace(pp.Name),
		Location:    strings.Join(offices, "; "), // the feed has no remote flag
		Departments: departments,
		Offices:     offices,
		URL:         boardRoot + "/job/" + url.PathEscape(id), // the feed has no URL field
		Description: pp.fullDescription(),
		PostedAt:    postedAt,

		EmploymentType: strings.TrimSpace(pp.EmploymentType),
	}
}

// fullDescription joins the sections of a position into plain text: each
// section's name as a heading line, then its text. Sections are separated
// by a blank line.
func (pp personioPosition) fullDescription() string {
	var parts []string
	for _, section := range pp.Descriptions {
		heading := strings.TrimSpace(section.Name)
		body := htmlToLines(section.Value)
		switch {
		case heading != "" && body != "":
			parts = append(parts, heading+"\n"+body)
		case heading != "":
			parts = append(parts, heading)
		case body != "":
			parts = append(parts, body)
		}
	}
	return strings.Join(parts, "\n\n")
}
