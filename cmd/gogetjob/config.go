package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"go.yaml.in/yaml/v3"

	"gogetjob/internal/discover"
	"gogetjob/internal/match"
	"gogetjob/internal/poller"
	"gogetjob/internal/source"
	"gogetjob/internal/telegram"
)

// defaultWorkdayPython is the Python that sends the Workday requests when
// the config names none: the venv in the folder the poll runs in
// (docs/deploy.md). A relative path, so it follows the working directory.
const defaultWorkdayPython = "venv/bin/python"

// defaultJSONLDCacheDir is where the JSON-LD client keeps its page cache
// when the config file names no folder. Git-ignored, like all of data/.
const defaultJSONLDCacheDir = "data/jsonld-cache"

// defaultServeAddr is where `serve` listens when the config names no
// address: only programs on the same machine reach it.
const defaultServeAddr = "127.0.0.1:8080"

// defaultVetWordsPath is where the word lists of a vet are when the config
// names no file. Git-ignored, like all of profile/.
const defaultVetWordsPath = "profile/discover.yaml"

// defaultPollLockPath is the file poll.sh locks while a poll runs
// (docs/deploy.md). A relative path, so it follows the working directory.
const defaultPollLockPath = "data/poll.lock"

// fileConfig is the layout of the YAML config file, e.g.
//
//	poll:
//	  workers_per_ats: 2
//	  request_delay: 1s
//	  fetch_timeout: 8s
//	  max_body_mb: 20
//	detail:
//	  max_per_run: 500
//	  host_failures_in_a_row: 5
//	  time_budget: 10m
//	  request_timeout: 8s
//	  request_delay: 250ms
//	  same_company_delay: 2s
//	score:
//	  model: claude-sonnet-5-5
//	  effort: low
//	  max_per_run: 25
//	  max_per_day: 150
//	  request_timeout: 120s
//	  workers: 2
//	  keep_calls_days: 30
//	  weights:
//	    tech_fit: 0.40
//	    role_fit: 0.25
//	    seniority_fit: 0.20
//	    location_fit: 0.15
//	notify:
//	  min_overall: 6.0
//	  top_overall: 8.0
//	  max_per_run: 10
//	  base_url: http://gogetjob.example.test:8080
//	serve:
//	  addr: 127.0.0.1:8080
//	discover:
//	  words: profile/discover.yaml
//	  strong_passes: 5
//	  weak_needed: 3
//	  max_jds_per_board: 200
//	  max_failed_in_a_row: 5
//	  revet_after: 2160h
//	  retry_after: 24h
//	  request_delay: 5s
//	  request_jitter: 2s
//	  max_boards_per_run: 500
//	  poll_lock: data/poll.lock
//	  poll_wait: 30s
//	  max_adds_per_day: 15
//	  max_backlog: 500
//	  max_asks_per_run: 10
//	  resolve_max_requests: 5
//	jsonld:
//	  cache_dir: data/jsonld-cache
//	  refresh_after: 24h
//	  pages_per_poll: 200
//	  page_delay: 1s
//	workday:
//	  python: /home/me/venv/bin/python
//
// Every key is optional.
type fileConfig struct {
	Poll struct {
		Workers       yaml.Node `yaml:"workers"`         // replaced by workers_per_ats; a Node, so even "workers:" with no value is seen
		WorkersPerATS int       `yaml:"workers_per_ats"` // 0 = the default (2)
		RequestDelay  string    `yaml:"request_delay"`   // a Go duration: "1s"; "0s" = no pause
		FetchTimeout  string    `yaml:"fetch_timeout"`   // a Go duration: "8s", "1m30s"
		MaxBodyMB     int64     `yaml:"max_body_mb"`     // 1 MB = 1<<20 bytes
	} `yaml:"poll"`
	Detail struct {
		MaxPerRun          *int   `yaml:"max_per_run"`            // a pointer: nil = key not set, 0 = no requests
		HostFailuresInARow *int   `yaml:"host_failures_in_a_row"` // a pointer: nil = key not set; 0 or less is an error
		TimeBudget         string `yaml:"time_budget"`            // a Go duration: "10m"; 0s or less is an error
		RequestTimeout     string `yaml:"request_timeout"`        // a Go duration: "8s"
		RequestDelay       string `yaml:"request_delay"`          // a Go duration: "250ms"; "0s" = no pause
		SameCompanyDelay   string `yaml:"same_company_delay"`     // a Go duration: "2s"; "0s" = request_delay only
	} `yaml:"detail"`
	Score struct {
		Model          string              `yaml:"model"`           // e.g. "claude-sonnet-5-5"; "" = the scorer's default
		Effort         string              `yaml:"effort"`          // low, medium, high, xhigh or max; "" = the scorer's default
		MaxPerRun      *int                `yaml:"max_per_run"`     // a pointer: nil = key not set, 0 = no calls
		MaxPerDay      *int                `yaml:"max_per_day"`     // a pointer: nil = key not set, 0 = no calls
		RequestTimeout string              `yaml:"request_timeout"` // a Go duration: "120s"
		Workers        int                 `yaml:"workers"`         // 0 = the default (2)
		KeepCallsDays  *int                `yaml:"keep_calls_days"` // a pointer: nil = key not set, 0 = keep forever
		Weights        *match.ScoreWeights `yaml:"weights"`         // nil = the default weights
	} `yaml:"score"`
	Notify struct {
		MinOverall *float64 `yaml:"min_overall"` // a pointer: nil = key not set, 0 = every scored job
		TopOverall *float64 `yaml:"top_overall"` // a pointer: nil = key not set, 0 = every alert is a top fit
		MaxPerRun  *int     `yaml:"max_per_run"` // a pointer: nil = key not set, 0 = no sends
		BaseURL    string   `yaml:"base_url"`    // the web UI as the phone reaches it, e.g. "http://gogetjob.example.test:8080"; "" = no job page link
	} `yaml:"notify"`
	Serve struct {
		Addr string `yaml:"addr"` // host:port, e.g. "127.0.0.1:8080"; "" = the default
	} `yaml:"serve"`
	Discover struct {
		Words           string `yaml:"words"`               // path of the word lists; "" = the default
		StrongPasses    *int   `yaml:"strong_passes"`       // a pointer, as the next three: nil = key not set; 0 or less is an error
		WeakNeeded      *int   `yaml:"weak_needed"`         // 0 or less is an error
		MaxJDsPerBoard  *int   `yaml:"max_jds_per_board"`   // 0 = titles only
		MaxFailedInARow *int   `yaml:"max_failed_in_a_row"` // 0 or less is an error
		RevetAfter      string `yaml:"revet_after"`         // a Go duration: "2160h"; 0s or less is an error
		RetryAfter      string `yaml:"retry_after"`         // a Go duration: "24h"; 0s or less is an error

		RequestDelay    string  `yaml:"request_delay"`      // a Go duration: "5s"; "0s" = no pause
		RequestJitter   string  `yaml:"request_jitter"`     // a Go duration: "2s"; "0s" = no random part
		MaxBoardsPerRun *int    `yaml:"max_boards_per_run"` // a pointer: nil = key not set, 0 = no boards
		PollLock        *string `yaml:"poll_lock"`          // a pointer: nil = key not set (default), "" = do not look
		PollWait        string  `yaml:"poll_wait"`          // a Go duration: "30s"; 0s or less is an error
		MaxAddsPerDay   *int    `yaml:"max_adds_per_day"`   // a pointer: nil = key not set, 0 = no boards
		MaxBacklog      *int    `yaml:"max_backlog"`        // a pointer: nil = key not set, 0 = only when no job waits
		MaxAsksPerRun   *int    `yaml:"max_asks_per_run"`   // a pointer: nil = key not set, 0 = no questions

		ResolveMaxRequests *int `yaml:"resolve_max_requests"` // a pointer: nil = key not set; 0 or less is an error
	} `yaml:"discover"`
	JSONLD struct {
		CacheDir     string `yaml:"cache_dir"`
		RefreshAfter string `yaml:"refresh_after"` // a Go duration: "24h"
		PagesPerPoll int    `yaml:"pages_per_poll"`
		PageDelay    string `yaml:"page_delay"` // a Go duration: "1s"
	} `yaml:"jsonld"`
	Workday struct {
		Python *string `yaml:"python"` // a pointer: nil = key not set (default), "" = Go sends the requests
	} `yaml:"workday"`
}

// readFileConfig reads and parses the YAML config file at path.
// A missing file gives an empty fileConfig: all defaults. A file that
// exists but can't be read or parsed is an error: a typo should not be
// silently ignored.
func readFileConfig(path string) (fileConfig, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileConfig{}, nil // no file: all defaults
	}
	if err != nil {
		return fileConfig{}, fmt.Errorf("read config %s: %w", path, err)
	}
	return parseFileConfig(path, data)
}

// parseFileConfig parses data, the content of the config file at path. A
// file that is empty or has only comments means all defaults.
func parseFileConfig(path string, data []byte) (fc fileConfig, err error) {
	if err := decodeStrictYAML(data, &fc); err != nil {
		return fc, fmt.Errorf("parse config %s: %w", path, err)
	}
	return fc, nil
}

// decodeStrictYAML decodes data into target; nothing but comments leaves
// target as it is. A key that target does not have (a typo like "worker:") is
// an error, and every error names the line of the mistake.
func decodeStrictYAML(data []byte, target any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	err := decoder.Decode(target)
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	if _, isTypeError := errors.AsType[*yaml.TypeError](err); isTypeError {
		return err // valid YAML with a wrong key or value: its lines are right
	}
	// For broken YAML the parser often names a line before the mistake, or none.
	message := yamlLinePrefix.ReplaceAllString(err.Error(), "")
	first, last := findBrokenLines(data, err)
	if first < last {
		return fmt.Errorf("lines %d to %d: %s", first, last, message)
	}
	return fmt.Errorf("line %d: %s", last, message)
}

// yamlLinePrefix is how a syntax error of the YAML parser begins.
var yamlLinePrefix = regexp.MustCompile(`^yaml: (line \d+: )?`)

// maxBrokenPart is how many lines back findBrokenLines looks for the start of
// the broken part: each step parses the file again.
const maxBrokenPart = 500

// findBrokenLines returns where the YAML in data breaks. last is the line where
// the parser gives up with parseErr. first is where the broken part begins: the
// line of a bracket or a quote that is still open there, else the same line.
// In a list longer than maxBrokenPart it is 1.
func findBrokenLines(data []byte, parseErr error) (first, last int) {
	lines := bytes.SplitAfter(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
	parseTop := func(lineCount int) error {
		var node yaml.Node
		err := yaml.NewDecoder(bytes.NewReader(bytes.Join(lines[:lineCount], nil))).Decode(&node)
		if errors.Is(err, io.EOF) {
			return nil // only comments
		}
		return err
	}
	// The parser reads from the top, so every part that holds the mistake
	// gives the same error.
	last = 1 + sort.Search(len(lines)-1, func(i int) bool {
		err := parseTop(i + 1)
		return err != nil && err.Error() == parseErr.Error()
	})
	for first = last; first > max(1, last-maxBrokenPart); first-- {
		if parseTop(first-1) == nil {
			return first, last
		}
	}
	return 1, last // no start found nearby: it can be anywhere before
}

// loadPollConfig reads the poll settings from the YAML file at path, and
// the response size cap for the ATS clients (maxBodyBytes).
// A missing file or a missing key leaves that field at zero, so its
// default is used (poller.New, source.DefaultMaxBodyBytes); only
// request_delay gets its default here (poller.DefaultRequestDelay),
// because 0 means no pause. The old key poll.workers is an error.
func loadPollConfig(path string) (cfg poller.Config, maxBodyBytes int64, err error) {
	fc, err := readFileConfig(path)
	if err != nil {
		return cfg, 0, err
	}

	if !fc.Poll.Workers.IsZero() {
		return cfg, 0, fmt.Errorf("config %s: poll.workers (companies at the same time, all ATSs together) is replaced by "+
			"poll.workers_per_ats (companies of one ATS at the same time, default %d): remove the key, or set the new one",
			path, poller.DefaultWorkersPerATS)
	}
	if fc.Poll.WorkersPerATS < 0 {
		return cfg, 0, fmt.Errorf("config %s: poll.workers_per_ats: must not be negative, got %d", path, fc.Poll.WorkersPerATS)
	}
	cfg.WorkersPerATS = fc.Poll.WorkersPerATS

	cfg.RequestDelay = poller.DefaultRequestDelay
	if fc.Poll.RequestDelay != "" {
		d, err := time.ParseDuration(fc.Poll.RequestDelay)
		if err != nil {
			return cfg, 0, fmt.Errorf("config %s: poll.request_delay: %w", path, err)
		}
		if d < 0 {
			return cfg, 0, fmt.Errorf("config %s: poll.request_delay: must not be negative, got %s", path, d)
		}
		cfg.RequestDelay = d
	}

	if fc.Poll.FetchTimeout != "" {
		d, err := time.ParseDuration(fc.Poll.FetchTimeout)
		if err != nil {
			return cfg, 0, fmt.Errorf("config %s: poll.fetch_timeout: %w", path, err)
		}
		cfg.FetchTimeout = d
	}
	if fc.Poll.MaxBodyMB < 0 {
		return cfg, 0, fmt.Errorf("config %s: poll.max_body_mb: must not be negative, got %d", path, fc.Poll.MaxBodyMB)
	}
	return cfg, fc.Poll.MaxBodyMB << 20, nil
}

// loadDetailConfig reads the detail stage settings from the YAML file at
// path. A missing file or a missing key gives the default:
//
//	detail.max_per_run      match.DefaultDetailMaxPerRun
//	detail.host_failures_in_a_row  match.DefaultDetailHostFailuresInARow
//	detail.time_budget             match.DefaultDetailTimeBudget
//	detail.request_timeout  poll.fetch_timeout, or poller.DefaultFetchTimeout
//	                        when that is not set either
//	detail.request_delay       match.DefaultDetailRequestDelay
//	detail.same_company_delay  match.DefaultDetailSameCompanyDelay
//
// The caller fills in cfg.Sources.
func loadDetailConfig(path string) (cfg match.DetailConfig, err error) {
	fc, err := readFileConfig(path)
	if err != nil {
		return cfg, err
	}

	cfg.MaxPerRun = match.DefaultDetailMaxPerRun
	if fc.Detail.MaxPerRun != nil {
		cfg.MaxPerRun = *fc.Detail.MaxPerRun
	}
	if cfg.MaxPerRun < 0 {
		return cfg, fmt.Errorf("config %s: detail.max_per_run: must not be negative, got %d", path, cfg.MaxPerRun)
	}

	// Issue #32: the stop per host and the time budget cannot be turned off.
	cfg.HostFailuresInARow = match.DefaultDetailHostFailuresInARow
	if fc.Detail.HostFailuresInARow != nil {
		cfg.HostFailuresInARow = *fc.Detail.HostFailuresInARow
	}
	if cfg.HostFailuresInARow <= 0 {
		return cfg, fmt.Errorf("config %s: detail.host_failures_in_a_row: must be greater than 0, got %d", path, cfg.HostFailuresInARow)
	}

	cfg.TimeBudget = match.DefaultDetailTimeBudget
	if fc.Detail.TimeBudget != "" {
		d, err := time.ParseDuration(fc.Detail.TimeBudget)
		if err != nil {
			return cfg, fmt.Errorf("config %s: detail.time_budget: %w", path, err)
		}
		if d <= 0 {
			return cfg, fmt.Errorf("config %s: detail.time_budget: must be greater than 0, got %s", path, d)
		}
		cfg.TimeBudget = d
	}

	// One detail request is one HTTP call, like one company's fetch, so it
	// gets the same deadline unless the file says otherwise.
	timeoutKey, timeoutText := "detail.request_timeout", fc.Detail.RequestTimeout
	if timeoutText == "" {
		timeoutKey, timeoutText = "poll.fetch_timeout", fc.Poll.FetchTimeout
	}
	cfg.RequestTimeout = poller.DefaultFetchTimeout
	if timeoutText != "" {
		d, err := time.ParseDuration(timeoutText)
		if err != nil {
			return cfg, fmt.Errorf("config %s: %s: %w", path, timeoutKey, err)
		}
		cfg.RequestTimeout = d
	}
	if cfg.RequestTimeout <= 0 {
		// 0 would expire every request at once.
		return cfg, fmt.Errorf("config %s: %s: must be greater than 0 for detail requests, got %s", path, timeoutKey, cfg.RequestTimeout)
	}

	cfg.RequestDelay = match.DefaultDetailRequestDelay
	if fc.Detail.RequestDelay != "" {
		d, err := time.ParseDuration(fc.Detail.RequestDelay)
		if err != nil {
			return cfg, fmt.Errorf("config %s: detail.request_delay: %w", path, err)
		}
		if d < 0 {
			return cfg, fmt.Errorf("config %s: detail.request_delay: must not be negative, got %s", path, d)
		}
		cfg.RequestDelay = d
	}

	cfg.SameCompanyDelay = match.DefaultDetailSameCompanyDelay
	if fc.Detail.SameCompanyDelay != "" {
		d, err := time.ParseDuration(fc.Detail.SameCompanyDelay)
		if err != nil {
			return cfg, fmt.Errorf("config %s: detail.same_company_delay: %w", path, err)
		}
		if d < 0 {
			return cfg, fmt.Errorf("config %s: detail.same_company_delay: must not be negative, got %s", path, d)
		}
		cfg.SameCompanyDelay = d
	}
	return cfg, nil
}

// scoreEfforts are the words score.effort accepts: the effort levels of
// the Anthropic API.
var scoreEfforts = []anthropic.OutputConfigEffort{
	anthropic.OutputConfigEffortLow,
	anthropic.OutputConfigEffortMedium,
	anthropic.OutputConfigEffortHigh,
	anthropic.OutputConfigEffortXhigh,
	anthropic.OutputConfigEffortMax,
}

// loadScoreModel reads score.model and score.effort from the YAML file at
// path: which Claude model scores the jobs, and how hard it thinks. A
// missing file or key gives "", so the scorer uses its default
// (defaultAnthropicModel, defaultAnthropicEffort in internal/match/score.go).
// An unknown effort word is an error here: found later, it would be a 400
// on the first job.
func loadScoreModel(path string) (model string, effort anthropic.OutputConfigEffort, err error) {
	fc, err := readFileConfig(path)
	if err != nil {
		return "", "", err
	}
	model = strings.TrimSpace(fc.Score.Model)
	effort = anthropic.OutputConfigEffort(strings.TrimSpace(fc.Score.Effort))
	if effort != "" && !slices.Contains(scoreEfforts, effort) {
		return "", "", fmt.Errorf("config %s: score.effort: %q is not an effort level, use one of %v", path, effort, scoreEfforts)
	}
	return model, effort, nil
}

// apiKeyVariable is the environment variable that holds the Anthropic API
// key. On the VM it comes from .env (docs/deploy.md), never from a file
// in the repo.
const apiKeyVariable = "ANTHROPIC_API_KEY"

// buildScorer builds the real scorer for poll, from score.model and
// score.effort in the config file at configPath and the profile at
// profilePath (rules: cmd/gogetjob/scorer_test.go):
//
//	no API key                → no scorer (nil), no error: poll only fetches
//	API key, profile missing  → error: you meant to score, so poll stops
//	API key and profile       → the scorer
func buildScorer(configPath, profilePath string) (match.Scorer, error) {
	if os.Getenv(apiKeyVariable) == "" {
		return nil, nil
	}
	model, effort, err := loadScoreModel(configPath)
	if err != nil {
		return nil, err
	}
	scorer, err := match.NewAnthropicScorer(model, effort, profilePath)
	if err != nil {
		return nil, fmt.Errorf("%s is set, so poll scores jobs, but: %w", apiKeyVariable, err)
	}
	return scorer, nil
}

// scoreWeightsTolerance is how far the sum of the weights may be from 1:
// 0.40 + 0.25 + 0.20 + 0.15 is 1.0000000000000002 in float64, not 1.
const scoreWeightsTolerance = 0.001

// loadScoreConfig reads the scoring stage settings from the YAML file at
// path. A missing file or a missing key gives the default:
//
//	score.max_per_run      match.DefaultScoreMaxPerRun
//	score.max_per_day      match.DefaultScoreMaxPerDay
//	score.request_timeout  match.DefaultScoreRequestTimeout
//	score.workers          match.DefaultScoreWorkers (also for 0)
//	score.keep_calls_days  match.DefaultScoreKeepCallsDays
//	score.weights          match.DefaultScoreWeights
//
// A mistake is an error here, before any call: a negative number, a
// timeout of 0, or weights that are negative or do not add up to 1 (then
// overall is no longer on the scale of 0 to 10). The caller fills in
// cfg.Scorer.
func loadScoreConfig(path string) (cfg match.ScoreConfig, err error) {
	fc, err := readFileConfig(path)
	if err != nil {
		return cfg, err
	}

	// 1. The caps. nil = key not set; 0 = no calls, not the default.
	cfg.MaxPerRun = match.DefaultScoreMaxPerRun
	if fc.Score.MaxPerRun != nil {
		cfg.MaxPerRun = *fc.Score.MaxPerRun
	}
	if cfg.MaxPerRun < 0 {
		return cfg, fmt.Errorf("config %s: score.max_per_run: must not be negative, got %d", path, cfg.MaxPerRun)
	}
	cfg.MaxPerDay = match.DefaultScoreMaxPerDay
	if fc.Score.MaxPerDay != nil {
		cfg.MaxPerDay = *fc.Score.MaxPerDay
	}
	if cfg.MaxPerDay < 0 {
		return cfg, fmt.Errorf("config %s: score.max_per_day: must not be negative, got %d", path, cfg.MaxPerDay)
	}

	// 2. The deadline of one call. 0 would expire every call at once, and
	// each job would lose an attempt.
	cfg.RequestTimeout = match.DefaultScoreRequestTimeout
	if fc.Score.RequestTimeout != "" {
		d, err := time.ParseDuration(fc.Score.RequestTimeout)
		if err != nil {
			return cfg, fmt.Errorf("config %s: score.request_timeout: %w", path, err)
		}
		cfg.RequestTimeout = d
	}
	if cfg.RequestTimeout <= 0 {
		return cfg, fmt.Errorf("config %s: score.request_timeout: must be greater than 0, got %s", path, cfg.RequestTimeout)
	}

	// 3. Workers. 0 = the default.
	if fc.Score.Workers < 0 {
		return cfg, fmt.Errorf("config %s: score.workers: must not be negative, got %d", path, fc.Score.Workers)
	}
	cfg.Workers = fc.Score.Workers
	if cfg.Workers == 0 {
		cfg.Workers = match.DefaultScoreWorkers
	}

	// 4. How long score_calls rows are kept. nil = key not set; 0 = forever.
	cfg.KeepCallsDays = match.DefaultScoreKeepCallsDays
	if fc.Score.KeepCallsDays != nil {
		cfg.KeepCallsDays = *fc.Score.KeepCallsDays
	}
	if cfg.KeepCallsDays < 0 {
		return cfg, fmt.Errorf("config %s: score.keep_calls_days: must not be negative (0 = keep forever), got %d", path, cfg.KeepCallsDays)
	}

	// 5. Weights: none negative, adding up to 1.
	cfg.Weights = match.DefaultScoreWeights
	if fc.Score.Weights != nil {
		w := *fc.Score.Weights
		if w.TechFit < 0 || w.RoleFit < 0 || w.SeniorityFit < 0 || w.LocationFit < 0 {
			return cfg, fmt.Errorf("config %s: score.weights: must not be negative, got tech_fit %g, role_fit %g, seniority_fit %g, location_fit %g",
				path, w.TechFit, w.RoleFit, w.SeniorityFit, w.LocationFit)
		}
		// IsNaN: ".nan" in YAML is a float64 that every comparison calls false,
		// so it would pass the checks above and below.
		if sum := w.TechFit + w.RoleFit + w.SeniorityFit + w.LocationFit; math.IsNaN(sum) || math.Abs(sum-1) > scoreWeightsTolerance {
			return cfg, fmt.Errorf("config %s: score.weights: must add up to 1, got %g (tech_fit %g + role_fit %g + seniority_fit %g + location_fit %g)",
				path, sum, w.TechFit, w.RoleFit, w.SeniorityFit, w.LocationFit)
		}
		cfg.Weights = w
	}
	return cfg, nil
}

// Range of overall (computeOverall): notify.min_overall and
// notify.top_overall must be in it.
const (
	lowestOverall  = 0
	highestOverall = 10
)

// loadNotifyConfig reads the notify stage settings from the YAML file at
// path. A missing file or a missing key gives the default:
//
//	notify.min_overall  match.DefaultNotifyMinOverall
//	notify.top_overall  match.DefaultNotifyTopOverall
//	notify.max_per_run  match.DefaultNotifyMaxPerRun
//	notify.base_url     "" (alerts carry no job page link)
//
// A mistake is an error here, before any send: min_overall or top_overall
// outside 0 to 10 (no job, or every job, would reach it), a negative
// max_per_run, or a base_url that is not an http(s) address with a host.
// The caller fills in cfg.Sender.
func loadNotifyConfig(path string) (cfg match.NotifyConfig, err error) {
	fc, err := readFileConfig(path)
	if err != nil {
		return cfg, err
	}
	return fc.notifyConfig(path)
}

// notifyConfig is loadNotifyConfig for a file that is parsed already.
func (fc fileConfig) notifyConfig(path string) (cfg match.NotifyConfig, err error) {
	// 1. The two thresholds.
	cfg.MinOverall = match.DefaultNotifyMinOverall
	if fc.Notify.MinOverall != nil {
		cfg.MinOverall = *fc.Notify.MinOverall
	}
	cfg.TopOverall = match.DefaultNotifyTopOverall
	if fc.Notify.TopOverall != nil {
		cfg.TopOverall = *fc.Notify.TopOverall
	}
	for _, threshold := range []struct {
		key   string
		value float64
	}{
		{"min_overall", cfg.MinOverall},
		{"top_overall", cfg.TopOverall},
	} {
		// IsNaN: ".nan" in YAML passes every comparison.
		if math.IsNaN(threshold.value) || threshold.value < lowestOverall || threshold.value > highestOverall {
			return cfg, fmt.Errorf("config %s: notify.%s: must be in %d to %d, the range of overall, got %g",
				path, threshold.key, lowestOverall, highestOverall, threshold.value)
		}
	}

	// 2. The cap. nil = key not set; 0 = no sends, not the default.
	cfg.MaxPerRun = match.DefaultNotifyMaxPerRun
	if fc.Notify.MaxPerRun != nil {
		cfg.MaxPerRun = *fc.Notify.MaxPerRun
	}
	if cfg.MaxPerRun < 0 {
		return cfg, fmt.Errorf("config %s: notify.max_per_run: must not be negative, got %d", path, cfg.MaxPerRun)
	}

	// 3. The web UI. A typo here would put a dead link in every alert.
	cfg.BaseURL = strings.TrimSpace(fc.Notify.BaseURL)
	if cfg.BaseURL == "" {
		return cfg, nil
	}
	parsed, err := url.Parse(cfg.BaseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return cfg, fmt.Errorf("config %s: notify.base_url: want an address like http://gogetjob.example.test:8080, got %q", path, cfg.BaseURL)
	}
	return cfg, nil
}

// loadServeAddr reads serve.addr, the address `serve` listens on, from the
// YAML file at path. A missing file or key gives defaultServeAddr. The web
// UI has no login, so an address that means "every network of this machine"
// is an error: ":8080", "0.0.0.0:8080", "[::]:8080".
func loadServeAddr(path string) (*net.TCPAddr, error) {
	fc, err := readFileConfig(path)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(fc.Serve.Addr)
	if text == "" {
		text = defaultServeAddr
	}
	addr, err := net.ResolveTCPAddr("tcp", text)
	if err == nil && strings.HasSuffix(text, ":") {
		err = errors.New("missing port") // else Go takes port 0: a random one on every start
	}
	if err != nil {
		return nil, fmt.Errorf("config %s: serve.addr: want host:port like %s, got %q: %w", path, defaultServeAddr, text, err)
	}
	// The resolved IP, not the text: "[0::0]:8080" is the same address as "[::]:8080".
	if addr.IP == nil || addr.IP.IsUnspecified() {
		return nil, fmt.Errorf("config %s: serve.addr: %q listens on every network of this machine, and the web UI has no login: "+
			"use one address, like %s or the machine's Tailscale address", path, text, defaultServeAddr)
	}
	return addr, nil
}

// buildSender builds the Telegram sender for poll from TELEGRAM_BOT_TOKEN
// and TELEGRAM_CHAT_ID (rules: cmd/gogetjob/sender_test.go). A nil
// httpClient means one with the sender's default timeout.
//
//	neither set  → no sender (a plain nil), no error: the notify stage logs one line
//	only one set → error that names the missing one: poll stops at the start
//	both set     → the sender
//
// A plain nil, never a nil *telegram.Sender inside the interface: the
// stage's "Sender == nil" check would not see that one.
func buildSender(httpClient *http.Client) (match.Sender, error) {
	sender, err := telegram.NewSenderFromEnv(httpClient)
	if errors.Is(err, telegram.ErrNotConfigured) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sender, nil
}

// loadJSONLDConfig reads the JSON-LD client's settings from the YAML file
// at path. A missing file or a missing key leaves the field at zero, so
// source.NewJSONLD uses its default; only cache_dir gets its default here
// (defaultJSONLDCacheDir), because the client has none. A negative number
// or duration, or a duration that does not parse, is an error.
func loadJSONLDConfig(path string) (cfg source.JSONLDConfig, err error) {
	fc, err := readFileConfig(path)
	if err != nil {
		return cfg, err
	}

	cfg.CacheDir = fc.JSONLD.CacheDir
	if cfg.CacheDir == "" {
		cfg.CacheDir = defaultJSONLDCacheDir
	}

	if fc.JSONLD.PagesPerPoll < 0 {
		return cfg, fmt.Errorf("config %s: jsonld.pages_per_poll: must not be negative, got %d", path, fc.JSONLD.PagesPerPoll)
	}
	cfg.PagesPerFetch = fc.JSONLD.PagesPerPoll

	for _, duration := range []struct {
		key  string
		text string
		into *time.Duration
	}{
		{"jsonld.refresh_after", fc.JSONLD.RefreshAfter, &cfg.RefreshAfter},
		{"jsonld.page_delay", fc.JSONLD.PageDelay, &cfg.PageDelay},
	} {
		if duration.text == "" {
			continue
		}
		d, err := time.ParseDuration(duration.text)
		if err != nil {
			return cfg, fmt.Errorf("config %s: %s: %w", path, duration.key, err)
		}
		if d < 0 {
			return cfg, fmt.Errorf("config %s: %s: must not be negative, got %s", path, duration.key, d)
		}
		*duration.into = d
	}
	return cfg, nil
}

// loadWorkdayPython returns workday.python from the YAML file at path:
// the Python (with curl_cffi) that sends the Workday client's requests.
// Key or file missing: defaultWorkdayPython. An empty value (python: "")
// means Go sends them, as before #35.
func loadWorkdayPython(path string) (string, error) {
	fc, err := readFileConfig(path)
	if err != nil {
		return "", err
	}
	if fc.Workday.Python == nil {
		return defaultWorkdayPython, nil
	}
	return strings.TrimSpace(*fc.Workday.Python), nil
}

// loadWorkdayLocationKeep returns the words that tell the Workday client
// which countries to fetch: the location.keep list of the pre-filter file
// at path. One list, so the client fetches what the pre-filter would keep,
// and no country name lives in a committed file.
//
// A missing file gives no words: Workday boards are then read whole. A
// broken or empty file is an error, the same one runPoll would stop on.
func loadWorkdayLocationKeep(path string) ([]string, error) {
	prefilterCfg, _, err := loadPrefilter(path)
	if err != nil {
		return nil, err
	}
	return prefilterCfg.Location.Keep, nil
}

// loadPrefilter reads the pre-filter word lists from the YAML file at path
// (the private profile/prefilter.yaml). ok is false when the file does not
// exist: the caller then skips the pre-filter. A file that can't be read
// or parsed is an error, and so is a file with no words at all (empty,
// only comments, or cut off while copying): with empty lists every job
// would be kept and marked as filtered, and that cannot be undone.
func loadPrefilter(path string) (cfg match.PrefilterConfig, ok bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, false, nil
	}
	if err != nil {
		return cfg, false, fmt.Errorf("read prefilter %s: %w", path, err)
	}
	cfg, err = parsePrefilter(path, data)
	return cfg, err == nil, err
}

// parsePrefilter parses data, the content of the word list file at path.
func parsePrefilter(path string, data []byte) (cfg match.PrefilterConfig, err error) {
	if err := decodeStrictYAML(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse prefilter %s: %w", path, err)
	}
	if cfg.IsEmpty() {
		return cfg, fmt.Errorf("prefilter %s: every word list is empty, so no job would be dropped; "+
			"fill the lists (an AI agent can build them with you from docs/queries/prefilter-words.sql), "+
			"or remove the file to skip the pre-filter", path)
	}
	return cfg, nil
}

// loadDiscoverConfig reads what one run of `gogetjob discover` needs: the vet
// (loadVetConfig) and, from the block `discover`, the limits of the run. A
// missing key gives its default (discover.Default..., defaultPollLockPath).
//
// The caller fills in cfg.Vet.Sources, with the clients of a poll
// (initPollSourcesFromConfig).
func loadDiscoverConfig(configPath, prefilterPath string) (cfg discover.Config, err error) {
	vet, err := loadVetConfig(configPath, prefilterPath)
	if err != nil {
		return cfg, err
	}
	fc, err := readFileConfig(configPath)
	if err != nil {
		return cfg, err
	}
	cfg, err = fc.discoverLimits(configPath)
	cfg.Vet = vet
	return cfg, err
}

// discoverLimits returns the limits of a discovery run; configPath is only for
// the errors. `discover add` uses them without the files of the vet.
func (fc fileConfig) discoverLimits(configPath string) (cfg discover.Config, err error) {
	for _, number := range []struct {
		key          string
		value        *int // nil = key not set
		defaultValue int
		into         *int
	}{
		{"max_boards_per_run", fc.Discover.MaxBoardsPerRun, discover.DefaultMaxBoardsPerRun, &cfg.MaxBoardsPerRun},
		{"max_adds_per_day", fc.Discover.MaxAddsPerDay, discover.DefaultMaxAddsPerDay, &cfg.MaxAddsPerDay},
		{"max_backlog", fc.Discover.MaxBacklog, discover.DefaultMaxBacklog, &cfg.MaxBacklog},
		{"max_asks_per_run", fc.Discover.MaxAsksPerRun, discover.DefaultMaxAsksPerRun, &cfg.MaxAsksPerRun},
	} {
		*number.into = number.defaultValue
		if number.value != nil {
			*number.into = *number.value
		}
		if *number.into < 0 {
			return cfg, fmt.Errorf("config %s: discover.%s: must not be negative, got %d", configPath, number.key, *number.into)
		}
	}
	cfg.PollLock = defaultPollLockPath
	if fc.Discover.PollLock != nil {
		cfg.PollLock = strings.TrimSpace(*fc.Discover.PollLock)
	}

	for _, duration := range []struct {
		key          string
		text         string // "" = key not set
		defaultValue time.Duration
		into         *time.Duration
	}{
		{"request_delay", fc.Discover.RequestDelay, discover.DefaultRequestDelay, &cfg.RequestDelay},
		{"request_jitter", fc.Discover.RequestJitter, discover.DefaultRequestJitter, &cfg.RequestJitter},
		{"poll_wait", fc.Discover.PollWait, discover.DefaultPollWait, &cfg.PollWait},
	} {
		*duration.into = duration.defaultValue
		if duration.text == "" {
			continue
		}
		d, err := time.ParseDuration(duration.text)
		if err != nil {
			return cfg, fmt.Errorf("config %s: discover.%s: %w", configPath, duration.key, err)
		}
		if d < 0 {
			return cfg, fmt.Errorf("config %s: discover.%s: must not be negative, got %s", configPath, duration.key, d)
		}
		*duration.into = d
	}
	if cfg.PollWait == 0 {
		return cfg, fmt.Errorf("config %s: discover.poll_wait: must be greater than 0, got 0s", configPath)
	}
	return cfg, nil
}

// loadVetConfig reads what a vet of a job board needs: the block `discover` of
// the config file at configPath, the words file it names, and the pre-filter
// word lists at prefilterPath. The deadlines of the requests are those of the
// poll: poll.fetch_timeout and detail.request_timeout. Without the pre-filter
// file a job in any place would count, so unlike for the poll a missing one is
// an error.
//
// The caller fills in cfg.Sources, with the clients of a poll (initPollSources).
func loadVetConfig(configPath, prefilterPath string) (cfg match.VetConfig, err error) {
	// 1. The limits and the waits.
	fc, err := readFileConfig(configPath)
	if err != nil {
		return cfg, err
	}
	if cfg, err = fc.vetLimits(configPath); err != nil {
		return cfg, err
	}

	// 2. The deadlines of the poll.
	pollCfg, _, err := loadPollConfig(configPath)
	if err != nil {
		return cfg, err
	}
	cfg.FetchTimeout = pollCfg.FetchTimeout
	if cfg.FetchTimeout <= 0 {
		cfg.FetchTimeout = poller.DefaultFetchTimeout // as in poller.New
	}
	detailCfg, err := loadDetailConfig(configPath)
	if err != nil {
		return cfg, err
	}
	cfg.RequestTimeout = detailCfg.RequestTimeout

	// 3. The two word list files.
	wordsPath := cmp.Or(fc.Discover.Words, defaultVetWordsPath)
	cfg.Words, err = loadVetWords(wordsPath)
	if err != nil {
		return cfg, err
	}
	if weakCount := len(cfg.Words.Weak); weakCount > 0 && weakCount < cfg.WeakNeeded {
		log.Printf("discover: %s: the list weak has %d words, but discover.weak_needed is %d: no job can pass by it",
			wordsPath, weakCount, cfg.WeakNeeded)
	}
	var isFound bool
	cfg.Prefilter, isFound, err = loadPrefilter(prefilterPath)
	if err == nil && !isFound {
		err = fmt.Errorf("prefilter %s: file not found; without it a job in any place would count as a pass", prefilterPath)
	}
	return cfg, err
}

// vetLimits returns the numbers and the waits of the block `discover`, the
// default for a missing key (match.DefaultVet...). path is for the errors.
func (fc fileConfig) vetLimits(path string) (cfg match.VetConfig, err error) {
	for _, number := range []struct {
		key          string
		value        *int // nil = key not set
		defaultValue int
		into         *int
	}{
		{"strong_passes", fc.Discover.StrongPasses, match.DefaultVetStrongPasses, &cfg.Rules.StrongPasses},
		{"weak_needed", fc.Discover.WeakNeeded, match.DefaultVetWeakNeeded, &cfg.WeakNeeded},
		{"max_jds_per_board", fc.Discover.MaxJDsPerBoard, match.DefaultVetMaxJDsPerBoard, &cfg.MaxJDsPerBoard},
		{"max_failed_in_a_row", fc.Discover.MaxFailedInARow, match.DefaultVetMaxFailedInARow, &cfg.MaxFailedInARow},
	} {
		*number.into = number.defaultValue
		if number.value != nil {
			*number.into = *number.value
		}
		if *number.into < 0 {
			return cfg, fmt.Errorf("config %s: discover.%s: must not be negative, got %d", path, number.key, *number.into)
		}
		if *number.into == 0 && number.key != "max_jds_per_board" { // there 0 = titles only
			return cfg, fmt.Errorf("config %s: discover.%s: must be greater than 0, got 0", path, number.key)
		}
	}

	for _, wait := range []struct {
		key          string
		text         string // "" = key not set
		defaultValue time.Duration
		into         *time.Duration
	}{
		{"revet_after", fc.Discover.RevetAfter, match.DefaultVetRevetAfter, &cfg.Rules.RevetAfter},
		{"retry_after", fc.Discover.RetryAfter, match.DefaultVetRetryAfter, &cfg.Rules.RetryAfter},
	} {
		*wait.into = wait.defaultValue
		if wait.text == "" {
			continue
		}
		d, err := time.ParseDuration(wait.text)
		if err != nil {
			return cfg, fmt.Errorf("config %s: discover.%s: %w", path, wait.key, err)
		}
		if d <= 0 {
			return cfg, fmt.Errorf("config %s: discover.%s: must be greater than 0, got %s", path, wait.key, d)
		}
		*wait.into = d
	}
	return cfg, nil
}

// loadVetWords reads the word lists of a vet from the YAML file at path (the
// private profile/discover.yaml). A missing file is an error, and so is one
// without a word that can match: no board would ever have a pass.
func loadVetWords(path string) (words match.VetWords, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return words, fmt.Errorf("discover words %s: file not found; copy docs/discover.example.yaml there and put your own words in", path)
	}
	if err != nil {
		return words, fmt.Errorf("read discover words %s: %w", path, err)
	}
	if err := decodeStrictYAML(data, &words); err != nil {
		return words, fmt.Errorf("parse discover words %s: %w", path, err)
	}
	if words.IsEmpty() {
		return words, fmt.Errorf("discover words %s: the lists title, strong and weak are all empty, so no job would be a pass", path)
	}
	return words, nil
}
