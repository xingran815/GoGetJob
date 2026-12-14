package main

// `gogetjob score -job N`: the debug run of the scoring stage (#58). The
// work is match.RunScoreDebug; this file reads the flag and builds the
// scorer. Rules: cmd/gogetjob/score_test.go.

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"gogetjob/internal/match"
)

// parseScoreFlags reads the flags after `score` and returns the job id
// (parseJobFlag).
func parseScoreFlags(args []string) (jobID int64, err error) {
	return parseJobFlag("score", "id of the job to send to the model now (jobs.id), whatever its state", args)
}

// parseJobFlag reads the one flag of a debug run, -job N, after
// subcommand (`score`, `notify`), and returns the job id. jobUsage is the
// flag's help text. A missing or bad -job, or an argument that is not a
// flag (`score 12` instead of `score -job 12`), is an error.
func parseJobFlag(subcommand, jobUsage string, args []string) (jobID int64, err error) {
	jobFlags := flag.NewFlagSet(subcommand, flag.ContinueOnError)
	jobFlag := jobFlags.Int64("job", 0, jobUsage)
	if err := jobFlags.Parse(args); err != nil {
		return 0, err
	}
	if jobFlags.NArg() > 0 {
		return 0, fmt.Errorf("%s: unexpected argument %q: use -job N", subcommand, jobFlags.Arg(0))
	}
	if *jobFlag <= 0 {
		return 0, fmt.Errorf("%s: -job N is required, N is a job id (jobs.id)", subcommand)
	}
	return *jobFlag, nil
}

// runScoreDebug is `gogetjob score -job N`: it builds the debug scorer
// from score.model, score.effort and the profile, and sends job jobID once
// (match.RunScoreDebug), printing to out. The API key is required: without
// it there is nothing to debug.
func runScoreDebug(ctx context.Context, db *sql.DB, configPath, profilePath string, jobID int64, out io.Writer) error {
	if os.Getenv(apiKeyVariable) == "" {
		return fmt.Errorf("score: %s is not set: the debug run calls the API", apiKeyVariable)
	}
	scoreCfg, err := loadScoreConfig(configPath)
	if err != nil {
		return err
	}
	model, effort, err := loadScoreModel(configPath)
	if err != nil {
		return err
	}
	scoreCfg.Scorer, err = match.NewAnthropicDebugScorer(model, effort, profilePath)
	if err != nil {
		return err
	}
	return match.RunScoreDebug(ctx, db, scoreCfg, jobID, time.Now(), out)
}
