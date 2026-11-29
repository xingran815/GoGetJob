package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"go.yaml.in/yaml/v3"

	"gogetjob/internal/match"
	"gogetjob/internal/poller"
)

// fileConfig is the layout of the YAML config file, e.g.
//
//	poll:
//	  workers: 3
//	  fetch_timeout: 8s
//	  max_body_mb: 20
//
// Every key is optional.
type fileConfig struct {
	Poll struct {
		Workers      int    `yaml:"workers"`
		FetchTimeout string `yaml:"fetch_timeout"` // a Go duration: "8s", "1m30s"
		MaxBodyMB    int64  `yaml:"max_body_mb"`   // 1 MB = 1<<20 bytes
	} `yaml:"poll"`
}

// loadPollConfig reads the poll settings from the YAML file at path, and
// the response size cap for the ATS clients (maxBodyBytes).
// A missing file or a missing key leaves that field at zero, so its
// default is used (poller.New, source.DefaultMaxBodyBytes). A file that
// exists but can't be read or parsed is an error: a typo should not be
// silently ignored.
func loadPollConfig(path string) (cfg poller.Config, maxBodyBytes int64, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, 0, nil // no file: all defaults
	}
	if err != nil {
		return cfg, 0, fmt.Errorf("read config %s: %w", path, err)
	}

	var fc fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a key not in fileConfig (a typo like "worker:") is an error
	// io.EOF means the file is empty or only comments: all defaults.
	if err := dec.Decode(&fc); err != nil && !errors.Is(err, io.EOF) {
		return cfg, 0, fmt.Errorf("parse config %s: %w", path, err)
	}

	cfg.Workers = fc.Poll.Workers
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

// loadPrefilter reads the pre-filter word lists from the YAML file at path
// (the private profile/prefilter.yaml). ok is false when the file does not
// exist: the caller then skips the pre-filter, so no job is judged with
// empty lists. A file that can't be read or parsed is an error.
func loadPrefilter(path string) (cfg match.PrefilterConfig, ok bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, false, nil
	}
	if err != nil {
		return cfg, false, fmt.Errorf("read prefilter %s: %w", path, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a typo like "title_denny:" is an error
	// io.EOF means the file is empty or only comments: empty lists.
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return cfg, false, fmt.Errorf("parse prefilter %s: %w", path, err)
	}
	return cfg, true, nil
}
