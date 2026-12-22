// Package board looks at a job board before it gets into the company list.
// `gogetjob company add` and the company page of the web UI (#75) share it,
// so both follow the same rules.
package board

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gogetjob/internal/source"
)

// ReadTimeout is how long one Read may take. A sitemap index needs one
// request per child sitemap, a second apart.
const ReadTimeout = time.Minute

// JobURLLister is an optional extra of a Source: a client that can read
// the list of a board's job page URLs without reading a job page (JSON-LD).
type JobURLLister interface {
	ListJobURLs(ctx context.Context, slug string) ([]string, error)
}

var _ JobURLLister = (*source.JSONLD)(nil)

// CleanSlug returns slug in the one spelling that is checked and saved: the
// part that is a host name in lowercase, because "Acme" and "acme" are the
// same host. Two spellings would be two companies with the same jobs.
//
//	personio  Acme                  → acme                  acme.jobs.personio.de
//	workday   Acme/WD1/AcmeCareers  → acme/wd1/AcmeCareers  acme.wd1.myworkdayjobs.com
//	others    unchanged
func CleanSlug(ats, slug string) string {
	switch ats {
	case "personio":
		return strings.ToLower(slug)
	case "workday":
		siteStart := strings.LastIndex(slug, "/") + 1 // 0 when there is no "/": CheckSlug refuses that slug
		return strings.ToLower(slug[:siteStart]) + slug[siteStart:]
	}
	return slug
}

// CheckSlug asks the client of ats whether slug has the form that ATS
// needs. It sends no request. An ATS with no such rule, or with no client,
// passes: an unknown ATS is refused by store.AddCompany.
func CheckSlug(sources map[string]source.Source, ats, slug string) error {
	slugChecker, ok := sources[ats].(source.SlugChecker)
	if !ok {
		return nil
	}
	if err := slugChecker.CheckSlug(slug); err != nil {
		return fmt.Errorf("%s slug %q: %w", ats, slug, err)
	}
	return nil
}

// Reading is what one read of a board found.
type Reading struct {
	JobCount             int
	FirstJobURL          string // only of a JSON-LD board: shows whether the list names job pages
	NamesOnlyItsOwnPage  bool   // only of a JSON-LD board: every URL of the list is the list itself
	IsListWithoutJobURLs bool   // only of a JSON-LD board: more often a wrong list page than a board without jobs
}

// Reader reads boards with the limits of the poll. It is for one read at a
// time: the pacer is not safe for more.
type Reader struct {
	Sources      map[string]source.Source // the ATS clients, by companies.ats
	Pacer        *source.RequestPacer     // the pause between two requests, also of two reads; nil = none
	FetchTimeout time.Duration            // the poll's deadline for one Fetch; a source.SlowSource has its own; 0 = only ReadTimeout
}

// Read reads the board once and counts its jobs, with as few requests as
// its client can: the first page, or the list without its job pages. Every
// failure is an error that names the board, and the first 429 ends the read
// (source.ErrRateLimited).
func (reader Reader) Read(ctx context.Context, ats, slug string) (Reading, error) {
	reader.Pacer.Pause(ctx) // as in the poll, the pause between two boards is outside the deadline
	ctx, cancel := context.WithTimeout(ctx, ReadTimeout)
	defer cancel()
	ctx = source.WithRequestPacer(ctx, reader.Pacer)

	switch client := reader.Sources[ats].(type) {
	case nil:
		return Reading{}, fmt.Errorf("no client for ats %q", ats)
	case JobURLLister:
		jobURLs, err := client.ListJobURLs(ctx, slug)
		if err != nil {
			return Reading{}, err
		}
		if len(jobURLs) == 0 {
			return Reading{IsListWithoutJobURLs: true}, nil
		}
		return Reading{JobCount: len(jobURLs), FirstJobURL: jobURLs[0], NamesOnlyItsOwnPage: namesOnlyItsOwnPage(slug, jobURLs)}, nil
	case source.JobCounter:
		jobCount, err := client.CountJobs(ctx, slug)
		return Reading{JobCount: jobCount}, err
	default:
		// A board too slow for the poll must not pass here: the same deadline.
		fetchTimeout := reader.FetchTimeout
		if slowSource, isSlow := client.(source.SlowSource); isSlow {
			fetchTimeout = slowSource.FetchTimeout()
		}
		if fetchTimeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, fetchTimeout)
			defer cancel()
		}
		jobs, err := client.Fetch(ctx, slug)
		return Reading{JobCount: len(jobs)}, err
	}
}

// namesOnlyItsOwnPage reports whether every job URL is the list page
// itself (the slug without its "#filter"): a home page whose ItemList
// lists only that home page.
func namesOnlyItsOwnPage(slug string, jobURLs []string) bool {
	listURL, _, _ := strings.Cut(slug, "#")
	for _, jobURL := range jobURLs {
		if strings.TrimSuffix(jobURL, "/") != strings.TrimSuffix(listURL, "/") {
			return false
		}
	}
	return true
}
