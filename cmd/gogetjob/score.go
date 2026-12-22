package main

// `gogetjob score -job N[,N...]`: the debug run of the scoring stage (#58,
// #64). The work is match.RunScoreDebug; this file reads the flag and
// builds the scorer. Rules: cmd/gogetjob/score_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"gogetjob/internal/match"
)

// parseScoreFlags reads the flags after `score` and returns the job ids of
// -job (parseJobIDs). An argument that is not a flag (`score 12` instead of
// `score -job 12`) is an error.
func parseScoreFlags(args []string) (jobIDs []int64, err error) {
	scoreFlags := flag.NewFlagSet("score", flag.ContinueOnError)
	jobFlag := scoreFlags.String("job", "", "comma-separated ids of the jobs to send to the model now (jobs.id), whatever their state; one relevance check and one scoring call each")
	if err := scoreFlags.Parse(args); err != nil {
		return nil, err
	}
	if scoreFlags.NArg() > 0 {
		return nil, fmt.Errorf("score: unexpected argument %q: use -job N or -job N,N,N", scoreFlags.Arg(0))
	}
	return parseJobIDs(*jobFlag)
}

// parseJobIDs reads a comma-separated list of job ids, in the typed order.
// An id typed twice stays twice: `-job 12,12` asks for two calls. One entry
// that is not a job id makes the whole list an error.
func parseJobIDs(list string) ([]int64, error) {
	if strings.TrimSpace(list) == "" {
		return nil, errors.New("score: -job N or -job N,N,N is required, N is a job id (jobs.id)")
	}
	var jobIDs []int64
	for entry := range strings.SplitSeq(list, ",") {
		jobID, err := strconv.ParseInt(strings.TrimSpace(entry), 10, 64)
		if err != nil || jobID <= 0 {
			return nil, fmt.Errorf("score: %q in -job %q is not a job id (jobs.id): use -job N or -job N,N,N", entry, list)
		}
		jobIDs = append(jobIDs, jobID)
	}
	return jobIDs, nil
}

// runScoreDebug is `gogetjob score -job N[,N...]`: it builds the debug
// scorer from score.model, score.effort and the profile, and the relevance
// checker as poll does, and sends each job of jobIDs once to both
// (match.RunScoreDebug), printing to out. The API key is required: without
// it there is nothing to debug.
func runScoreDebug(ctx context.Context, db *sql.DB, configPath, scoreProfilePath, relevanceProfilePath string, jobIDs []int64, out io.Writer) error {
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
	scoreCfg.Scorer, err = match.NewAnthropicDebugScorer(model, effort, scoreProfilePath)
	if err != nil {
		return err
	}
	scoreCfg.Relevance.Checker, scoreCfg.Relevance.Places, err = buildRelevanceChecker(configPath, relevanceProfilePath)
	if err != nil {
		return err
	}
	return match.RunScoreDebug(ctx, db, scoreCfg, jobIDs, time.Now(), out)
}
