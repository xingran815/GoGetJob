package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/poller"
	"gogetjob/internal/source"
)

func TestLoadPollConfig(t *testing.T) {
	tests := []struct {
		name    string
		content string
		noFile  bool // true: the config file doesn't exist

		wantWorkers      int
		wantRequestDelay time.Duration // a missing key gives poller.DefaultRequestDelay, not 0
		wantTimeout      time.Duration
		wantMaxBody      int64
		wantErr          string // "" means no error
	}{
		{name: "missing file: all defaults", noFile: true, wantRequestDelay: poller.DefaultRequestDelay},
		{name: "empty file: all defaults", content: "", wantRequestDelay: poller.DefaultRequestDelay},
		{name: "only comments: all defaults", content: "# nothing set\n# poll:\n", wantRequestDelay: poller.DefaultRequestDelay},
		{name: "keys commented out: all defaults", content: "poll:\n  # workers_per_ats: 2\n", wantRequestDelay: poller.DefaultRequestDelay},
		{
			name:             "every key set",
			content:          "poll:\n  workers_per_ats: 5\n  request_delay: 250ms\n  fetch_timeout: 1m30s\n  max_body_mb: 30\n",
			wantWorkers:      5,
			wantRequestDelay: 250 * time.Millisecond,
			wantTimeout:      90 * time.Second,
			wantMaxBody:      30 << 20,
		},
		{name: "request_delay 0s means no pause, not the default", content: "poll:\n  request_delay: 0s\n", wantRequestDelay: 0},
		{name: "negative request_delay", content: "poll:\n  request_delay: -1s\n", wantErr: "poll.request_delay"},
		{name: "bad request_delay (no unit)", content: "poll:\n  request_delay: 1\n", wantErr: "poll.request_delay"},
		{name: "old key workers names the new key", content: "poll:\n  workers: 3\n", wantErr: "replaced by poll.workers_per_ats"},
		{name: "old key workers with no value is still an error", content: "poll:\n  workers:\n", wantErr: "replaced by poll.workers_per_ats"},
		{name: "negative workers_per_ats", content: "poll:\n  workers_per_ats: -1\n", wantErr: "poll.workers_per_ats"},
		{name: "bad duration", content: "poll:\n  fetch_timeout: 8\n", wantErr: "poll.fetch_timeout"},
		{name: "unknown key in poll (typo)", content: "poll:\n  worker: 5\n", wantErr: "field worker not found"},
		{name: "unknown top-level key", content: "pol:\n  workers: 5\n", wantErr: "field pol not found"},
		{name: "negative max_body_mb", content: "poll:\n  max_body_mb: -1\n", wantErr: "poll.max_body_mb"},
		{name: "not a number", content: "poll:\n  max_body_mb: abc\n", wantErr: "parse config"},
		{name: "broken YAML", content: "poll: [unclosed\n", wantErr: "parse config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if !tt.noFile {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg, maxBody, err := loadPollConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadPollConfig: %v", err)
			}
			if cfg.WorkersPerATS != tt.wantWorkers {
				t.Errorf("WorkersPerATS = %d, want %d", cfg.WorkersPerATS, tt.wantWorkers)
			}
			if cfg.RequestDelay != tt.wantRequestDelay {
				t.Errorf("RequestDelay = %v, want %v", cfg.RequestDelay, tt.wantRequestDelay)
			}
			if cfg.FetchTimeout != tt.wantTimeout {
				t.Errorf("FetchTimeout = %v, want %v", cfg.FetchTimeout, tt.wantTimeout)
			}
			if maxBody != tt.wantMaxBody {
				t.Errorf("maxBodyBytes = %d, want %d", maxBody, tt.wantMaxBody)
			}
		})
	}
}

// The config.yaml checked into the repo must always load.
func TestLoadPollConfig_RepoFile(t *testing.T) {
	if _, _, err := loadPollConfig("../../config.yaml"); err != nil {
		t.Fatalf("repo config.yaml: %v", err)
	}
}

// Issue #30: by default a run makes at most 500 detail requests, with a
// pause of 250 ms between two. The config file overrides both.
// Issue #35: 2 s between two requests to the same company, also overridable.
func TestLoadDetailConfig_CapAndDelay(t *testing.T) {
	tests := []struct {
		name    string
		content string // "" = no config file

		wantMaxPerRun        int
		wantDelay            time.Duration
		wantSameCompanyDelay time.Duration
		wantErr              string // "" means no error
	}{
		{name: "missing file: 500 requests, 250 ms pause, 2 s for the same company",
			wantMaxPerRun: 500, wantDelay: 250 * time.Millisecond, wantSameCompanyDelay: 2 * time.Second},
		{name: "the file's values win", content: "detail:\n  max_per_run: 80\n  request_delay: 1s\n  same_company_delay: 5s\n",
			wantMaxPerRun: 80, wantDelay: time.Second, wantSameCompanyDelay: 5 * time.Second},
		{name: "delay 0s means no pause, not the default", content: "detail:\n  request_delay: 0s\n",
			wantMaxPerRun: 500, wantDelay: 0, wantSameCompanyDelay: 2 * time.Second},
		{name: "same company delay 0s means request_delay only", content: "detail:\n  same_company_delay: 0s\n",
			wantMaxPerRun: 500, wantDelay: 250 * time.Millisecond, wantSameCompanyDelay: 0},
		{name: "negative delay", content: "detail:\n  request_delay: -1s\n", wantErr: "detail.request_delay"},
		{name: "delay without a unit", content: "detail:\n  request_delay: 250\n", wantErr: "detail.request_delay"},
		{name: "negative same company delay", content: "detail:\n  same_company_delay: -1s\n", wantErr: "detail.same_company_delay"},
		{name: "same company delay without a unit", content: "detail:\n  same_company_delay: 2\n", wantErr: "detail.same_company_delay"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if tt.content != "" {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := loadDetailConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadDetailConfig: %v", err)
			}
			if cfg.MaxPerRun != tt.wantMaxPerRun || cfg.RequestDelay != tt.wantDelay || cfg.SameCompanyDelay != tt.wantSameCompanyDelay {
				t.Errorf("MaxPerRun = %d, RequestDelay = %v, SameCompanyDelay = %v; want %d, %v, %v",
					cfg.MaxPerRun, cfg.RequestDelay, cfg.SameCompanyDelay, tt.wantMaxPerRun, tt.wantDelay, tt.wantSameCompanyDelay)
			}
		})
	}
}

// Issue #32: by default 5 failures in a row stop a host, and the time
// budget is 10 min. The config file overrides both; 0 or less is an error.
func TestLoadDetailConfig_HostFailuresAndTimeBudget(t *testing.T) {
	tests := []struct {
		name    string
		content string // "" = no config file

		wantHostFailures int
		wantTimeBudget   time.Duration
		wantErr          string // "" means no error
	}{
		{name: "missing file: 5 failures in a row, 10 min", wantHostFailures: 5, wantTimeBudget: 10 * time.Minute},
		{name: "the file's values win", content: "detail:\n  host_failures_in_a_row: 3\n  time_budget: 5m\n",
			wantHostFailures: 3, wantTimeBudget: 5 * time.Minute},

		// --- 0 or less is a config error ---
		{name: "host failures 0", content: "detail:\n  host_failures_in_a_row: 0\n", wantErr: "detail.host_failures_in_a_row"},
		{name: "negative host failures", content: "detail:\n  host_failures_in_a_row: -1\n", wantErr: "detail.host_failures_in_a_row"},
		{name: "time budget 0s", content: "detail:\n  time_budget: 0s\n", wantErr: "detail.time_budget"},
		{name: "negative time budget", content: "detail:\n  time_budget: -1m\n", wantErr: "detail.time_budget"},
		{name: "time budget without a unit", content: "detail:\n  time_budget: 10\n", wantErr: "detail.time_budget"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if tt.content != "" {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := loadDetailConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadDetailConfig: %v", err)
			}
			if cfg.HostFailuresInARow != tt.wantHostFailures || cfg.TimeBudget != tt.wantTimeBudget {
				t.Errorf("HostFailuresInARow = %d, TimeBudget = %v; want %d, %v",
					cfg.HostFailuresInARow, cfg.TimeBudget, tt.wantHostFailures, tt.wantTimeBudget)
			}
		})
	}
}

func TestLoadDetailConfig(t *testing.T) {
	tests := []struct {
		name    string
		content string
		noFile  bool // true: the config file doesn't exist

		wantMaxPerRun int
		wantTimeout   time.Duration
		wantErr       string // "" means no error
	}{
		{name: "missing file: defaults", noFile: true,
			wantMaxPerRun: match.DefaultDetailMaxPerRun, wantTimeout: poller.DefaultFetchTimeout},
		{name: "only poll keys: defaults", content: "poll:\n  workers_per_ats: 5\n",
			wantMaxPerRun: match.DefaultDetailMaxPerRun, wantTimeout: poller.DefaultFetchTimeout},
		{name: "no detail timeout: the poll fetch timeout is used", content: "poll:\n  fetch_timeout: 3s\n",
			wantMaxPerRun: match.DefaultDetailMaxPerRun, wantTimeout: 3 * time.Second},
		{name: "detail timeout wins over the poll fetch timeout",
			content:       "poll:\n  fetch_timeout: 3s\ndetail:\n  request_timeout: 5s\n",
			wantMaxPerRun: match.DefaultDetailMaxPerRun, wantTimeout: 5 * time.Second},
		{name: "every key set", content: "detail:\n  max_per_run: 7\n  request_timeout: 3s\n",
			wantMaxPerRun: 7, wantTimeout: 3 * time.Second},
		{name: "max_per_run 0 means no requests, not the default", content: "detail:\n  max_per_run: 0\n",
			wantMaxPerRun: 0, wantTimeout: poller.DefaultFetchTimeout},
		{name: "negative max_per_run", content: "detail:\n  max_per_run: -1\n", wantErr: "detail.max_per_run"},
		{name: "bad duration", content: "detail:\n  request_timeout: 20\n", wantErr: "detail.request_timeout"},
		{name: "zero timeout", content: "detail:\n  request_timeout: 0s\n", wantErr: "detail.request_timeout"},
		{name: "unknown key in detail (typo)", content: "detail:\n  max_per_runs: 5\n", wantErr: "field max_per_runs not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if !tt.noFile {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := loadDetailConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadDetailConfig: %v", err)
			}
			if cfg.MaxPerRun != tt.wantMaxPerRun {
				t.Errorf("MaxPerRun = %d, want %d", cfg.MaxPerRun, tt.wantMaxPerRun)
			}
			if cfg.RequestTimeout != tt.wantTimeout {
				t.Errorf("RequestTimeout = %v, want %v", cfg.RequestTimeout, tt.wantTimeout)
			}
		})
	}
}

// The config.yaml checked into the repo must always load.
func TestLoadDetailConfig_RepoFile(t *testing.T) {
	if _, err := loadDetailConfig("../../config.yaml"); err != nil {
		t.Fatalf("repo config.yaml: %v", err)
	}
}

func TestLoadScoreModel(t *testing.T) {
	tests := []struct {
		name    string
		content string
		noFile  bool // true: the config file doesn't exist

		wantModel  string // "" = the scorer's default
		wantEffort string // "" = the scorer's default
		wantErr    string // "" means no error
	}{
		// --- missing: "" for both, the scorer fills in its defaults ---
		{name: "missing file", noFile: true},
		{name: "keys not set", content: "poll:\n  workers_per_ats: 2\n"},
		{name: "keys commented out", content: "score:\n  # effort: high\n"},

		// --- set ---
		{name: "both keys set", content: "score:\n  model: claude-opus-5-5\n  effort: high\n", wantModel: "claude-opus-5-5", wantEffort: "high"},
		{name: "effort medium", content: "score:\n  effort: medium\n", wantEffort: "medium"},
		{name: "effort xhigh", content: "score:\n  effort: xhigh\n", wantEffort: "xhigh"},
		{name: "effort max", content: "score:\n  effort: max\n", wantEffort: "max"},
		{name: "spaces around the values", content: "score:\n  model: \" claude-haiku-5-5 \"\n  effort: \" low \"\n", wantModel: "claude-haiku-5-5", wantEffort: "low"},

		// --- a typo stops the start, not the first job ---
		{name: "effort typo", content: "score:\n  effort: hihg\n", wantErr: "score.effort"},
		{name: "effort in capitals", content: "score:\n  effort: Low\n", wantErr: "score.effort"},
		{name: "unknown key in score", content: "score:\n  modle: claude-opus-5-5\n", wantErr: "field modle not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if !tt.noFile {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			model, effort, err := loadScoreModel(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadScoreModel: %v", err)
			}
			if model != tt.wantModel || string(effort) != tt.wantEffort {
				t.Errorf("model, effort = %q, %q; want %q, %q", model, effort, tt.wantModel, tt.wantEffort)
			}
		})
	}
}

// The config.yaml checked into the repo must always load.
func TestLoadScoreModel_RepoFile(t *testing.T) {
	if _, _, err := loadScoreModel("../../config.yaml"); err != nil {
		t.Fatalf("repo config.yaml: %v", err)
	}
}

func TestLoadScoreConfig(t *testing.T) {
	defaults := match.ScoreConfig{
		MaxPerRun:      match.DefaultScoreMaxPerRun,
		MaxPerDay:      match.DefaultScoreMaxPerDay,
		RequestTimeout: match.DefaultScoreRequestTimeout,
		Workers:        match.DefaultScoreWorkers,
		Weights:        match.DefaultScoreWeights,
		KeepCallsDays:  match.DefaultScoreKeepCallsDays,
		Relevance: match.RelevanceConfig{MinScore: match.DefaultRelevanceMinScore,
			MaxPerRun: match.DefaultRelevanceMaxPerRun, MaxPerDay: match.DefaultRelevanceMaxPerDay},
	}
	// defaultsWith is defaults after change has edited a copy of them.
	defaultsWith := func(change func(cfg *match.ScoreConfig)) match.ScoreConfig {
		cfg := defaults
		change(&cfg)
		return cfg
	}
	tests := []struct {
		name    string
		content string
		noFile  bool // true: the config file doesn't exist

		want    match.ScoreConfig
		wantErr string // "" means no error
	}{
		// --- missing: the defaults ---
		{name: "missing file", noFile: true, want: defaults},
		{name: "no score keys", content: "poll:\n  workers_per_ats: 2\n", want: defaults},
		{name: "only model and effort", content: "score:\n  model: claude-opus-5-5\n  effort: high\n", want: defaults},

		// --- set ---
		{name: "every key set",
			content: "score:\n  max_per_run: 5\n  max_per_day: 40\n  request_timeout: 90s\n  workers: 3\n  keep_calls_days: 7\n" +
				"  relevance:\n    enabled: true\n    model: claude-haiku-5-5\n    min_score: 3.5\n    max_per_run: 60\n    max_per_day: 70\n" +
				"  weights:\n    tech_fit: 0.1\n    role_fit: 0.2\n    seniority_fit: 0.3\n    location_fit: 0.4\n",
			want: match.ScoreConfig{MaxPerRun: 5, MaxPerDay: 40, RequestTimeout: 90 * time.Second, Workers: 3, KeepCallsDays: 7,
				Relevance: match.RelevanceConfig{MinScore: 3.5, MaxPerRun: 60, MaxPerDay: 70},
				Weights:   match.ScoreWeights{TechFit: 0.1, RoleFit: 0.2, SeniorityFit: 0.3, LocationFit: 0.4}}},
		{name: "keep_calls_days 0 means keep forever, not the default", content: "score:\n  keep_calls_days: 0\n",
			want: defaultsWith(func(cfg *match.ScoreConfig) { cfg.KeepCallsDays = 0 })},
		{name: "max_per_run 0 means no calls, not the default", content: "score:\n  max_per_run: 0\n",
			want: defaultsWith(func(cfg *match.ScoreConfig) { cfg.MaxPerRun = 0 })},
		{name: "max_per_day 0 means no calls, not the default", content: "score:\n  max_per_day: 0\n",
			want: defaultsWith(func(cfg *match.ScoreConfig) { cfg.MaxPerDay = 0 })},
		{name: "relevance.max_per_run 0 means no checks, not the default", content: "score:\n  relevance:\n    max_per_run: 0\n",
			want: defaultsWith(func(cfg *match.ScoreConfig) { cfg.Relevance.MaxPerRun = 0 })},
		{name: "relevance.max_per_day 0 means no checks, not the default", content: "score:\n  relevance:\n    max_per_day: 0\n",
			want: defaultsWith(func(cfg *match.ScoreConfig) { cfg.Relevance.MaxPerDay = 0 })},
		{name: "relevance.min_score 0 means no job is dropped, not the default", content: "score:\n  relevance:\n    min_score: 0\n",
			want: defaultsWith(func(cfg *match.ScoreConfig) { cfg.Relevance.MinScore = 0 })},
		{name: "relevance.min_score 10 is allowed", content: "score:\n  relevance:\n    min_score: 10\n",
			want: defaultsWith(func(cfg *match.ScoreConfig) { cfg.Relevance.MinScore = 10 })},
		{name: "workers 0 means the default", content: "score:\n  workers: 0\n", want: defaults},
		{name: "one weight 1, the others not set (0)", content: "score:\n  weights:\n    tech_fit: 1\n",
			want: defaultsWith(func(cfg *match.ScoreConfig) { cfg.Weights = match.ScoreWeights{TechFit: 1} })},

		// --- a mistake stops the start, before any call ---
		{name: "negative max_per_run", content: "score:\n  max_per_run: -1\n", wantErr: "score.max_per_run"},
		{name: "negative max_per_day", content: "score:\n  max_per_day: -1\n", wantErr: "score.max_per_day"},
		{name: "negative workers", content: "score:\n  workers: -2\n", wantErr: "score.workers"},
		{name: "negative keep_calls_days", content: "score:\n  keep_calls_days: -1\n", wantErr: "score.keep_calls_days"},
		{name: "negative relevance.max_per_run", content: "score:\n  relevance:\n    max_per_run: -1\n", wantErr: "score.relevance.max_per_run"},
		{name: "negative relevance.max_per_day", content: "score:\n  relevance:\n    max_per_day: -1\n", wantErr: "score.relevance.max_per_day"},
		{name: "relevance.min_score above 10", content: "score:\n  relevance:\n    min_score: 40\n", wantErr: "score.relevance.min_score"},
		{name: "negative relevance.min_score", content: "score:\n  relevance:\n    min_score: -1\n", wantErr: "score.relevance.min_score"},
		{name: "relevance.min_score that is not a number (NaN)", content: "score:\n  relevance:\n    min_score: .nan\n", wantErr: "score.relevance.min_score"},
		{name: "unknown key in relevance (typo)", content: "score:\n  relevance:\n    enable: false\n", wantErr: "field enable not found"},
		{name: "duration without a unit", content: "score:\n  request_timeout: 120\n", wantErr: "score.request_timeout"},
		{name: "zero timeout", content: "score:\n  request_timeout: 0s\n", wantErr: "score.request_timeout"},
		{name: "weights add up to 0.9",
			content: "score:\n  weights:\n    tech_fit: 0.4\n    role_fit: 0.25\n    seniority_fit: 0.25\n", wantErr: "score.weights"},
		{name: "a negative weight, though the sum is 1",
			content: "score:\n  weights:\n    tech_fit: 1.2\n    role_fit: -0.2\n", wantErr: "score.weights"},
		{name: "unknown key in weights (typo)", content: "score:\n  weights:\n    tech: 1\n", wantErr: "field tech not found"},
		{name: "a weight that is not a number (NaN)",
			content: "score:\n  weights:\n    tech_fit: .nan\n    role_fit: 0.25\n    seniority_fit: 0.20\n    location_fit: 0.15\n", wantErr: "score.weights"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if !tt.noFile {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := loadScoreConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadScoreConfig: %v", err)
			}
			if !reflect.DeepEqual(cfg, tt.want) { // a slice field: no ==
				t.Errorf("config:\n got  %+v\n want %+v", cfg, tt.want)
			}
		})
	}
}

// The config.yaml checked into the repo must always load.
func TestLoadScoreConfig_RepoFile(t *testing.T) {
	if _, err := loadScoreConfig("../../config.yaml"); err != nil {
		t.Fatalf("repo config.yaml: %v", err)
	}
}

func TestLoadNotifyConfig(t *testing.T) {
	defaults := match.NotifyConfig{
		MinOverall: 6.0, // #41: the owner's placeholder
		TopOverall: 8.0, // #71
		MaxPerRun:  10,  // #41: the default cap
	}
	tests := []struct {
		name    string
		content string
		noFile  bool // true: the config file doesn't exist

		want    match.NotifyConfig
		wantErr string // "" means no error
	}{
		// --- missing: the defaults ---
		{name: "missing file", noFile: true, want: defaults},
		{name: "no notify keys", content: "score:\n  workers: 2\n", want: defaults},

		// --- set ---
		{name: "every key set",
			content: "notify:\n  min_overall: 7.5\n  top_overall: 8.5\n  max_per_run: 3\n  base_url: http://gogetjob.example.test:8080\n", // made up
			want:    match.NotifyConfig{MinOverall: 7.5, TopOverall: 8.5, MaxPerRun: 3, BaseURL: "http://gogetjob.example.test:8080"}},
		{name: "min_overall 0 means every scored job", content: "notify:\n  min_overall: 0\n",
			want: match.NotifyConfig{MinOverall: 0, TopOverall: match.DefaultNotifyTopOverall, MaxPerRun: match.DefaultNotifyMaxPerRun}},
		{name: "min_overall 10 is allowed", content: "notify:\n  min_overall: 10\n",
			want: match.NotifyConfig{MinOverall: 10, TopOverall: match.DefaultNotifyTopOverall, MaxPerRun: match.DefaultNotifyMaxPerRun}},
		{name: "top_overall 0 means every alert is a top fit, not the default", content: "notify:\n  top_overall: 0\n",
			want: match.NotifyConfig{MinOverall: match.DefaultNotifyMinOverall, TopOverall: 0, MaxPerRun: match.DefaultNotifyMaxPerRun}},
		{name: "max_per_run 0 means no sends, not the default", content: "notify:\n  max_per_run: 0\n",
			want: match.NotifyConfig{MinOverall: match.DefaultNotifyMinOverall, TopOverall: match.DefaultNotifyTopOverall, MaxPerRun: 0}},
		{name: "https base_url with a path", content: "notify:\n  base_url: https://gogetjob.example.test/gogetjob\n",
			want: match.NotifyConfig{MinOverall: match.DefaultNotifyMinOverall, TopOverall: match.DefaultNotifyTopOverall, MaxPerRun: match.DefaultNotifyMaxPerRun,
				BaseURL: "https://gogetjob.example.test/gogetjob"}},

		// --- a mistake stops the start, before any send ---
		{name: "min_overall above 10", content: "notify:\n  min_overall: 60\n", wantErr: "notify.min_overall"},
		{name: "negative min_overall", content: "notify:\n  min_overall: -1\n", wantErr: "notify.min_overall"},
		{name: "min_overall that is not a number (NaN)", content: "notify:\n  min_overall: .nan\n", wantErr: "notify.min_overall"},
		{name: "top_overall above 10", content: "notify:\n  top_overall: 80\n", wantErr: "notify.top_overall"},
		{name: "negative top_overall", content: "notify:\n  top_overall: -1\n", wantErr: "notify.top_overall"},
		{name: "top_overall that is not a number (NaN)", content: "notify:\n  top_overall: .nan\n", wantErr: "notify.top_overall"},
		{name: "negative max_per_run", content: "notify:\n  max_per_run: -1\n", wantErr: "notify.max_per_run"},
		{name: "base_url without a scheme", content: "notify:\n  base_url: gogetjob.example.test:8080\n", wantErr: "notify.base_url"},
		{name: "base_url without a host", content: "notify:\n  base_url: http://\n", wantErr: "notify.base_url"},
		{name: "unknown key (typo)", content: "notify:\n  min_score: 7\n", wantErr: "field min_score not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if !tt.noFile {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := loadNotifyConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadNotifyConfig: %v", err)
			}
			if cfg != tt.want {
				t.Errorf("config:\n got  %+v\n want %+v", cfg, tt.want)
			}
		})
	}
}

// The config.yaml checked into the repo must always load.
func TestLoadNotifyConfig_RepoFile(t *testing.T) {
	if _, err := loadNotifyConfig("../../config.yaml"); err != nil {
		t.Fatalf("repo config.yaml: %v", err)
	}
}

func TestLoadServeAddr(t *testing.T) {
	const everyNetwork = "listens on every network"
	tests := []struct {
		name    string
		content string
		noFile  bool // true: the config file doesn't exist

		want    string
		wantErr string // "" means no error
	}{
		{name: "missing file: the default", noFile: true, want: "127.0.0.1:8080"},
		{name: "key not set: the default", content: "serve:\n  # addr: 127.0.0.1:9000\n", want: "127.0.0.1:8080"},
		{name: "one IPv4 address", content: "serve:\n  addr: 192.0.2.7:9000\n", want: "192.0.2.7:9000"},             // made up
		{name: "one IPv6 address", content: "serve:\n  addr: \"[2001:db8::7]:9000\"\n", want: "[2001:db8::7]:9000"}, // made up

		// --- every network of the machine: refused ---
		{name: "no host", content: "serve:\n  addr: :8080\n", wantErr: everyNetwork},
		{name: "0.0.0.0", content: "serve:\n  addr: 0.0.0.0:8080\n", wantErr: everyNetwork},
		{name: "[::]", content: "serve:\n  addr: \"[::]:8080\"\n", wantErr: everyNetwork},
		{name: "[::] written in another way", content: "serve:\n  addr: \"[0:0::0]:8080\"\n", wantErr: everyNetwork},
		{name: "0.0.0.0 as an IPv6 address", content: "serve:\n  addr: \"[::ffff:0.0.0.0]:8080\"\n", wantErr: everyNetwork},

		// --- other mistakes ---
		{name: "no port", content: "serve:\n  addr: 127.0.0.1\n", wantErr: "serve.addr: want host:port"},
		{name: "empty port", content: "serve:\n  addr: \"127.0.0.1:\"\n", wantErr: "serve.addr: want host:port"},
		{name: "unknown key (typo)", content: "serve:\n  address: 127.0.0.1:8080\n", wantErr: "field address not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if !tt.noFile {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			addr, err := loadServeAddr(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadServeAddr: %v", err)
			}
			if addr.String() != tt.want {
				t.Errorf("addr = %s, want %s", addr, tt.want)
			}
		})
	}
}

func TestLoadJSONLDConfig(t *testing.T) {
	defaults := source.JSONLDConfig{CacheDir: defaultJSONLDCacheDir} // the other zero fields: the client's defaults
	tests := []struct {
		name    string
		content string
		noFile  bool // true: the config file doesn't exist

		want    source.JSONLDConfig
		wantErr string // "" means no error
	}{
		{name: "missing file: defaults", noFile: true, want: defaults},
		{name: "only poll keys: defaults", content: "poll:\n  workers_per_ats: 5\n", want: defaults},
		{name: "keys commented out: defaults", content: "jsonld:\n  # page_delay: 1s\n", want: defaults},
		{
			name:    "every key set",
			content: "jsonld:\n  cache_dir: /tmp/pages\n  refresh_after: 12h\n  pages_per_poll: 20\n  page_delay: 500ms\n",
			want: source.JSONLDConfig{
				CacheDir:      "/tmp/pages",
				RefreshAfter:  12 * time.Hour,
				PagesPerFetch: 20,
				PageDelay:     500 * time.Millisecond,
			},
		},
		{name: "zero values mean the client's defaults", content: "jsonld:\n  pages_per_poll: 0\n  page_delay: 0s\n", want: defaults},
		{name: "negative pages_per_poll", content: "jsonld:\n  pages_per_poll: -1\n", wantErr: "jsonld.pages_per_poll"},
		{name: "negative refresh_after", content: "jsonld:\n  refresh_after: -1h\n", wantErr: "jsonld.refresh_after"},
		{name: "negative page_delay", content: "jsonld:\n  page_delay: -1s\n", wantErr: "jsonld.page_delay"},
		{name: "bad refresh_after", content: "jsonld:\n  refresh_after: 1 day\n", wantErr: "jsonld.refresh_after"},
		{name: "bad page_delay (no unit)", content: "jsonld:\n  page_delay: 1\n", wantErr: "jsonld.page_delay"},
		{name: "unknown key in jsonld (typo)", content: "jsonld:\n  pages_per_fetch: 5\n", wantErr: "field pages_per_fetch not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if !tt.noFile {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := loadJSONLDConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadJSONLDConfig: %v", err)
			}
			if cfg != tt.want {
				t.Errorf("cfg = %+v, want %+v", cfg, tt.want)
			}
		})
	}
}

// The config.yaml checked into the repo must always load.
func TestLoadJSONLDConfig_RepoFile(t *testing.T) {
	if _, err := loadJSONLDConfig("../../config.yaml"); err != nil {
		t.Fatalf("repo config.yaml: %v", err)
	}
}

func TestLoadWorkdayLocationKeep(t *testing.T) {
	write := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "prefilter.yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("returns the location keep words in order", func(t *testing.T) {
		// made up words
		keep, err := loadWorkdayLocationKeep(write(t, `
title_drop: [recruiter]
location:
  keep: [freedonia, "sylvania", remote]
  drop: [elbonia]
`))
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if want := []string{"freedonia", "sylvania", "remote"}; !slices.Equal(keep, want) {
			t.Errorf("keep = %q, want %q", keep, want)
		}
	})

	t.Run("missing file gives no words and no error", func(t *testing.T) {
		keep, err := loadWorkdayLocationKeep(filepath.Join(t.TempDir(), "none.yaml"))
		if err != nil || len(keep) != 0 {
			t.Errorf("keep = %q, err = %v, want no words and nil", keep, err)
		}
	})

	t.Run("a file with other lists but no keep words gives no words", func(t *testing.T) {
		keep, err := loadWorkdayLocationKeep(write(t, "title_drop: [recruiter]\n"))
		if err != nil || len(keep) != 0 {
			t.Errorf("keep = %q, err = %v, want no words and nil", keep, err)
		}
	})

	for name, content := range map[string]string{
		"broken YAML":      "location: [unclosed\n",
		"unknown key":      "title_dropp: [x]\n",
		"every list empty": "title_drop: []\nlocation:\n  keep: []\n",
		"empty file":       "",
	} {
		t.Run(name+" is an error", func(t *testing.T) {
			if _, err := loadWorkdayLocationKeep(write(t, content)); err == nil {
				t.Error("err = nil, want an error (the same as loadPrefilter)")
			}
		})
	}
}

func TestLoadWorkdayPython(t *testing.T) {
	tests := []struct {
		name    string
		content string
		noFile  bool
		want    string
	}{
		{name: "missing file: the default venv", noFile: true, want: defaultWorkdayPython},
		{name: "key not set: the default venv", content: "poll:\n  workers_per_ats: 2\n", want: defaultWorkdayPython},
		{name: "key with no value: the default venv", content: "workday:\n  python:\n", want: defaultWorkdayPython},
		{name: "empty value: Go sends the requests", content: "workday:\n  python: \"\"\n", want: ""},
		{name: "path set", content: "workday:\n  python: /opt/venv/bin/python\n", want: "/opt/venv/bin/python"},
		{name: "spaces around the path", content: "workday:\n  python: \" python3 \"\n", want: "python3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if !tt.noFile {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := loadWorkdayPython(path)
			if err != nil || got != tt.want {
				t.Errorf("loadWorkdayPython = %q, %v; want %q, nil", got, err, tt.want)
			}
		})
	}
}

// The config.yaml checked into the repo leaves workday.python at its
// default: Workday requests go through Python.
func TestLoadWorkdayPython_RepoFile(t *testing.T) {
	got, err := loadWorkdayPython("../../config.yaml")
	if err != nil || got != defaultWorkdayPython {
		t.Errorf("repo config.yaml: workday.python = %q, %v; want %q, nil", got, err, defaultWorkdayPython)
	}
}
