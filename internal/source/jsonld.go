package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// JSON-LD is not an ATS: it is the schema.org JobPosting block that many
// career sites embed in each job page, for Google Jobs. One generic client
// reads every such site. A company is one list URL (the slug):
//
//	https://jobs.example.com/sitemap.xml          every URL of the list is a job page
//	https://jobs.example.com/sitemap.xml#/job/    only URLs that contain "/job/"
//
// One Fetch:
//
//	1. read the list ─────────────▶ job page URLs  (sitemap, sitemap index, or ItemList)
//	2. look in the page cache ────▶ jobs already read
//	3. read missing / old pages ──▶ at most PagesPerFetch, one after another
//	4. every listed URL has an entry? ── yes ▶ jobs ── no ▶ error (the next poll goes on)
//
// Three facts decide the design:
//
//  1. No list has the title or the place, so every job costs one page
//     request. Pages are cached on disk and read again once a day.
//  2. A successful Fetch delists every stored job it does not contain. So
//     Fetch succeeds only when every listed URL has an entry in the cache;
//     a new big board fails for its first polls, then appears whole.
//     One bad answer never drops a job either: a stored job needs three
//     "no job here" answers in a row (one per fetch), and an emptied list
//     is believed only after it stayed empty for RefreshAfter.
//  3. Every request stays on the host of the list URL: a job URL or a
//     redirect to another host fails, it is never requested.

// JSONLDConfig holds the settings of the JSON-LD client. A zero field
// means its default.
type JSONLDConfig struct {
	CacheDir      string        // folder of the page cache; "" = Fetch fails with an error that says so
	RefreshAfter  time.Duration // an entry older than this is read again; default 24h
	PagesPerFetch int           // most job page requests in one Fetch; default 50
	PageDelay     time.Duration // pause between two job page requests; default 1s
}

// Defaults of JSONLDConfig.
const (
	DefaultJSONLDRefreshAfter  = 24 * time.Hour
	DefaultJSONLDPagesPerFetch = 50
	DefaultJSONLDPageDelay     = time.Second
)

const (
	jsonLDFetchTimeout     = 5 * time.Minute // deadline for one board: 50 pages, a second apart
	jsonLDMaxJobURLs       = 5000            // a longer list is more likely a wrong slug than a board
	jsonLDMaxChildSitemaps = 20              // most child sitemaps of one sitemap index
	jsonLDMaxRedirects     = 10              // the same limit as Go's default client
	jsonLDHTMLTailBytes    = 1024            // </html> must be this close to the end of a page
)

// JSONLD fetches jobs from career sites that embed a schema.org JobPosting
// block (JSON-LD) in each job page. See the header comment.
type JSONLD struct {
	httpClient    *http.Client
	maxBodyBytes  int64
	cacheDir      string
	refreshAfter  time.Duration
	pagesPerFetch int
	pageDelay     time.Duration    // tests set 0 so they do not sleep
	now           func() time.Time // the clock; tests set a fixed one
}

// compile-time interface checks
var _ Source = (*JSONLD)(nil)
var _ SlowSource = (*JSONLD)(nil)
var _ SlugChecker = (*JSONLD)(nil)

// NewJSONLD returns a JSON-LD client. A nil httpClient gets one with a
// 10 second timeout (for one request); maxBodyBytes <= 0 means
// DefaultMaxBodyBytes. A zero (or negative) field of cfg means its default.
func NewJSONLD(httpClient *http.Client, maxBodyBytes int64, cfg JSONLDConfig) *JSONLD {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	if cfg.RefreshAfter <= 0 {
		cfg.RefreshAfter = DefaultJSONLDRefreshAfter
	}
	if cfg.PagesPerFetch <= 0 {
		cfg.PagesPerFetch = DefaultJSONLDPagesPerFetch
	}
	if cfg.PageDelay <= 0 {
		cfg.PageDelay = DefaultJSONLDPageDelay
	}
	return &JSONLD{
		httpClient:    httpClient,
		maxBodyBytes:  maxBodyBytes,
		cacheDir:      cfg.CacheDir,
		refreshAfter:  cfg.RefreshAfter,
		pagesPerFetch: cfg.PagesPerFetch,
		pageDelay:     cfg.PageDelay,
		now:           time.Now,
	}
}

// Name returns "jsonld", the companies.ats value for this source.
func (j *JSONLD) Name() string {
	return "jsonld"
}

// FetchTimeout is the deadline for fetching one board: longer than the
// poll's default, because job pages are read one after another.
func (j *JSONLD) FetchTimeout() time.Duration {
	return jsonLDFetchTimeout
}

// CheckSlug reports whether slug is an https URL with a host, with an
// optional "#filter". It sends no request.
func (j *JSONLD) CheckSlug(slug string) error {
	_, err := parseJSONLDSlug(slug)
	return err
}

// jsonLDBoard is a parsed slug.
type jsonLDBoard struct {
	listURL *url.URL // the list document, without the "#filter"
	filter  string   // "" = every listed URL is a job page
}

// parseJSONLDSlug splits slug into the list URL and the filter after "#".
func parseJSONLDSlug(slug string) (jsonLDBoard, error) {
	if strings.TrimSpace(slug) == "" {
		return jsonLDBoard{}, errors.New("empty slug, want an https list URL such as https://jobs.example.com/sitemap.xml")
	}
	listText, filter, _ := strings.Cut(slug, "#")
	listURL, err := url.Parse(listText)
	if err != nil {
		return jsonLDBoard{}, fmt.Errorf("not a URL: %w", err)
	}
	switch {
	case listURL.Scheme != "https":
		return jsonLDBoard{}, fmt.Errorf("scheme %q, want https (e.g. https://jobs.example.com/sitemap.xml)", listURL.Scheme)
	case listURL.Host == "" || listURL.Opaque != "":
		return jsonLDBoard{}, errors.New("no host, want https://host/path")
	case listURL.User != nil:
		return jsonLDBoard{}, errors.New("user info in the URL is not allowed")
	}
	return jsonLDBoard{listURL: listURL, filter: filter}, nil
}

// isOnBoardHost reports whether candidate may be requested for the board
// of boardURL: scheme https, no user info, and the same host ignoring
// case. The port is part of the host.
func isOnBoardHost(boardURL, candidate *url.URL) bool {
	return candidate.Scheme == "https" &&
		candidate.User == nil &&
		strings.EqualFold(candidate.Host, boardURL.Host)
}

// Fetch returns every job of the board named slug (a list URL). Like the
// other sources, any failure returns a nil slice and an error, and an
// empty list returns an empty slice and nil.
//
// It succeeds only when every listed job page has an entry in the page
// cache: a half board would delist every job that is missing. A board
// that needs more pages than one Fetch may read fails with
// "not finished: <read> of <listed> job pages read" until the cache holds
// all of them.
func (j *JSONLD) Fetch(ctx context.Context, slug string) ([]Job, error) {
	board, err := parseJSONLDSlug(slug)
	if err != nil {
		return nil, fmt.Errorf("jsonld %s: %w", slug, err)
	}
	if j.cacheDir == "" {
		return nil, fmt.Errorf("jsonld %s: no page cache folder set (jsonld.cache_dir)", slug)
	}
	httpClient := j.clientOnBoardHost(board)

	// 1. The list.
	jobURLs, err := j.readJobURLs(ctx, httpClient, board)
	if err != nil {
		return nil, fmt.Errorf("jsonld %s: %w", slug, err)
	}

	// 2. The cache.
	cache := j.loadCache(slug)
	if len(jobURLs) == 0 {
		return j.emptyListResult(slug, cache)
	}
	cache.setEmptySince(time.Time{})
	cache.keepOnly(jobURLs)

	// 3. The pages that are missing or old. The cache is saved even when
	// this stops early, so the next poll goes on from here.
	pages := j.readJobPages(ctx, httpClient, cache, jobURLs)
	if err := j.saveCacheIfChanged(slug, cache); err != nil {
		return nil, err
	}

	// 4. Whole board or nothing.
	readCount := cache.countEntries(jobURLs)
	if pages.stoppedBy != nil || readCount < len(jobURLs) {
		return nil, pages.notFinishedError(slug, readCount, len(jobURLs))
	}
	return cache.jobs(jobURLs), nil
}

// emptyListResult decides what a list with no job URL means. While the
// cache holds jobs, it is believed only after it stayed empty for
// refreshAfter: a site that shows an empty list for a while (a deploy, a
// broken search backend) must not delist the whole board.
func (j *JSONLD) emptyListResult(slug string, cache *jsonLDCache) ([]Job, error) {
	now := j.now()
	if cache.hasJobEntry() {
		// A time after now means the clock went back: start again from now.
		if cache.emptySince.IsZero() || cache.emptySince.After(now) {
			cache.setEmptySince(now)
		}
		if now.Sub(cache.emptySince) < j.refreshAfter {
			if err := j.saveCacheIfChanged(slug, cache); err != nil {
				return nil, err
			}
			believedAt := cache.emptySince.Add(j.refreshAfter).UTC().Format(time.RFC3339)
			return nil, fmt.Errorf("jsonld %s: list is empty while the page cache holds jobs; believed if still empty at %s", slug, believedAt)
		}
	}
	cache.removeAll()
	cache.setEmptySince(time.Time{})
	if err := j.saveCacheIfChanged(slug, cache); err != nil {
		return nil, err
	}
	return []Job{}, nil
}

// saveCacheIfChanged writes the cache file only when this fetch changed
// something: an unchanged board costs no disk write.
func (j *JSONLD) saveCacheIfChanged(slug string, cache *jsonLDCache) error {
	if !cache.changed {
		return nil
	}
	if err := j.saveCache(slug, cache); err != nil {
		return fmt.Errorf("jsonld %s: save page cache: %w", slug, err)
	}
	return nil
}

// clientOnBoardHost returns a shallow copy of the client (same timeout and
// transport) that follows a redirect only to the board's host.
func (j *JSONLD) clientOnBoardHost(board jsonLDBoard) *http.Client {
	client := *j.httpClient
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= jsonLDMaxRedirects {
			return fmt.Errorf("stopped after %d redirects", jsonLDMaxRedirects)
		}
		if !isOnBoardHost(board.listURL, request.URL) {
			return fmt.Errorf("redirect to %s://%s leaves the board's host", request.URL.Scheme, request.URL.Host)
		}
		return nil
	}
	return &client
}

// jobPagesRead is how the page loop of one fetch went.
type jobPagesRead struct {
	rateLimited  bool   // a page answered 429; the loop stopped there
	firstFailure string // "<url>: <reason>" of the first page read that failed; "" = none
	stoppedBy    error  // the context ended (the poller's deadline); the loop stopped there
}

// notFinishedError says how far the board is, and why a page failed.
func (pages jobPagesRead) notFinishedError(slug string, readCount, listedCount int) error {
	message := fmt.Sprintf("jsonld %s: not finished: %d of %d job pages read", slug, readCount, listedCount)
	if pages.firstFailure != "" {
		message += "; first failure: " + pages.firstFailure
	}
	switch {
	case pages.stoppedBy != nil:
		return fmt.Errorf("%s; stopped: %w", message, pages.stoppedBy)
	case pages.rateLimited:
		return fmt.Errorf("%s: %w", message, ErrRateLimited)
	default:
		return errors.New(message)
	}
}

// readJobPages reads the pages that have no entry (in list order), then
// the old ones (oldest first), at most pagesPerFetch, with a pause between
// two requests, and stores what each gave in the cache.
func (j *JSONLD) readJobPages(ctx context.Context, httpClient *http.Client, cache *jsonLDCache, jobURLs []string) jobPagesRead {
	var pages jobPagesRead
	toRead := cache.pagesToRead(jobURLs, j.now(), j.refreshAfter)
	if len(toRead) > j.pagesPerFetch {
		toRead = toRead[:j.pagesPerFetch]
	}

	for i, pageURL := range toRead {
		if i > 0 {
			if err := sleepContext(ctx, j.pageDelay); err != nil {
				pages.stoppedBy = err
				return pages
			}
		}
		result, job, reason := j.readJobPage(ctx, httpClient, pageURL)
		if err := ctx.Err(); err != nil {
			// The answer may be cut off by the deadline: do not trust it.
			pages.stoppedBy = err
			return pages
		}
		if reason != nil && pages.firstFailure == "" {
			pages.firstFailure = pageURL + ": " + reason.Error()
		}
		switch result {
		case jobPageHasJob:
			cache.setJob(pageURL, j.now(), job)
		case jobPageHasNoJob:
			cache.setNoJob(pageURL, j.now())
		case jobPageRateLimited:
			pages.rateLimited = true
			return pages
		case jobPageFailed:
			// The old entry (if any) stays with its old read time, so the
			// page is tried again on the next fetch.
		}
	}
	return pages
}

// sleepContext waits for d, or less when ctx ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// jobPageResult is what one job page request gave.
type jobPageResult int

const (
	jobPageFailed      jobPageResult = iota // keep the old entry, try again next fetch
	jobPageHasJob                           // a JobPosting with a title
	jobPageHasNoJob                         // 200 without a JobPosting, 404 or 410: no job here (a stored job needs 3 in a row)
	jobPageRateLimited                      // 429: no more page requests in this fetch
)

// readJobPage requests one job page and reads its first JobPosting.
// reason says why the read failed or was rate limited; nil otherwise.
func (j *JSONLD) readJobPage(ctx context.Context, httpClient *http.Client, pageURL string) (result jobPageResult, job Job, reason error) {
	statusCode, body, err := j.get(ctx, httpClient, pageURL)
	if err != nil {
		return jobPageFailed, Job{}, err
	}
	switch statusCode {
	case http.StatusOK:
		// continue
	case http.StatusNotFound, http.StatusGone:
		return jobPageHasNoJob, Job{}, nil
	case http.StatusTooManyRequests:
		return jobPageRateLimited, Job{}, fmt.Errorf("status %d", statusCode)
	default:
		return jobPageFailed, Job{}, fmt.Errorf("unexpected status %d", statusCode)
	}

	// A cut-off page may have lost its block: never conclude "no job
	// here" from it.
	if !htmlIsComplete(body) {
		return jobPageFailed, Job{}, errors.New("page cut off: no </html> at its end")
	}
	posting, found, err := firstJobPosting(body)
	switch {
	case err != nil:
		return jobPageFailed, Job{}, err
	case !found:
		return jobPageHasNoJob, Job{}, nil
	}
	job = posting.toJob()
	if job.Title == "" {
		return jobPageFailed, Job{}, errors.New("JobPosting without a title")
	}
	return jobPageHasJob, job, nil
}

// get requests requestURL. It returns the status, and the body only for a
// 200 answer. A body above maxBodyBytes, or shorter than its
// Content-Length, is an error.
func (j *JSONLD) get(ctx context.Context, httpClient *http.Client, requestURL string) (statusCode int, body []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, nil
	}

	// Read one byte past the limit: getting it means the body is too big.
	body, err = io.ReadAll(io.LimitReader(resp.Body, j.maxBodyBytes+1))
	if err != nil {
		return 0, nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(body)) > j.maxBodyBytes {
		return 0, nil, fmt.Errorf("response larger than %d bytes", j.maxBodyBytes)
	}
	return resp.StatusCode, body, nil
}
