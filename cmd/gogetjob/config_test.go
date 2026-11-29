package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/poller"
)

func TestLoadPollConfig(t *testing.T) {
	tests := []struct {
		name    string
		content string
		noFile  bool // true: the config file doesn't exist

		wantWorkers int
		wantTimeout time.Duration
		wantMaxBody int64
		wantErr     string // "" means no error
	}{
		{name: "missing file: all defaults", noFile: true},
		{name: "empty file: all defaults", content: ""},
		{name: "only comments: all defaults", content: "# nothing set\n# poll:\n"},
		{name: "keys commented out: all defaults", content: "poll:\n  # workers: 3\n"},
		{
			name:        "every key set",
			content:     "poll:\n  workers: 5\n  fetch_timeout: 1m30s\n  max_body_mb: 30\n",
			wantWorkers: 5,
			wantTimeout: 90 * time.Second,
			wantMaxBody: 30 << 20,
		},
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
			if cfg.Workers != tt.wantWorkers {
				t.Errorf("Workers = %d, want %d", cfg.Workers, tt.wantWorkers)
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
		{name: "only poll keys: defaults", content: "poll:\n  workers: 5\n",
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
