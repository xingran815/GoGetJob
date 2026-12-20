package main

// Tests for issues #99, #100 and #101: the block `discover` of the config file and
// the words file of a vet. All words are made up.

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/board"
	"gogetjob/internal/discover"
	"gogetjob/internal/match"
	"gogetjob/internal/poller"
	"gogetjob/internal/store"
)

// writeVetFiles writes a words file, a pre-filter file and a config file that
// names the words file, and returns the paths of the last two. discoverKeys
// are more lines of the block `discover`.
func writeVetFiles(t *testing.T, discoverKeys string) (configPath, prefilterPath string) {
	t.Helper()
	folder := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(folder, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	wordsPath := write("discover.yaml", "title: [zorb engineer]\nstrong: [zorbnet]\nweak: [infrastructure, cluster]\n")
	configPath = write("config.yaml", "poll:\n  fetch_timeout: 3s\ndetail:\n  request_timeout: 4s\ndiscover:\n  words: "+wordsPath+"\n"+discoverKeys)
	return configPath, write("prefilter.yaml", "title_drop: [recruiter]\n")
}

// defaultTestVetConfig is what the files of writeVetFiles mean without more keys.
func defaultTestVetConfig() match.VetConfig {
	return match.VetConfig{
		Prefilter:       match.PrefilterConfig{TitleDrop: []string{"recruiter"}},
		Words:           match.VetWords{Title: []string{"zorb engineer"}, Strong: []string{"zorbnet"}, Weak: []string{"infrastructure", "cluster"}},
		WeakNeeded:      3,
		MaxJDsPerBoard:  200,
		MaxFailedInARow: 5,
		Rules:           store.VetRules{StrongPasses: 5, RevetAfter: 2160 * time.Hour, RetryAfter: 24 * time.Hour},
		FetchTimeout:    3 * time.Second,
		RequestTimeout:  4 * time.Second,
	}
}

func TestLoadVetConfig_Values(t *testing.T) {
	tests := []struct {
		name         string
		discoverKeys string
		change       func(cfg *match.VetConfig) // what differs from the defaults
	}{
		{"no key: the defaults", "", func(*match.VetConfig) {}},
		{"every key set", "  strong_passes: 2\n  weak_needed: 1\n  max_jds_per_board: 7\n  max_failed_in_a_row: 3\n  revet_after: 48h\n  retry_after: 30m\n",
			func(cfg *match.VetConfig) {
				cfg.WeakNeeded, cfg.MaxJDsPerBoard, cfg.MaxFailedInARow = 1, 7, 3
				cfg.Rules = store.VetRules{StrongPasses: 2, RevetAfter: 48 * time.Hour, RetryAfter: 30 * time.Minute}
			}},
		{"max_jds_per_board 0 means titles only, not the default", "  max_jds_per_board: 0\n",
			func(cfg *match.VetConfig) { cfg.MaxJDsPerBoard = 0 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configPath, prefilterPath := writeVetFiles(t, test.discoverKeys)
			want := defaultTestVetConfig()
			test.change(&want)

			cfg, err := loadVetConfig(configPath, prefilterPath)
			if err != nil {
				t.Fatalf("loadVetConfig: %v", err)
			}
			if !reflect.DeepEqual(cfg, want) {
				t.Errorf("cfg = %+v\nwant  %+v", cfg, want)
			}
		})
	}
}

func TestLoadVetConfig_Mistakes(t *testing.T) {
	for _, test := range []struct{ name, discoverKeys, wantErr string }{
		// 0 passes would approve nothing or everything, 0 weak words would
		// make every job a pass.
		{"strong_passes 0", "  strong_passes: 0\n", "discover.strong_passes: must be greater than 0"},
		{"weak_needed 0", "  weak_needed: 0\n", "discover.weak_needed: must be greater than 0"},
		{"max_failed_in_a_row 0", "  max_failed_in_a_row: 0\n", "discover.max_failed_in_a_row: must be greater than 0"},
		{"negative max_jds_per_board", "  max_jds_per_board: -1\n", "discover.max_jds_per_board: must not be negative"},
		{"revet_after 0s", "  revet_after: 0s\n", "discover.revet_after: must be greater than 0"},
		{"negative retry_after", "  retry_after: -1h\n", "discover.retry_after: must be greater than 0"},
		{"days are no Go duration", "  revet_after: 90d\n", "discover.revet_after: "},
		{"unknown key (typo)", "  strong_pass: 5\n", "field strong_pass not found"},
	} {
		t.Run(test.name, func(t *testing.T) {
			configPath, prefilterPath := writeVetFiles(t, test.discoverKeys)
			_, err := loadVetConfig(configPath, prefilterPath)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) || !strings.Contains(err.Error(), configPath) {
				t.Errorf("err = %v, want %q and the file name in it", err, test.wantErr)
			}
		})
	}
}

// A deadline of 0 would expire every request at once.
func TestLoadVetConfig_DefaultDeadlines(t *testing.T) {
	configPath, prefilterPath := writeVetFiles(t, "")
	content, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	_, onlyDiscover, _ := strings.Cut(string(content), "discover:\n")
	if err := os.WriteFile(configPath, []byte("discover:\n"+onlyDiscover), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadVetConfig(configPath, prefilterPath)
	if err != nil {
		t.Fatalf("loadVetConfig: %v", err)
	}
	if cfg.FetchTimeout != poller.DefaultFetchTimeout || cfg.RequestTimeout != poller.DefaultFetchTimeout {
		t.Errorf("deadlines = %v, %v; want %v, the default of the poll", cfg.FetchTimeout, cfg.RequestTimeout, poller.DefaultFetchTimeout)
	}
}

// weak_needed is 3 by default, and the test file has 2 weak words.
func TestLoadVetConfig_WarnsWhenTheWeakListIsTooShort(t *testing.T) {
	for discoverKeys, wantWarning := range map[string]bool{"": true, "  weak_needed: 2\n": false} {
		logOutput := captureLog(t)
		configPath, prefilterPath := writeVetFiles(t, discoverKeys)
		if _, err := loadVetConfig(configPath, prefilterPath); err != nil {
			t.Fatalf("loadVetConfig: %v", err)
		}
		if got := strings.Contains(logOutput.String(), "the list weak has 2 words"); got != wantWarning {
			t.Errorf("with the keys %q: warned = %v, want %v; log: %s", discoverKeys, got, wantWarning, logOutput)
		}
	}
}

// The poll skips the pre-filter without its file. A vet cannot: every job of
// every place would count.
func TestLoadVetConfig_NeedsThePrefilterFile(t *testing.T) {
	configPath, _ := writeVetFiles(t, "")
	missingPath := filepath.Join(t.TempDir(), "prefilter.yaml")
	if _, err := loadVetConfig(configPath, missingPath); err == nil || !strings.Contains(err.Error(), missingPath) {
		t.Errorf("err = %v, want an error that names %s", err, missingPath)
	}
}

// defaultTestDiscoverConfig is the same for a whole run.
func defaultTestDiscoverConfig() discover.Config {
	return discover.Config{
		Vet:             defaultTestVetConfig(),
		RequestDelay:    5 * time.Second,
		RequestJitter:   2 * time.Second,
		MaxBoardsPerRun: 500,
		PollLock:        "data/poll.lock",
		PollWait:        30 * time.Second,
		MaxAddsPerDay:   15,
		MaxBacklog:      500,
		MaxAsksPerRun:   10,
	}
}

func TestLoadDiscoverConfig_Values(t *testing.T) {
	tests := []struct {
		name         string
		discoverKeys string
		change       func(cfg *discover.Config) // what differs from the defaults
	}{
		{"no key: the defaults", "", func(*discover.Config) {}},
		{"every key set", "  request_delay: 9s\n  request_jitter: 4s\n  max_boards_per_run: 7\n  poll_lock: /tmp/my.lock\n  poll_wait: 1m\n  strong_passes: 2\n  max_adds_per_day: 3\n  max_backlog: 40\n  max_asks_per_run: 6\n",
			func(cfg *discover.Config) {
				cfg.RequestDelay, cfg.RequestJitter, cfg.PollWait = 9*time.Second, 4*time.Second, time.Minute
				cfg.MaxBoardsPerRun, cfg.PollLock = 7, "/tmp/my.lock"
				cfg.Vet.Rules.StrongPasses = 2
				cfg.MaxAddsPerDay, cfg.MaxBacklog, cfg.MaxAsksPerRun = 3, 40, 6
			}},
		{"0 means none, not the default", "  request_delay: 0s\n  request_jitter: 0s\n  max_boards_per_run: 0\n  max_adds_per_day: 0\n  max_backlog: 0\n  max_asks_per_run: 0\n",
			func(cfg *discover.Config) {
				cfg.RequestDelay, cfg.RequestJitter, cfg.MaxBoardsPerRun = 0, 0, 0
				cfg.MaxAddsPerDay, cfg.MaxBacklog, cfg.MaxAsksPerRun = 0, 0, 0
			}},
		{"an empty poll_lock switches the check off", "  poll_lock: \"\"\n",
			func(cfg *discover.Config) { cfg.PollLock = "" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configPath, prefilterPath := writeVetFiles(t, test.discoverKeys)
			want := defaultTestDiscoverConfig()
			test.change(&want)

			cfg, err := loadDiscoverConfig(configPath, prefilterPath)
			if err != nil {
				t.Fatalf("loadDiscoverConfig: %v", err)
			}
			if !reflect.DeepEqual(cfg, want) {
				t.Errorf("cfg = %+v\nwant  %+v", cfg, want)
			}
		})
	}
}

func TestLoadDiscoverConfig_Mistakes(t *testing.T) {
	for _, test := range []struct{ name, discoverKeys, wantErr string }{
		{"negative request_delay", "  request_delay: -1s\n", "discover.request_delay: must not be negative"},
		{"request_jitter without a unit", "  request_jitter: 2\n", "discover.request_jitter: "},
		{"negative max_boards_per_run", "  max_boards_per_run: -1\n", "discover.max_boards_per_run: must not be negative"},
		{"negative max_adds_per_day", "  max_adds_per_day: -1\n", "discover.max_adds_per_day: must not be negative"},
		{"negative max_backlog", "  max_backlog: -1\n", "discover.max_backlog: must not be negative"},
		{"negative max_asks_per_run", "  max_asks_per_run: -1\n", "discover.max_asks_per_run: must not be negative"},
		// It would look at the lock without a pause.
		{"poll_wait 0s", "  poll_wait: 0s\n", "discover.poll_wait: must be greater than 0"},
		{"a mistake in a key of the vet", "  strong_passes: 0\n", "discover.strong_passes: must be greater than 0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			configPath, prefilterPath := writeVetFiles(t, test.discoverKeys)
			_, err := loadDiscoverConfig(configPath, prefilterPath)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) || !strings.Contains(err.Error(), configPath) {
				t.Errorf("err = %v, want %q and the file name in it", err, test.wantErr)
			}
		})
	}
}

// config.yaml shows each key of `discover` commented out, with its default.
func TestLoadDiscoverConfig_RepoFileShowsTheDefaults(t *testing.T) {
	repoConfig, err := os.ReadFile("../../config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, discoverBlock, found := strings.Cut(string(repoConfig), "\ndiscover:\n")
	if !found {
		t.Fatal("config.yaml has no block discover")
	}
	discoverBlock, _, _ = strings.Cut(discoverBlock, "\njsonld:\n")
	shownKeys := regexp.MustCompile(`(?m)^  # ([a-z_]+: \S+)$`).FindAllStringSubmatch(discoverBlock, -1)

	var keys, wordsKey string
	for _, shownKey := range shownKeys {
		if strings.HasPrefix(shownKey[1], "words: ") {
			wordsKey = shownKey[1]
			continue
		}
		keys += "  " + shownKey[1] + "\n"
	}
	if len(shownKeys) != 16 || wordsKey != "words: "+defaultVetWordsPath {
		t.Errorf("config.yaml shows %d keys of discover and %q, want 16 and the path %s", len(shownKeys), wordsKey, defaultVetWordsPath)
	}
	configPath, prefilterPath := writeVetFiles(t, keys)
	cfg, err := loadDiscoverConfig(configPath, prefilterPath)
	if err != nil {
		t.Fatalf("loadDiscoverConfig with the keys of config.yaml: %v", err)
	}
	if want := defaultTestDiscoverConfig(); !reflect.DeepEqual(cfg, want) {
		t.Errorf("the keys config.yaml shows give %+v\nthe defaults are %+v", cfg, want)
	}
	if resolver, err := loadResolver(configPath); err != nil || resolver.MaxRequests != board.DefaultResolveMaxRequests {
		t.Errorf("resolve_max_requests of config.yaml gives %d, %v; want %d", resolver.MaxRequests, err, board.DefaultResolveMaxRequests)
	}
}

func TestLoadVetWords_Mistakes(t *testing.T) {
	for _, test := range []struct{ name, content, wantErr string }{
		{"broken YAML", "title: [zorb]\nstrong: [zorbnet\n", "line 2: "},
		{"unknown key", "title: [zorb]\n\nstrongs: [zorbnet]\n", "line 3: field strongs not found"},
		{"a word instead of a list", "title: [zorb]\nweak: cluster\n", "line 2: cannot unmarshal"},
		{"empty file", "", "title, strong and weak are all empty"},
		{"three empty lists", "title: []\nstrong: []\nweak: []\n", "title, strong and weak are all empty"},
		{"only entries without a letter", "strong: [\"100\"]\n", "title, strong and weak are all empty"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "discover.yaml")
			if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := loadVetWords(path)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) || !strings.Contains(err.Error(), path) {
				t.Errorf("err = %v, want %q and the file name in it", err, test.wantErr)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "discover.yaml")
		_, err := loadVetWords(path)
		if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "docs/discover.example.yaml") {
			t.Errorf("err = %v, want it to name the file and the example", err)
		}
	})
}

// The example must load and have enough weak words for the default.
func TestLoadVetWords_TheExampleFileIsValid(t *testing.T) {
	words, err := loadVetWords("../../docs/discover.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(words.Title) == 0 || len(words.Strong) == 0 || len(words.Weak) < match.DefaultVetWeakNeeded {
		t.Errorf("words = %+v, want words in every list, at least %d weak ones", words, match.DefaultVetWeakNeeded)
	}
}
