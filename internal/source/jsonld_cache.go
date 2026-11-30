package source

import (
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
//	             "https://jobs.example.com/job/2": {"read_at": "...", "job": {...}, "misses": 1},
//	             "https://jobs.example.com/job/3": {"read_at": "..."}}}   ← no job here
//
// A file that is missing or cannot be read counts as an empty cache: the
// board then fails until its pages are read again. It never gives a part
// of the board.

// jsonLDCacheVersion changes when the file layout changes; an old file
// then counts as an empty cache. 2: misses and empty_since.
const jsonLDCacheVersion = 2

// jsonLDMissesBeforeNoJob is how many "no job here" answers in a row (one
// per fetch) turn an entry that holds a job into "no job here". One bad
// answer (a maintenance page, a 404 while the site deploys) must not
// delist a job.
const jsonLDMissesBeforeNoJob = 3

// jsonLDCacheEntry is what one job page gave.
type jsonLDCacheEntry struct {
	ReadAt time.Time `json:"read_at"`          // when Job was read; a miss keeps it, so the page stays old
	Job    *Job      `json:"job,omitempty"`    // nil = "no job here" (no JobPosting, 404 or 410)
	Misses int       `json:"misses,omitempty"` // "no job here" answers in a row while Job is set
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
// an empty cache; a broken one is logged.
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
	cache.emptySince = file.EmptySince
	for pageURL, entry := range file.Entries {
		// An entry without a read time, or a job without a title, was not
		// written by this client: read the page again.
		if entry.ReadAt.IsZero() || (entry.Job != nil && strings.TrimSpace(entry.Job.Title) == "") {
			continue
		}
		if entry.Job == nil || entry.Misses < 0 {
			entry.Misses = 0
		}
		cache.entries[pageURL] = entry
	}
	return cache
}

// saveCache writes the board's cache file atomically: a temp file in the
// same folder, then a rename. A crash leaves the old file or the new one,
// never half a file.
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

// keepOnly removes the entries of URLs that left the list.
func (cache *jsonLDCache) keepOnly(jobURLs []string) {
	listed := make(map[string]bool, len(jobURLs))
	for _, jobURL := range jobURLs {
		listed[jobURL] = true
	}
	for pageURL := range cache.entries {
		if !listed[pageURL] {
			delete(cache.entries, pageURL)
			cache.changed = true
		}
	}
}

// setJob stores the job a page gave; it ends any run of misses.
func (cache *jsonLDCache) setJob(pageURL string, readAt time.Time, job Job) {
	cache.entries[pageURL] = jsonLDCacheEntry{ReadAt: readAt, Job: &job}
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

// pagesToRead returns the URLs to request, in order: first those with no
// entry (list order), then the old ones (oldest first). An entry is old
// when it is older than refreshAfter, or read "after now": the clock went
// back, and the entry must not wait for it.
func (cache *jsonLDCache) pagesToRead(jobURLs []string, now time.Time, refreshAfter time.Duration) []string {
	var missing, old []string
	for _, jobURL := range jobURLs {
		entry, ok := cache.entries[jobURL]
		switch {
		case !ok:
			missing = append(missing, jobURL)
		case now.Sub(entry.ReadAt) > refreshAfter, entry.ReadAt.After(now):
			old = append(old, jobURL)
		}
	}
	// Stable: entries read at the same time keep their list order.
	slices.SortStableFunc(old, func(a, b string) int {
		return cache.entries[a].ReadAt.Compare(cache.entries[b].ReadAt)
	})
	return append(missing, old...)
}

// countEntries is how many of the listed URLs have an entry.
func (cache *jsonLDCache) countEntries(jobURLs []string) int {
	count := 0
	for _, jobURL := range jobURLs {
		if _, ok := cache.entries[jobURL]; ok {
			count++
		}
	}
	return count
}

// jobs returns the job of every listed URL that has one, in list order.
//
// SourceJobID and URL are set here and only here, to the URL from the
// list: it is the cache key, it is what the next list names again, and
// the block's own "url" names another path on one site.
func (cache *jsonLDCache) jobs(jobURLs []string) []Job {
	jobs := make([]Job, 0, len(jobURLs)) // non-nil even when empty
	for _, jobURL := range jobURLs {
		entry := cache.entries[jobURL]
		if entry.Job == nil {
			continue
		}
		job := *entry.Job
		job.SourceJobID = jobURL
		job.URL = jobURL
		jobs = append(jobs, job)
	}
	return jobs
}
