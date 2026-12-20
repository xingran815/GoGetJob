package match

// The vet of a job board that is not in the company list yet (issue #99): read
// the board once and count its passes, the jobs that fit the owner. It asks
// the pre-filter the poll asks, so a job the poll would drop is no pass.
//
// A pass by title is judged only by what the list shows: on Workday the real
// place ("2 Locations") and the employment type come with the JD, which such a
// job does not need.
//
// The diagram of the rules is in docs/design.md, "The vet"; their tests are in
// vet_test.go. JD = job description, the long text of a posting.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gogetjob/internal/source"
	"gogetjob/internal/store"
	"gogetjob/internal/util"
)

// The limits of a vet when the config file does not set them (the block
// `discover`, explained in config.yaml).
const (
	DefaultVetStrongPasses    = 5
	DefaultVetWeakNeeded      = 3
	DefaultVetMaxJDsPerBoard  = 200
	DefaultVetMaxFailedInARow = 5
	DefaultVetRevetAfter      = 90 * 24 * time.Hour
	DefaultVetRetryAfter      = 24 * time.Hour
)

// VetWords are the word lists of a vet, read from the private
// profile/discover.yaml. Words and phrases match whole words, ignoring case,
// as in the pre-filter.
type VetWords struct {
	Title  []string `yaml:"title"`  // one of them in a title is a pass
	Strong []string `yaml:"strong"` // rare words: one of them in a JD is a pass
	Weak   []string `yaml:"weak"`   // common words: a pass needs VetConfig.WeakNeeded different ones in a JD
}

// IsEmpty reports whether no list has an entry that can match: every job of
// every board would be no pass.
func (words VetWords) IsEmpty() bool {
	canMatch := func(phrase string) bool { return len(splitWords(phrase)) > 0 }
	return !slices.ContainsFunc(slices.Concat(words.Title, words.Strong, words.Weak), canMatch)
}

// isPassByTitle reports whether the title alone makes a job a pass.
func (words VetWords) isPassByTitle(title string) bool {
	return hasAnyPhrase(splitWords(title), words.Title)
}

// maxJudgedJDRunes is how many characters of a JD are read, far more than a
// real one has. A board sends what it likes, and each word costs memory.
const maxJudgedJDRunes = 100_000

// isPassByJD reports whether the JD makes a job a pass.
func (words VetWords) isPassByJD(jd string, weakNeeded int) bool {
	jdWords := splitWords(util.Truncate(jd, maxJudgedJDRunes))
	return hasAnyPhrase(jdWords, words.Strong) || countDifferentPhrases(jdWords, words.Weak) >= weakNeeded
}

// hasAnyPhrase reports whether one of phrases is in words (see hasPhrase).
func hasAnyPhrase(words, phrases []string) bool {
	return slices.ContainsFunc(phrases, func(phrase string) bool { return hasPhrase(words, phrase) })
}

// countDifferentPhrases counts the phrases that are in words. "Flux-Pipeline"
// and "flux pipeline" are the same phrase, so they count once.
func countDifferentPhrases(words, phrases []string) int {
	found := map[string]bool{}
	for _, phrase := range phrases {
		if hasPhrase(words, phrase) {
			found[strings.Join(splitWords(phrase), " ")] = true
		}
	}
	return len(found)
}

// VetConfig is what a vet needs. Every number and duration must be > 0, but
// MaxJDsPerBoard may be 0.
type VetConfig struct {
	Sources         map[string]source.Source // keyed by candidates.ats, e.g. "greenhouse"
	Prefilter       PrefilterConfig          // the word lists of the poll
	Words           VetWords
	WeakNeeded      int            // different words of Words.Weak that make a JD a pass
	MaxJDsPerBoard  int            // most JD requests for one board, failed ones too; 0 = none: titles only
	MaxFailedInARow int            // this many failed JD requests in a row end the vet
	Rules           store.VetRules // turn the result into a status; StrongPasses also ends the reading of JDs
	FetchTimeout    time.Duration  // deadline of the list (a source.SlowSource names its own)
	RequestTimeout  time.Duration  // deadline of one JD request
}

// VetCandidate reads the board of candidate once, counts its passes and saves
// the result, which decides the status it returns (store.SaveVetResult). now
// is the run's clock, as in the stages. A board that fails is a result too.
// An error means that nothing was saved: no client for the ATS, a cancelled
// ctx, a database error, or the status changed and no longer allows a vet
// (store.ErrCandidateRefused).
//
// A pacer in ctx (source.WithRequestPacer) spaces the requests. Its pauses are
// outside the deadlines.
func VetCandidate(ctx context.Context, db *sql.DB, candidate store.Candidate, cfg VetConfig, now time.Time) (store.VetResult, store.CandidateStatus, error) {
	client, ok := cfg.Sources[candidate.ATS]
	if !ok {
		return store.VetResult{}, "", fmt.Errorf("vet candidate %d: no client for ats %q", candidate.ID, candidate.ATS)
	}
	result := vetBoard(ctx, client, candidate.Slug, cfg)
	// A cancelled run is not the board's fault.
	if err := ctx.Err(); err != nil {
		return store.VetResult{}, "", fmt.Errorf("vet candidate %d: stopped: %w", candidate.ID, err)
	}
	status, err := store.SaveVetResult(ctx, db, candidate.ID, result, cfg.Rules, now)
	if err != nil {
		return store.VetResult{}, "", err // names the candidate already
	}
	return result, status, nil
}

// vetBoard reads the list of the board named slug and judges its jobs. Only
// when the list has no JDs (source.DetailFetcher) does it ask for some.
func vetBoard(ctx context.Context, client source.Source, slug string, cfg VetConfig) store.VetResult {
	jobs, err := fetchBoard(ctx, client, slug, cfg.FetchTimeout)
	// After the first page a 404 is only about a later request: the board exists.
	if errors.Is(err, source.ErrNotFound) && !errors.Is(err, source.ErrAfterFirstPage) {
		return store.VetResult{IsFinished: true, Error: source.ErrNotFound.Error()}
	}
	var result store.VetResult
	if err != nil {
		setVetError(&result, err)
		return result
	}

	result.JobsSeen = len(jobs)
	jdFetcher, isListWithoutJDs := client.(source.DetailFetcher)
	var jobsToRead []source.Job
	for _, job := range jobs {
		switch {
		case isDroppedByPrefilter(job, cfg.Prefilter):
			continue
		case cfg.Words.isPassByTitle(job.Title):
			addPass(&result, job)
		case isListWithoutJDs:
			jobsToRead = append(jobsToRead, job)
		case cfg.Words.isPassByJD(job.Description, cfg.WeakNeeded):
			addPass(&result, job)
		}
	}
	if len(jobsToRead) == 0 {
		result.IsFinished = true
		return result
	}
	readJDs(ctx, jdFetcher, slug, weakTitlesFirst(jobsToRead, cfg.Words.Weak), cfg, &result)
	return result
}

// fetchBoard returns the jobs of the board, within the deadline the poll
// would give it. The pauses do not count: a discovery run makes long ones, and
// it can wait for a whole poll between two list pages.
func fetchBoard(ctx context.Context, client source.Source, slug string, timeout time.Duration) ([]source.Job, error) {
	if slowSource, ok := client.(source.SlowSource); ok {
		timeout = slowSource.FetchTimeout()
	}
	ctx, cancel := source.WithAnswerTimeout(ctx, timeout)
	defer cancel()
	jobs, err := client.Fetch(ctx, slug)
	if err != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return nil, fmt.Errorf("the board took longer than %s to answer: %w", timeout, err)
	}
	return jobs, err
}

// isDroppedByPrefilter reports whether the poll's pre-filter drops the job.
func isDroppedByPrefilter(job source.Job, lists PrefilterConfig) bool {
	result, _ := decide(PrefilterJob{Title: job.Title, Departments: job.Departments,
		Location: job.Location, EmploymentType: job.EmploymentType}, lists)
	return result == decisionDrop
}

// maxExampleRunes is how many characters of a title, and of a place, an
// example keeps.
const maxExampleRunes = 300

// addPass counts the job as a pass of the board.
func addPass(result *store.VetResult, job source.Job) {
	result.Passes++
	result.Examples = append(result.Examples, store.VetExample{
		Title:    util.OneLine(job.Title, maxExampleRunes),
		Location: util.OneLine(job.Location, maxExampleRunes),
	})
}

// weakTitlesFirst returns the jobs in the order their JDs are read: first
// those with a weak word in the title, then the rest, each part in the
// board's order.
func weakTitlesFirst(jobs []source.Job, weakWords []string) []source.Job {
	var withWeakWord, rest []source.Job
	for _, job := range jobs {
		if hasAnyPhrase(splitWords(job.Title), weakWords) {
			withWeakWord = append(withWeakWord, job)
		} else {
			rest = append(rest, job)
		}
	}
	return append(withWeakWord, rest...)
}

// readJDs asks for the JDs of jobs one by one and adds what it finds to
// result. It ends the vet at
//
//	a 429                                    not finished
//	MaxFailedInARow failed requests in a row not finished
//
// and stops reading at StrongPasses passes, at MaxJDsPerBoard requests, or
// after the last job. Then the vet is finished, with the passes so far, but
// not when every request failed: "0 passes" would be a guess.
func readJDs(ctx context.Context, jdFetcher source.DetailFetcher, slug string, jobs []source.Job, cfg VetConfig, result *store.VetResult) {
	failedRequests, failedInARow := 0, 0
	var lastFailure error
	for sentRequests, job := range jobs {
		if result.Passes >= cfg.Rules.StrongPasses || ctx.Err() != nil {
			break
		}
		if sentRequests >= cfg.MaxJDsPerBoard {
			result.IsStoppedAtJDLimit = true
			break
		}
		source.PauseBeforeDeadline(ctx)
		detail, err := fetchOneDetail(ctx, jdFetcher, keptJob{Slug: slug, SourceJobID: job.SourceJobID, URL: job.URL}, cfg.RequestTimeout)
		if errors.Is(err, source.ErrRateLimited) {
			setVetError(result, err)
			return
		}
		if err != nil {
			lastFailure = err
			failedRequests++
			failedInARow++
			if failedInARow >= cfg.MaxFailedInARow {
				setVetError(result, fmt.Errorf("%d job descriptions in a row could not be read, the last one: %w", failedInARow, err))
				return
			}
			continue
		}
		failedInARow = 0
		result.JDsRead++

		// The request may bring the real place and type, as in decideAfterDetail.
		job.Location = cmp.Or(strings.TrimSpace(detail.Location), job.Location)
		job.EmploymentType = cmp.Or(strings.TrimSpace(detail.EmploymentType), job.EmploymentType)
		if !isDroppedByPrefilter(job, cfg.Prefilter) && cfg.Words.isPassByJD(detail.Description, cfg.WeakNeeded) {
			addPass(result, job)
		}
	}
	if failedRequests > 0 {
		setVetError(result, fmt.Errorf("%d of %d job descriptions could not be read, the last one: %w",
			failedRequests, failedRequests+result.JDsRead, lastFailure))
	}
	result.IsFinished = failedRequests == 0 || result.JDsRead > 0
}

// maxVetErrorRunes is how many characters of an error candidates.vet_error
// keeps, as many as companies.last_error.
const maxVetErrorRunes = 500

// setVetError notes in result what went wrong. It does not decide whether the
// vet is finished.
func setVetError(result *store.VetResult, err error) {
	result.Error = util.OneLine(err.Error(), maxVetErrorRunes)
	result.IsRateLimited = errors.Is(err, source.ErrRateLimited)
}
