// Package source fetches job postings from applicant tracking systems (ATS).
package source

import (
	"context"
	"time"
)

// Job represents a job posting fetched from an applicant tracking system (ATS).
type Job struct {
	SourceJobID    string
	Title          string
	Location       string
	Departments    []string
	Offices        []string
	URL            string
	Description    string
	PostedAt       string
	Hidden         bool   // Ashby has non-public jobs; zero value = shown on the board
	EmploymentType string // "FullTime", "Contract" ...
}

// JobRef names one job on a board: what a source needs to ask for its detail.
type JobRef struct {
	SourceJobID string // the job's id inside the ATS
	URL         string // the job's public page; some sources fetch the detail from it
}

// Detail is what a detail request adds to a job from the list.
// It is a struct, so a later field needs no new method.
type Detail struct {
	Description    string   // plain text, never empty on success
	Location       string   // all places as one text: "Example City; Other City". Empty = the detail has none, keep the list's value
	Offices        []string // the same places one by one: ["Example City" "Other City"]. nil = keep the list's value
	PostedAt       string   // same format as Job.PostedAt, e.g. "2026-11-26T00:00:00Z". Empty = keep the list's value
	EmploymentType string   // as the ATS sends it, e.g. "Full time". Empty = keep the list's value
}

// DetailFetcher is an optional extra of a Source: an ATS whose list has no
// description implements it. A Source without it already has the whole job.
type DetailFetcher interface {
	// FetchDetail fetches the detail of one job on the board named slug.
	// On any failure it returns a zero Detail and an error: ErrNotFound
	// when the job is gone, ErrRateLimited when the ATS says slow down.
	FetchDetail(ctx context.Context, slug string, ref JobRef) (Detail, error)
}

// SlugChecker is an optional extra of a Source: an ATS whose slug has a
// fixed form checks it. `company add` asks it before it stores a company,
// so a mistyped slug is refused at once and not at the next poll. A Source
// without it takes any slug.
type SlugChecker interface {
	// CheckSlug returns nil when slug has the form this source needs. It
	// looks at the text only and sends no request.
	CheckSlug(slug string) error
}

// JobCounter is an optional extra of a Source whose Fetch reads a board in
// many requests (Workday, SmartRecruiters). The check of a new board asks
// it instead of Fetch. A Source without it needs only one or two requests.
type JobCounter interface {
	// CountJobs returns how many jobs the board named slug says it has,
	// from the first page of its list. Its errors are those of Fetch.
	CountJobs(ctx context.Context, slug string) (int, error)
}

// SlowSource is an optional extra of a Source: an ATS whose board needs
// many requests (Workday) or one slow, large answer (Lever) names its own
// deadline for one Fetch. The poller uses it instead of the poll's fetch
// timeout. A Source without it is fast enough.
type SlowSource interface {
	// FetchTimeout is the deadline for one Fetch of one board.
	FetchTimeout() time.Duration
}

// HostPerBoard is an optional extra of a Source: an ATS that serves each
// company from its own host (Workday: acme.wd1.myworkdayjobs.com) names
// that host. After a 429 the detail stage stops only that host for the
// rest of the run. A Source without it is one host for all its companies
// (SmartRecruiters: api.smartrecruiters.com), so a 429 stops them all.
type HostPerBoard interface {
	// BoardHost returns the host name that serves the board named slug,
	// in lower case. It looks at the text only and sends no request. ""
	// means the slug names no host; the stage then uses the ATS's one host.
	BoardHost(slug string) string
}

// PoolNamer is an optional extra of a Source whose boards do not share one
// rate limit (JSON-LD: each site has its own). The poller gives each pool
// name its own workers. A Source without it is one pool: all its boards
// share the limit of the ATS.
type PoolNamer interface {
	// PoolName names the pool of the board named slug, e.g.
	// "jsonld jobs.example.com". Boards with the same name share workers.
	PoolName(slug string) string
}

// Source is one ATS's public job board API.
type Source interface {
	// Name is the ATS name, the same as companies.ats in the DB (e.g. "greenhouse").
	Name() string
	// Fetch returns every job on the board of the company with this slug.
	// Any failure returns (nil, err); an empty board returns (empty, nil).
	// The poller relies on this: only a successful fetch delists jobs.
	Fetch(ctx context.Context, slug string) ([]Job, error)
}
