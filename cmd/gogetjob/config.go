package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"go.yaml.in/yaml/v3"

	"gogetjob/internal/poller"
)

// fileConfig is the layout of the YAML config file, e.g.
//
//	poll:
//	  workers: 3
//	  fetch_timeout: 8s
//
// Every key is optional.
type fileConfig struct {
	Poll struct {
		Workers      int    `yaml:"workers"`
		FetchTimeout string `yaml:"fetch_timeout"` // a Go duration: "8s", "1m30s"
	} `yaml:"poll"`
}

// loadPollConfig reads the poll settings from the YAML file at path.
// A missing file or a missing key leaves that field at zero, so
// poller.New uses its default. A file that exists but can't be read or
// parsed is an error: a typo should not be silently ignored.
func loadPollConfig(path string) (poller.Config, error) {
	var cfg poller.Config

	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil // no file: all defaults
	}
	if err != nil {
		return cfg, fmt.Errorf("read config %s: %w", path, err)
	}

	var fc fileConfig
	if err := yaml.Unmarshal(data, &fc); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}

	cfg.Workers = fc.Poll.Workers
	if fc.Poll.FetchTimeout != "" {
		d, err := time.ParseDuration(fc.Poll.FetchTimeout)
		if err != nil {
			return cfg, fmt.Errorf("config %s: poll.fetch_timeout: %w", path, err)
		}
		cfg.FetchTimeout = d
	}
	return cfg, nil
}
