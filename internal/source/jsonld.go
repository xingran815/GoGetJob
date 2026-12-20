package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"gogetjob/internal/util"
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
//	                                (pause: page_delay, or a longer Crawl-delay of robots.txt)
//	4. every listed URL has an entry? ── yes ▶ jobs ── no ▶ error (the next poll goes on)
//	   more page reads failed than the board has fresh jobs (and 3 or more)?
//	                                     yes ▶ error (the site blocks its job pages)
//
// Three facts decide the design:
//
//  1. No list has the title or the place, so every job costs one page
//     request. Pages are cached on disk and read again once a day.
//     One job listed under two URLs, /job/2 and /job/2/fr (one per
//     language), is one job: the pages' blocks have the same "@id", and
//     one URL lies under the other (jsonLDCache.laterVersions).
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
	PagesPerFetch int           // most job page requests in one Fetch; default 200
	PageDelay     time.Duration // pause between two job page requests; default 1s; a longer Crawl-delay of the site's robots.txt wins
}

// Defaults of JSONLDConfig.
const (
	DefaultJSONLDRefreshAfter  = 24 * time.Hour
	DefaultJSONLDPagesPerFetch = 200
	DefaultJSONLDPageDelay     = time.Second
)

const (
	jsonLDFetchTimeout      = 5 * time.Minute // deadline for one board: 200 pages, a second apart, take 4 to 5 minutes
	jsonLDMaxJobURLs        = 5000            // a longer list is more likely a wrong slug than a board
	jsonLDMaxListedURLs     = 50000           // most <loc>s of the list and its child sitemaps together, before the filter
	jsonLDMaxChildSitemaps  = 20              // most child sitemaps of one sitemap index
	jsonLDMaxRedirects      = 10              // the same limit as Go's default client
	jsonLDHTMLTailBytes     = 1024            // </html> must be this close to the end of a page
	jsonLDMaxErrorTextBytes = 200             // most bytes of the site's text quoted in one error (quoteSiteText)
)

// jsonLDTypicalPageTime is what one job page request is taken to cost
// when pages are planned (pagesThatFitIn).
const jsonLDTypicalPageTime = 400 * time.Millisecond

// jsonLDFailedReadsBeforeBoardFails is how many page reads of one fetch
// must fail (and be more than the board's fresh jobs: isBlockedBoard)
// before the whole board fails: a site that blocks its job pages must show
// up as a failing board. One or two broken pages must not: they would fail
// the board forever.
const jsonLDFailedReadsBeforeBoardFails = 3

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
var _ PoolNamer = (*JSONLD)(nil)

// NewJSONLD returns a JSON-LD client. A nil httpClient gets one with a
// 10 second timeout (for one request) that reaches only public addresses
// (NewPublicOnlyTransport); maxBodyBytes <= 0 means
// DefaultMaxBodyBytes. A zero (or negative) field of cfg means its default.
func NewJSONLD(httpClient *http.Client, maxBodyBytes int64, cfg JSONLDConfig) *JSONLD {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second, Transport: NewPublicOnlyTransport()}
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

// PoolName names the worker pool of the board named slug: one per site
// (the host name of the list URL, in lower case, without port or a
// trailing dot), so two sites never wait for each other and two boards on
// one site share that site's workers.
//
//	https://Jobs.Example.com:443/sitemap.xml#/job/  →  "jsonld jobs.example.com"
//
// A slug that does not parse gets the pool "jsonld"; its Fetch fails.
func (j *JSONLD) PoolName(slug string) string {
	board, err := parseJSONLDSlug(slug)
	if err != nil {
		return j.Name()
	}
	hostName := strings.TrimSuffix(board.listURL.Hostname(), ".")
	return j.Name() + " " + string(asciiLower([]byte(hostName)))
}

// CheckSlug reports whether slug is an https URL with an ASCII host, with
// an optional "#filter", and no hidden character anywhere. It sends no
// request.
func (j *JSONLD) CheckSlug(slug string) error {
	_, err := parseJSONLDSlug(slug)
	return err
}

// ListJobURLs reads only the list of the board named slug and returns its
// job page URLs, the ones Fetch would read (readJobURLs). It requests no
// job page and needs no page cache. `company add` calls it to say what the
// list of a new board holds: a list with no job URL is more often a wrong
// list page than a board without jobs (#31, point 7).
//
//	https://jobs.example.com/sitemap.xml  →  [https://jobs.example.com/job/1 https://jobs.example.com/job/2]
//
// Any failure returns a nil slice and an error; so does a "#filter" that
// drops every listed URL. A list without URLs returns an empty slice and nil.
func (j *JSONLD) ListJobURLs(ctx context.Context, slug string) ([]string, error) {
	board, err := parseJSONLDSlug(slug)
	if err != nil {
		return nil, fmt.Errorf("jsonld %s: %w", slug, err)
	}
	jobURLs, err := j.readJobURLs(ctx, j.clientOnBoardHost(board), board)
	if err != nil {
		return nil, fmt.Errorf("jsonld %s: %w", slug, err)
	}
	return jobURLs, nil
}

// jsonLDBoard is a parsed slug.
type jsonLDBoard struct {
	listURL *url.URL // the list document, without the "#filter"
	filter  string   // "" = every listed URL is a job page
}

// parseJSONLDSlug splits slug into the list URL and the filter after "#".
// A hidden character (isHiddenCharacter) anywhere, the filter included,
// is refused: the slug would not read as what it is.
func parseJSONLDSlug(slug string) (jsonLDBoard, error) {
	if strings.TrimSpace(slug) == "" {
		return jsonLDBoard{}, errors.New("empty slug, want an https list URL such as https://jobs.example.com/sitemap.xml")
	}
	if at := strings.IndexFunc(slug, isHiddenCharacter); at >= 0 {
		hidden, _ := utf8.DecodeRuneInString(slug[at:])
		return jsonLDBoard{}, fmt.Errorf("hidden character %U at byte %d (a control or format character)", hidden, at)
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
	case !isASCII(listURL.Host):
		return jsonLDBoard{}, fmt.Errorf("host %q is not ASCII, use its xn-- form (punycode)", listURL.Host)
	}
	return jsonLDBoard{listURL: listURL, filter: filter}, nil
}

// isOnBoardHost reports whether candidate may be requested for the board
// of boardURL: scheme https, no user info, and the same host and port,
// compared in ASCII lower case. A non-ASCII host is another host: DNS sees
// its xn-- form, and Unicode case folding would make "ſ" (U+017F) equal "s".
func isOnBoardHost(boardURL, candidate *url.URL) bool {
	return candidate.Scheme == "https" &&
		candidate.User == nil &&
		isASCII(candidate.Host) &&
		bytes.Equal(asciiLower([]byte(candidate.Host)), asciiLower([]byte(boardURL.Host)))
}

// isASCII reports whether text holds only ASCII bytes.
func isASCII(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// Fetch returns every job of the board named slug (a list URL). Like the
// other sources, any failure returns a nil slice and an error, and an
// empty list returns an empty slice and nil.
//
// It succeeds only when every listed job page has an entry in the page
// cache (a job or "no job here"): a half board would delist every job
// that is missing. A board
// that needs more pages than one Fetch may read fails with
// "not finished: <read> of <listed> job pages read" until the cache holds
// all of them.
//
// It also fails when more page reads of this fetch failed than the board
// has fresh jobs (isBlockedBoard): the site blocks its job pages, and the
// poller must count that.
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
	jobURLs, listErr := j.readJobURLs(ctx, httpClient, board)
	isFilterEmpty := errors.Is(listErr, errFilterMatchesNothing)
	if listErr != nil && !isFilterEmpty {
		return nil, fmt.Errorf("jsonld %s: %w", slug, listErr)
	}

	// 2. The cache.
	cache := j.loadCache(slug)
	if isFilterEmpty {
		return j.filterMatchesNothingResult(slug, cache, listErr)
	}
	if len(jobURLs) == 0 {
		return j.emptyListResult(slug, cache, "list is empty")
	}
	cache.setEmptySince(time.Time{})
	cache.keepOnly(jobURLs, j.now(), j.refreshAfter)

	// 3. The pages that are missing or old. The cache is saved even when
	// this stops early, so the next poll goes on from here.
	pages := j.readJobPages(ctx, httpClient, slug, board, cache, jobURLs)
	if pages.stoppedBy != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		pages.stoppedBy = context.DeadlineExceeded // ctx.Err() of WithAnswerTimeout says Canceled
	}
	if err := j.saveCacheIfChanged(slug, cache); err != nil {
		return nil, err
	}

	// 4. Whole board or nothing. A loop that stopped early (a 429, the
	// deadline) still gives the whole board when every listed page has an
	// entry: the pages not refreshed keep their old entries.
	readCount := cache.countEntries(jobURLs)
	if readCount < len(jobURLs) {
		return nil, pages.notFinishedError(slug, readCount, len(jobURLs))
	}
	freshJobCount := cache.countFreshJobs(jobURLs, j.now(), j.refreshAfter)
	if pages.isBlockedBoard(freshJobCount) {
		return nil, fmt.Errorf("jsonld %s: %s; more page reads failed than the board has fresh jobs (%d), so the board fails (its old entries are kept)", slug, pages.failedReadsText(), freshJobCount)
	}
	if pages.rateLimitedBy != nil {
		// No error reaches the poller, so the 429 (and its Retry-After) is logged here.
		log.Printf("jsonld %s: refresh stopped by %v; the old entries are kept", slug, pages.rateLimitedBy)
	}
	if pages.failedCount > 0 {
		log.Printf("jsonld %s: %s", slug, pages.failedReadsText())
	}
	return cache.jobs(jobURLs), nil
}

// emptyListResult decides what a list with no job URL means. It is
// believed at once only when the cache shows a board that was empty
// already (isKnownEmpty). Otherwise it is believed only after it stayed
// empty for refreshAfter:
//
//	the cache holds jobs      a site may show an empty list for a while (a deploy, a broken search backend)
//	the cache is not known    a new board, or a lost cache file: the poller may have stored jobs
func (j *JSONLD) emptyListResult(slug string, cache *jsonLDCache, whatIsEmpty string) ([]Job, error) {
	now := j.now()
	if !cache.isKnownEmpty() {
		// A time after now means the clock went back: start again from now.
		if cache.emptySince.IsZero() || cache.emptySince.After(now) {
			cache.setEmptySince(now)
		}
		if now.Sub(cache.emptySince) < j.refreshAfter {
			if err := j.saveCacheIfChanged(slug, cache); err != nil {
				return nil, err
			}
			doubt := "the page cache holds jobs"
			if !cache.hasJobEntry() {
				doubt = "the page cache cannot tell whether jobs were stored (a new board, or a lost cache file)"
			}
			believedAt := cache.emptySince.Add(j.refreshAfter).UTC().Format(time.RFC3339)
			return nil, fmt.Errorf("jsonld %s: %s while %s; believed if still empty at %s", slug, whatIsEmpty, doubt, believedAt)
		}
	}
	cache.removeAll()
	cache.setEmptySince(time.Time{})
	if err := j.saveCacheIfChanged(slug, cache); err != nil {
		return nil, err
	}
	return []Job{}, nil
}

// filterMatchesNothingResult decides what a non-empty list means whose
// URLs the filter all drops. For an unknown board (no valid cache file) it is
// an error: more likely a typo in a new slug. For a known board the last job
// may have closed: it is treated like an empty list, also once that empty
// list is believed.
func (j *JSONLD) filterMatchesNothingResult(slug string, cache *jsonLDCache, listErr error) ([]Job, error) {
	if !cache.isKnown {
		return nil, fmt.Errorf("jsonld %s: %w", slug, listErr)
	}
	return j.emptyListResult(slug, cache, listErr.Error())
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
			return fmt.Errorf("redirect to %s leaves the board's host", quoteSiteText(request.URL.Scheme+"://"+request.URL.Host))
		}
		return nil
	}
	return &client
}

// jobPagesRead is how the page loop of one fetch went.
type jobPagesRead struct {
	rateLimitedBy error  // "<url>: status 429 (Retry-After ...)" of the job page that stopped the loop; nil = none
	firstFailure  string // "<url>: <reason>" of the first page read that failed (not a 429); "" = none
	failedCount   int    // how many page reads failed (not a 429)
	triedCount    int    // page reads that gave an answer or failed; not the 429, not a read cut by the context
	stoppedBy     error  // the context ended (the poller's deadline, a cancel); the loop stopped there
	outOfTime     bool   // not every page to read fits before the deadline: the plan was cut before the loop, or the loop stopped before a page
}

// isBlockedBoard reports whether so many page reads of this fetch failed
// that the site, not a page, must be the problem: at least
// jsonLDFailedReadsBeforeBoardFails, and more than the board has fresh
// jobs (freshJobCount: jsonLDCache.countFreshJobs).
//
//	failed  fresh jobs
//	    40           0  →  true     a board of 40 pages, blocked for a day: no job is fresh any more
//	     3          37  →  false    3 broken pages of 40: the board goes on, one log line per fetch
//	    48           2  →  true     a new board: 48 of its 50 pages answer 403
//	     2           0  →  false    one or two failed reads never fail a board
//
// The failures are not compared with the reads of this fetch: a broken
// page is tried again on every fetch, a healthy one once per refreshAfter,
// so most fetches read the broken pages only ("3 of 3 page reads failed").
func (pages jobPagesRead) isBlockedBoard(freshJobCount int) bool {
	return pages.failedCount >= jsonLDFailedReadsBeforeBoardFails &&
		pages.failedCount > freshJobCount
}

// failedReadsText says how many page reads of this fetch failed, and why
// the first one did. Only for a fetch with a failed read.
//
//	48 of 50 page reads failed, first: https://jobs.example.com/job/1: unexpected status 403
func (pages jobPagesRead) failedReadsText() string {
	return fmt.Sprintf("%d of %d page reads failed, first: %s", pages.failedCount, pages.triedCount, pages.firstFailure)
}

// notFinishedError says how far the board is, why the loop stopped, and
// how many page reads failed (failedReadsText).
//
//	not finished: 150 of 1184 job pages read
//	not finished: stopped by the fetch deadline after 150 of 1184 job pages
//	not finished: 0 of 50 job pages read; 50 of 50 page reads failed, first: <url>: unexpected status 403
func (pages jobPagesRead) notFinishedError(slug string, readCount, listedCount int) error {
	message := fmt.Sprintf("jsonld %s: not finished: %d of %d job pages read", slug, readCount, listedCount)
	switch {
	case errors.Is(pages.stoppedBy, context.Canceled):
		message = fmt.Sprintf("jsonld %s: not finished: cancelled after %d of %d job pages", slug, readCount, listedCount)
	case pages.stoppedBy != nil, pages.outOfTime:
		message = fmt.Sprintf("jsonld %s: not finished: stopped by the fetch deadline after %d of %d job pages", slug, readCount, listedCount)
	}
	if pages.firstFailure != "" {
		message += "; " + pages.failedReadsText()
	}
	switch {
	case pages.stoppedBy != nil:
		return fmt.Errorf("%s: %w", message, pages.stoppedBy)
	case pages.rateLimitedBy != nil:
		return fmt.Errorf("%s; stopped by %w", message, pages.rateLimitedBy)
	default:
		return errors.New(message)
	}
}

// readJobPages reads the pages that were never read, then the old ones
// (order: pagesToRead), at most pagesPerFetch, with a pause between two
// requests, and stores what each gave in the cache.
//
// The pause is readPagePause. No more pages are planned than fit before
// the deadline (pagesThatFitBeforeDeadline).
func (j *JSONLD) readJobPages(ctx context.Context, httpClient *http.Client, slug string, board jsonLDBoard, cache *jsonLDCache, jobURLs []string) jobPagesRead {
	var pages jobPagesRead
	toRead := cache.pagesToRead(jobURLs, j.now(), j.refreshAfter)
	if len(toRead) > j.pagesPerFetch {
		toRead = toRead[:j.pagesPerFetch]
	}

	pagePause, err := j.readPagePause(ctx, httpClient, board, len(toRead))
	if err != nil {
		pages.stoppedBy = err
		return pages
	}
	if fitCount := pagesThatFitBeforeDeadline(ctx, pagePause, httpClient.Timeout); fitCount < len(toRead) {
		toRead, pages.outOfTime = toRead[:fitCount], true
	}

	for i, pageURL := range toRead {
		outOfTime, err := j.waitForPage(ctx, httpClient, i, pagePause)
		if outOfTime || err != nil {
			pages.outOfTime, pages.stoppedBy = outOfTime, err
			return pages
		}
		result, job, postingID, reason := j.readJobPage(ctx, httpClient, pageURL)
		if err := ctx.Err(); err != nil {
			// The answer may be cut off by the deadline: do not trust it.
			pages.stoppedBy = err
			return pages
		}
		if reason != nil && pages.firstFailure == "" && result != jobPageRateLimited {
			pages.firstFailure = shownPageURL(pageURL) + ": " + reason.Error()
		}
		switch result {
		case jobPageHasJob:
			cache.setJob(pageURL, j.now(), job, postingID)
		case jobPageHasNoJob:
			cache.setNoJob(pageURL, j.now())
		case jobPageRateLimited:
			pages.rateLimitedBy = fmt.Errorf("%s: %w", shownPageURL(pageURL), reason)
			return pages
		case jobPageFailed:
			// A page read before keeps its old entry and read time, so it
			// is tried again on the next fetch. A page never read counts
			// the failure.
			pages.failedCount++
			j.countFailedRead(slug, cache, pageURL, reason)
		}
		pages.triedCount++
	}
	return pages
}

// readPagePause returns the pause between two job page requests of this
// fetch: pageDelay, or the Crawl-delay of the site's robots.txt when that
// is longer (readCrawlDelay). A fetch that reads fewer than two pages
// never pauses, so it does not ask for robots.txt.
//
// err is not nil only when ctx ended.
func (j *JSONLD) readPagePause(ctx context.Context, httpClient *http.Client, board jsonLDBoard, pageCount int) (pause time.Duration, err error) {
	if pageCount < 2 {
		return j.pageDelay, nil
	}
	crawlDelay, err := j.readCrawlDelay(ctx, httpClient, board)
	if err != nil {
		return 0, err
	}
	return max(j.pageDelay, crawlDelay), nil
}

// pagesThatFitBeforeDeadline is how many job page requests can be planned
// before the deadline of ctx, with pagePause between two of them (or the
// worker's own pause when that is longer). A context without a deadline
// fits any number.
func pagesThatFitBeforeDeadline(ctx context.Context, pagePause, requestTimeout time.Duration) int {
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		return math.MaxInt
	}
	if pacer := requestPacerFrom(ctx); pacer != nil {
		pagePause = max(pagePause, pacer.delay)
	}
	return pagesThatFitIn(time.Until(deadline), pagePause, requestTimeout)
}

// pagesThatFitIn is how many job page requests fit in timeLeft. Every
// page but the last is taken to cost pagePause + jsonLDTypicalPageTime;
// the last one may take the client's whole requestTimeout (waitForPage
// starts no page that could be cut off).
//
//	5 min left, 5 s pause, 10 s timeout  →  1 + (300 s − 10 s) / 5.4 s = 54 pages
//	5 min left, 1 s pause, 10 s timeout  →  1 + (300 s − 10 s) / 1.4 s = 208 pages (PagesPerFetch, 200, is less)
//
// It is a plan, not a promise: a slow site still runs out of time, and
// waitForPage stops the loop then.
func pagesThatFitIn(timeLeft, pagePause, requestTimeout time.Duration) int {
	if timeLeft < requestTimeout {
		return 0
	}
	return 1 + int((timeLeft-requestTimeout)/(pagePause+jsonLDTypicalPageTime))
}

// waitForPage pauses before page number i of the loop. Before the first
// page it is the poll's pause after the request before (the worker's pacer;
// none without one). Before every later page it is pagePause, or the poll's
// pause when that is longer. Instead it says why the loop must stop:
// outOfTime when the pause and a request that takes the client's whole
// Timeout would not fit before the deadline (a page cut off by the
// deadline is not trusted, so it would be wasted), or err when ctx ended.
func (j *JSONLD) waitForPage(ctx context.Context, httpClient *http.Client, i int, pagePause time.Duration) (outOfTime bool, err error) {
	pacer := requestPacerFrom(ctx)
	pause := pacer.duePause()
	if i > 0 {
		pause = max(pause, pagePause)
	}
	if !hasTimeLeft(ctx, pause+httpClient.Timeout) {
		return true, nil
	}
	if err := pacer.pauseFor(ctx, pause); err != nil {
		return false, err
	}
	pacer.markRequestSent() // the pause above was at least the pacer's
	return false, nil
}

// hasTimeLeft reports whether needed fits before the deadline of ctx. A
// context without a deadline always has time.
func hasTimeLeft(ctx context.Context, needed time.Duration) bool {
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		return true
	}
	return time.Until(deadline) >= needed
}

// countFailedRead records a failed read of pageURL. A page never read that
// failed jsonLDFailuresBeforeNoJob reads in a row becomes "no job here", so
// the board can finish without it; one log line says so.
func (j *JSONLD) countFailedRead(slug string, cache *jsonLDCache, pageURL string, reason error) {
	failures := cache.addFailedRead(pageURL)
	if failures < jsonLDFailuresBeforeNoJob {
		return
	}
	cache.setNoJob(pageURL, j.now())
	log.Printf("jsonld %s: page %s failed %d reads in a row; stored as no job here until its next refresh; last reason: %v", slug, shownPageURL(pageURL), failures, reason)
}

// maxShownURLRunes is how many characters of a page URL a message shows.
const maxShownURLRunes = 500

// shownPageURL is pageURL for a log line or an error. The site chose it, so it
// can be endless or hold the start of a terminal command.
func shownPageURL(pageURL string) string { return util.OneLine(pageURL, maxShownURLRunes) }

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
// postingID is the block's posting ID ("" = none; jsonLDJobPosting.postingID).
func (j *JSONLD) readJobPage(ctx context.Context, httpClient *http.Client, pageURL string) (result jobPageResult, job Job, postingID string, reason error) {
	statusCode, body, _, err := j.get(ctx, httpClient, pageURL)
	if errors.Is(err, ErrRateLimited) {
		return jobPageRateLimited, Job{}, "", err
	}
	if err != nil {
		return jobPageFailed, Job{}, "", err
	}
	switch statusCode {
	case http.StatusOK:
		// continue
	case http.StatusNotFound, http.StatusGone:
		return jobPageHasNoJob, Job{}, "", nil
	default:
		return jobPageFailed, Job{}, "", fmt.Errorf("unexpected status %d", statusCode)
	}

	// A cut-off page may have lost its block: never conclude "no job
	// here" from it.
	if !htmlIsComplete(body) {
		return jobPageFailed, Job{}, "", errors.New("page cut off: no </html> at its end")
	}
	posting, found, err := firstJobPosting(body)
	switch {
	case err != nil:
		return jobPageFailed, Job{}, "", err
	case !found:
		return jobPageHasNoJob, Job{}, "", nil
	}
	job = posting.toJob()
	if job.Title == "" {
		return jobPageFailed, Job{}, "", errors.New("JobPosting without a title")
	}
	return jobPageHasJob, job, posting.postingID(), nil
}

// get requests requestURL. It returns the status, the body only for a 200
// answer, and the URL that answered: after redirects (which stay on the
// board's host), it is not requestURL. A body above maxBodyBytes, or
// shorter than its Content-Length, is an error. So is a 429: it wraps
// ErrRateLimited and names the Retry-After header.
func (j *JSONLD) get(ctx context.Context, httpClient *http.Client, requestURL string) (statusCode int, body []byte, reachedURL *url.URL, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := httpClient.Do(req)
	if err != nil {
		// Do's error repeats the URL; after a redirect, the Location the
		// site sent (any length, any text). Keep only the reason: the
		// callers name the URL they asked for.
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return 0, nil, nil, fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()
	reachedURL = resp.Request.URL
	if resp.StatusCode == http.StatusTooManyRequests {
		return resp.StatusCode, nil, reachedURL, fmt.Errorf("status %d (%s): %w", resp.StatusCode, retryAfterText(resp.Header), ErrRateLimited)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, reachedURL, nil
	}

	// Read one byte past the limit: getting it means the body is too big.
	body, err = io.ReadAll(io.LimitReader(resp.Body, j.maxBodyBytes+1))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(body)) > j.maxBodyBytes {
		return 0, nil, nil, fmt.Errorf("response larger than %d bytes", j.maxBodyBytes)
	}
	return resp.StatusCode, body, reachedURL, nil
}
