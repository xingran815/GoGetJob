package source

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The page cache keeps, per board, what each job page gave and when it
// was read. One JSON file per board in the cache folder:
//
//	{"version": 2, "slug": "https://jobs.example.com/sitemap.xml#/job/",
//	 "empty_since": "...",                                  ← only while the list is empty
//	 "entries": {"https://jobs.example.com/job/1": {"read_at": "...", "job": {...}},
//	             "https://jobs.example.com/job/2": {"read_at": "...", "job": {...}, "posting_id": "https://jobs.example.com/job/2#posting", "misses": 1},
//	             "https://jobs.example.com/job/2/fr": {"read_at": "...", "job": {...}, "posting_id": "https://jobs.example.com/job/2#posting"},   ← a later version of /job/2
//	             "https://jobs.example.com/job/3": {"read_at": "..."},     ← no job here
//	             "https://jobs.example.com/job/4": {"read_at": "0001-01-01T00:00:00Z", "failures": 2}}}   ← never read yet
//
// A file that is missing or cannot be read counts as an empty cache: the
// board then fails until its pages are read again. It never gives a part
// of the board. Such a cache is also "unknown": it cannot tell whether the
// poller stored jobs of the board, so an empty list is not believed at once.
//
// /job/2/fr is a later version of /job/2 (another language): it lies under
// /job/2 and has the same posting_id, so it is not returned as a job
// (laterVersions).

// jsonLDCacheVersion changes when the file layout changes; an old file
// then counts as an empty cache. 2: misses and empty_since.
const jsonLDCacheVersion = 2

// jsonLDMissesBeforeNoJob is how many "no job here" answers in a row (one
// per fetch) turn an entry that holds a job into "no job here". One bad
// answer (a maintenance page, a 404 while the site deploys) must not
// delist a job.
const jsonLDMissesBeforeNoJob = 3

// jsonLDFailuresBeforeNoJob is how many failed reads in a row (one per
// fetch) turn a page that was never read into "no job here". A page that
// always fails (a JobPosting without a title) must not block the board
// forever; the page is tried again at its next refresh.
const jsonLDFailuresBeforeNoJob = 3

// jsonLDCacheEntry is what one job page gave.
type jsonLDCacheEntry struct {
	ReadAt    time.Time `json:"read_at"`              // when Job was read; a miss keeps it, so the page stays old; zero = never read
	Job       *Job      `json:"job,omitempty"`        // nil = "no job here" (no JobPosting, 404 or 410)
	PostingID string    `json:"posting_id,omitempty"` // the "@id" of the page's JobPosting (jsonLDJobPosting.postingID); "" = it has none
	Misses    int       `json:"misses,omitempty"`     // "no job here" answers in a row while Job is set
	Failures  int       `json:"failures,omitempty"`   // failed reads in a row of a page never read (zero ReadAt)
}

// isTrusted reports whether the entry could have been written by this
// client: a read time (or, for a page never read, a failure count), and a
// job with a title.
func (entry jsonLDCacheEntry) isTrusted() bool {
	switch {
	case entry.ReadAt.IsZero():
		return entry.Job == nil && entry.Failures > 0
	case entry.Job != nil:
		return strings.TrimSpace(entry.Job.Title) != ""
	default:
		return true
	}
}

// wasRead reports whether the page gave an answer: a job or "no job here".
// An entry that only counts failures was never read.
func (entry jsonLDCacheEntry) wasRead() bool {
	return !entry.ReadAt.IsZero()
}

// isOld reports whether the entry is due to be read again: read longer
// than refreshAfter ago, or read "after now" (the clock went back, and the
// entry must not wait for it).
func (entry jsonLDCacheEntry) isOld(now time.Time, refreshAfter time.Duration) bool {
	return now.Sub(entry.ReadAt) > refreshAfter || entry.ReadAt.After(now)
}

// jsonLDCacheFile is the layout of one board's cache file.
type jsonLDCacheFile struct {
	Version    int                         `json:"version"`
	Slug       string                      `json:"slug"`                 // the board; guards against a file of another board
	EmptySince time.Time                   `json:"empty_since,omitzero"` // when the list was first seen empty; zero = it is not
	Entries    map[string]jsonLDCacheEntry `json:"entries"`
}

// jsonLDCache is one board's cache in memory, keyed by job page URL.
type jsonLDCache struct {
	entries    map[string]jsonLDCacheEntry
	emptySince time.Time // see jsonLDCacheFile
	changed    bool      // something to save: the file is written only then
	isKnown    bool      // read from a valid file of this board; false = new board, or a lost or broken file
}

// cacheFilePath is the board's file: the host for people who look at the
// folder, and a hash of the whole slug (filter included) to keep it unique.
func (j *JSONLD) cacheFilePath(slug string) string {
	host := "board"
	if board, err := parseJSONLDSlug(slug); err == nil {
		host = strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
				return r
			}
			return '_'
		}, strings.ToLower(board.listURL.Host))
	}
	sum := sha256.Sum256([]byte(slug))
	return filepath.Join(j.cacheDir, host+"-"+hex.EncodeToString(sum[:8])+".json")
}

// loadCache reads the board's cache file. A missing or broken file gives
// an empty cache that is not known (isKnown false); a broken one is logged.
func (j *JSONLD) loadCache(slug string) *jsonLDCache {
	cache := &jsonLDCache{entries: make(map[string]jsonLDCacheEntry)}
	path := j.cacheFilePath(slug)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cache
	}
	if err != nil {
		log.Printf("jsonld %s: page cache %s unreadable, starting empty: %v", slug, path, err)
		return cache
	}

	var file jsonLDCacheFile
	if err := json.Unmarshal(data, &file); err != nil {
		log.Printf("jsonld %s: page cache %s broken, starting empty: %v", slug, path, err)
		return cache
	}
	if file.Version != jsonLDCacheVersion || file.Slug != slug {
		log.Printf("jsonld %s: page cache %s is of another version or board, starting empty", slug, path)
		return cache
	}
	cache.isKnown = true
	cache.emptySince = file.EmptySince
	for pageURL, entry := range file.Entries {
		// An entry this client did not write counts as missing: the page
		// is read again.
		if !entry.isTrusted() {
			continue
		}
		if entry.Job == nil || entry.Misses < 0 {
			entry.Misses = 0
		}
		if entry.wasRead() {
			entry.Failures = 0 // counted only for a page never read
		}
		cache.entries[pageURL] = entry
	}
	return cache
}

// saveCache writes the board's cache file atomically: a temp file in the
// same folder, synced to disk, then a rename. A crash (or a power cut)
// leaves the old file or the new one, never half a file.
func (j *JSONLD) saveCache(slug string, cache *jsonLDCache) error {
	if err := os.MkdirAll(j.cacheDir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(jsonLDCacheFile{
		Version:    jsonLDCacheVersion,
		Slug:       slug,
		EmptySince: cache.emptySince,
		Entries:    cache.entries,
	})
	if err != nil {
		return err
	}

	path := j.cacheFilePath(slug)
	tempPattern := filepath.Base(path) + ".tmp-*"
	removeStaleTempFiles(filepath.Join(j.cacheDir, tempPattern))

	tempFile, err := os.CreateTemp(j.cacheDir, tempPattern)
	if err != nil {
		return err
	}
	tempPath := tempFile.Name()
	if _, err := tempFile.Write(data); err != nil {
		tempFile.Close()
		os.Remove(tempPath)
		return err
	}
	// Without Sync, a power cut after the rename can leave an empty file:
	// the rename may reach the disk before the data does.
	if err := tempFile.Sync(); err != nil {
		tempFile.Close()
		os.Remove(tempPath)
		return err
	}
	if err := tempFile.Close(); err != nil {
		os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		os.Remove(tempPath)
		return fmt.Errorf("rename %s: %w", tempPath, err)
	}
	cache.changed = false
	return nil
}

// removeStaleTempFiles removes temp files that a crashed save left behind.
// Best effort: a file that cannot be removed only takes space.
func removeStaleTempFiles(pattern string) {
	stale, _ := filepath.Glob(pattern) // the only error is a bad pattern
	for _, path := range stale {
		_ = os.Remove(path)
	}
}

// hasJobEntry reports whether any entry holds a job.
func (cache *jsonLDCache) hasJobEntry() bool {
	for _, entry := range cache.entries {
		if entry.Job != nil {
			return true
		}
	}
	return false
}

// isKnownEmpty reports whether the cache shows a board that was empty
// already: read from a valid file, no job entry, and no empty list waiting
// to be believed. Only then can an empty list delist nothing.
func (cache *jsonLDCache) isKnownEmpty() bool {
	return cache.isKnown && !cache.hasJobEntry() && cache.emptySince.IsZero()
}

// removeAll removes every entry: the board's list is believed empty.
func (cache *jsonLDCache) removeAll() {
	if len(cache.entries) > 0 {
		clear(cache.entries)
		cache.changed = true
	}
}

// setEmptySince records when the list was first seen empty; the zero
// time clears it.
func (cache *jsonLDCache) setEmptySince(since time.Time) {
	if !cache.emptySince.Equal(since) {
		cache.emptySince = since
		cache.changed = true
	}
}

// keepOnly removes the entries of URLs that left the list once they are
// old: a list that is short for one poll must not cost all those pages
// again when it comes back. Kept entries are not returned (jobs takes the
// listed URLs only). An entry that only counts failures goes at once.
func (cache *jsonLDCache) keepOnly(jobURLs []string, now time.Time, refreshAfter time.Duration) {
	listed := make(map[string]bool, len(jobURLs))
	for _, jobURL := range jobURLs {
		listed[jobURL] = true
	}
	for pageURL, entry := range cache.entries {
		isFreshAnswer := entry.wasRead() && !entry.isOld(now, refreshAfter)
		if listed[pageURL] || isFreshAnswer {
			continue
		}
		delete(cache.entries, pageURL)
		cache.changed = true
	}
}

// setJob stores the job a page gave, and the posting ID of its block ("" =
// none); it ends any run of misses.
func (cache *jsonLDCache) setJob(pageURL string, readAt time.Time, job Job, postingID string) {
	cache.entries[pageURL] = jsonLDCacheEntry{ReadAt: readAt, Job: &job, PostingID: postingID}
	cache.changed = true
}

// setNoJob records a "no job here" answer. An entry that holds a job keeps
// it (and its old read time, so the page is read again on the next fetch)
// until the jsonLDMissesBeforeNoJob-th answer in a row.
func (cache *jsonLDCache) setNoJob(pageURL string, readAt time.Time) {
	entry, ok := cache.entries[pageURL]
	if ok && entry.Job != nil && entry.Misses+1 < jsonLDMissesBeforeNoJob {
		entry.Misses++
		cache.entries[pageURL] = entry
	} else {
		cache.entries[pageURL] = jsonLDCacheEntry{ReadAt: readAt}
	}
	cache.changed = true
}

// addFailedRead counts a failed read of a page never read (no entry, or
// one that only counts failures) and returns its failures in a row. A page
// read before keeps its entry and gives 0: its last answer still holds.
func (cache *jsonLDCache) addFailedRead(pageURL string) (failures int) {
	entry := cache.entries[pageURL]
	if entry.wasRead() {
		return 0
	}
	entry.Failures++
	cache.entries[pageURL] = entry
	cache.changed = true
	return entry.Failures
}

// pagesToRead returns the URLs to request, in this order:
//
//  1. never tried     no entry                                       list order
//  2. failed before   an entry that only counts failures             fewest failures first, then list order
//  3. old             read longer than refreshAfter ago (isOld)      oldest first
func (cache *jsonLDCache) pagesToRead(jobURLs []string, now time.Time, refreshAfter time.Duration) []string {
	var neverTried, failedBefore, old []string
	for _, jobURL := range jobURLs {
		entry, ok := cache.entries[jobURL]
		switch {
		case !ok:
			neverTried = append(neverTried, jobURL)
		case !entry.wasRead():
			failedBefore = append(failedBefore, jobURL)
		case entry.isOld(now, refreshAfter):
			old = append(old, jobURL)
		}
	}
	// Stable: equal entries keep their list order.
	slices.SortStableFunc(failedBefore, func(a, b string) int {
		return cmp.Compare(cache.entries[a].Failures, cache.entries[b].Failures)
	})
	slices.SortStableFunc(old, func(a, b string) int {
		return cache.entries[a].ReadAt.Compare(cache.entries[b].ReadAt)
	})
	return slices.Concat(neverTried, failedBefore, old)
}

// countEntries is how many of the listed URLs have an entry that was read.
// An entry that only counts failures does not count: the page gave nothing.
func (cache *jsonLDCache) countEntries(jobURLs []string) int {
	count := 0
	for _, jobURL := range jobURLs {
		if cache.entries[jobURL].wasRead() {
			count++
		}
	}
	return count
}

// countFreshJobs is how many of the listed URLs have an entry that holds a
// job and is not old (isOld): the page gave its job within refreshAfter.
func (cache *jsonLDCache) countFreshJobs(jobURLs []string, now time.Time, refreshAfter time.Duration) int {
	count := 0
	for _, jobURL := range jobURLs {
		entry := cache.entries[jobURL]
		if entry.Job != nil && !entry.isOld(now, refreshAfter) {
			count++
		}
	}
	return count
}

// jobs returns the job of every listed URL that has one, in list order,
// without the later versions of a job that another listed page (its base)
// shows already (laterVersions).
//
// SourceJobID and URL are set here and only here, to the URL from the
// list: it is the cache key, it is what the next list names again, and
// the block's own "url" names another path on one site.
func (cache *jsonLDCache) jobs(jobURLs []string) []Job {
	isLaterVersion := cache.laterVersions(jobURLs)
	jobs := make([]Job, 0, len(jobURLs)) // non-nil even when empty
	for _, jobURL := range jobURLs {
		entry := cache.entries[jobURL]
		if entry.Job == nil || isLaterVersion[jobURL] {
			continue
		}
		job := *entry.Job
		job.SourceJobID = jobURL
		job.URL = jobURL
		jobs = append(jobs, job)
	}
	return jobs
}

// laterVersions returns the listed URLs whose page is a later version of
// another listed page, its base. One site lists each job once per
// language, under the job's own URL:
//
//	/job/2      posting_id ".../job/2#posting"   ← the base: kept, wherever it stands in the list
//	/job/2/fr   posting_id ".../job/2#posting"   ← a later version: under /job/2, the same posting ID
//
// A page is a later version only when all of this holds:
//
//  1. it and its base are listed, and both hold a job
//  2. both have the same posting ID, and it is not ""
//  3. its URL lies under the base's URL (hasListedBase)
//
// The posting ID alone is not enough: one site's template may put the same
// "@id" on every job page, and /jobs/a and /jobs/b are two jobs. When the
// base leaves the list (or holds no job any more), its versions are jobs
// again.
func (cache *jsonLDCache) laterVersions(jobURLs []string) map[string]bool {
	postingIDOf := make(map[string]string) // listed URL whose page holds a job with a posting ID → that ID
	for _, jobURL := range jobURLs {
		entry := cache.entries[jobURL]
		if entry.Job != nil && entry.PostingID != "" {
			postingIDOf[jobURL] = entry.PostingID
		}
	}

	isLaterVersion := make(map[string]bool)
	for pageURL := range postingIDOf {
		if hasListedBase(pageURL, postingIDOf) {
			isLaterVersion[pageURL] = true
		}
	}
	return isLaterVersion
}

// hasListedBase reports whether pageURL lies under another URL of
// postingIDOf that has the same posting ID: its base. A URL lies under a
// base when it starts with the base (without a "/" at its end) + "/". So
// the base can only be one of pageURL's parent paths:
//
//	https://jobs.example.com/job/2/fr  →  https://jobs.example.com/job/2
//	                                      https://jobs.example.com/job     (each also with "/" at its end)
//
// "/job/20" is not under "/job/2". The home page (scheme://host) is never
// a base: every page of the site lies under it.
func hasListedBase(pageURL string, postingIDOf map[string]string) bool {
	schemeEnd := strings.Index(pageURL, "://")
	if schemeEnd < 0 {
		return false
	}
	hostStart := schemeEnd + len("://")
	postingID := postingIDOf[pageURL]

	parentURL := pageURL
	for {
		lastSlash := strings.LastIndex(parentURL, "/")
		if lastSlash < hostStart {
			return false // pageURL has no path
		}
		parentURL = parentURL[:lastSlash]
		if !strings.Contains(parentURL[hostStart:], "/") {
			return false // parentURL is scheme://host, the home page: never a base
		}
		for _, baseURL := range []string{parentURL, parentURL + "/"} {
			if baseURL != pageURL && postingIDOf[baseURL] == postingID {
				return true
			}
		}
	}
}
