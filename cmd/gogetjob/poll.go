package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/poller"
)

// errSavesFailed marks a poll run that finished, but could not save every
// company. Test for it with errors.Is.
var errSavesFailed = errors.New("poll finished, but not everything was saved")

// pollStage is one stage of a poll run. The values are the names of the
// -stages flag.
type pollStage string

const (
	stageFetch     pollStage = "fetch"     // (boards) -> new
	stagePrefilter pollStage = "prefilter" // new -> kept
	stageDetail    pollStage = "detail"    // kept -> detailed
	stageScore     pollStage = "score"     // detailed -> scored
	stageNotify    pollStage = "notify"    // scored -> notified
)

// allStages are the stages of a poll run, in pipeline order.
var allStages = []pollStage{stageFetch, stagePrefilter, stageDetail, stageScore, stageNotify}

// allStageNames is allStages for the -stages flag and its errors:
// "fetch,prefilter,detail,score,notify".
var allStageNames = joinStages(allStages)

// parseStages reads the -stages flag, a comma-separated list such as
// "notify,score", and returns the chosen stages in pipeline order (here
// score, notify). An unknown name or an empty list is an error that lists
// the names.
func parseStages(list string) ([]pollStage, error) {
	if strings.TrimSpace(list) == "" {
		return nil, fmt.Errorf("poll: empty -stages: choose from %s", allStageNames)
	}
	isChosen := map[pollStage]bool{}
	for name := range strings.SplitSeq(list, ",") {
		stage := pollStage(strings.TrimSpace(name))
		if !slices.Contains(allStages, stage) {
			return nil, fmt.Errorf("poll: unknown stage %q in -stages %q: choose from %s", stage, list, allStageNames)
		}
		isChosen[stage] = true
	}

	var chosen []pollStage
	for _, stage := range allStages {
		if isChosen[stage] {
			chosen = append(chosen, stage)
		}
	}
	return chosen, nil
}

// describeStages is the first log line of a poll run:
// "poll: stages=detail,score,notify skipped=fetch,prefilter".
func describeStages(stages []pollStage) string {
	var skipped []pollStage
	for _, stage := range allStages {
		if !slices.Contains(stages, stage) {
			skipped = append(skipped, stage)
		}
	}
	skippedNames := joinStages(skipped)
	if skippedNames == "" {
		skippedNames = "none"
	}
	return fmt.Sprintf("poll: stages=%s skipped=%s", joinStages(stages), skippedNames)
}

// joinStages joins the names of stages with commas: "score,notify".
func joinStages(stages []pollStage) string {
	names := make([]string, len(stages))
	for i, stage := range stages {
		names[i] = string(stage)
	}
	return strings.Join(names, ",")
}

// needsWordLists reports whether one of stages reads the pre-filter word
// lists: prefilter, detail (the drop rules) or score (the boost words).
func needsWordLists(stages []pollStage) bool {
	return slices.Contains(stages, stagePrefilter) || slices.Contains(stages, stageDetail) || slices.Contains(stages, stageScore)
}

// needsSources reports whether one of stages sends requests to job
// boards: fetch (the lists) or detail (the descriptions).
func needsSources(stages []pollStage) bool {
	return slices.Contains(stages, stageFetch) || slices.Contains(stages, stageDetail)
}

// runPoll is one poll run of the chosen stages, in pipeline order; no
// stages given means all five (allStages). stages is variadic so that
// callers that run all five need not name them. Every stage finds its
// work in the database (the jobs waiting in its input state), so any set
// works.
//
//  1. load the pre-filter word lists, if a chosen stage needs them (a
//     broken or empty file stops the run here, before any fetch)
//  2. fetch: fetch and save every company
//  3. prefilter: pre-filter the jobs in state 'new'
//  4. detail: the jobs in state 'kept' get their description
//  5. score: the jobs in state 'detailed' get their scores
//  6. notify: the good jobs in state 'scored' get their alert
//
// Steps 3 to 6 also run when an earlier step failed: step 3 when step 2
// could not save some companies (the others are saved and should not
// wait), step 4 when step 3 failed or was skipped (jobs kept by an earlier
// run may still be waiting), step 5 when step 4 failed (the same for jobs
// detailed by an earlier run), step 6 when step 5 failed (the same for
// jobs scored by an earlier run). All errors are returned together. An error
// from step 2 wraps errSavesFailed, names the failed saves and says what
// to decide. A missing word list file skips step 3; that is not an error.
//
// detailCfg.Sources are the same clients the poller fetches with.
// scoreCfg.Scorer nil means ANTHROPIC_API_KEY is not set: step 5 logs one line.
// notifyCfg.Sender nil means there is no sender yet: step 6 logs one line.
func runPoll(ctx context.Context, db *sql.DB, companyPoller *poller.Poller, prefilterPath string, detailCfg match.DetailConfig, scoreCfg match.ScoreConfig, notifyCfg match.NotifyConfig, stages ...pollStage) error {
	if len(stages) == 0 {
		stages = allStages
	}

	var prefilterCfg match.PrefilterConfig
	prefilterFound := false
	if needsWordLists(stages) {
		var err error
		prefilterCfg, prefilterFound, err = loadPrefilter(prefilterPath)
		if err != nil {
			return err
		}
	}
	if prefilterFound {
		// The detail stage judges a new employment type or location.
		detailCfg.EmploymentTypeDrop = prefilterCfg.EmploymentTypeDrop
		detailCfg.Location = prefilterCfg.Location
		scoreCfg.BoostWords = prefilterCfg.Boost // the scoring order (#40)
	}

	var savesErr, prefilterErr, detailErr, scoreErr, notifyErr error
	if slices.Contains(stages, stageFetch) {
		savesErr = fetchAndSave(ctx, companyPoller)
	}
	if slices.Contains(stages, stagePrefilter) {
		prefilterErr = runPrefilterIfFound(ctx, db, prefilterCfg, prefilterFound, prefilterPath)
	}
	if slices.Contains(stages, stageDetail) {
		detailErr = match.RunDetail(ctx, db, detailCfg, time.Now())
	}
	if slices.Contains(stages, stageScore) {
		scoreErr = match.RunScore(ctx, db, scoreCfg, time.Now())
	}
	if slices.Contains(stages, stageNotify) {
		notifyErr = match.RunNotify(ctx, db, notifyCfg, time.Now())
	}
	return errors.Join(savesErr, prefilterErr, detailErr, scoreErr, notifyErr) // nil when all five are nil
}

// fetchAndSave fetches and saves every company. Its error wraps
// errSavesFailed and says what to decide.
func fetchAndSave(ctx context.Context, companyPoller *poller.Poller) error {
	savesErr := companyPoller.Run(ctx)
	if savesErr == nil {
		return nil
	}
	return fmt.Errorf("%w; nothing is lost, the next run tries again; "+
		"decision needed: fix the cause, or skip the company (gogetjob company deactivate <id>):\n%w",
		errSavesFailed, savesErr)
}

// runPrefilterIfFound pre-filters the jobs in state 'new'. Without the word
// list file every job would be kept, so it skips the stage: the jobs wait
// in state 'new' until the file is there.
func runPrefilterIfFound(ctx context.Context, db *sql.DB, prefilterCfg match.PrefilterConfig, prefilterFound bool, prefilterPath string) error {
	if !prefilterFound {
		log.Printf("match: prefilter skipped: %s not found", prefilterPath)
		return nil
	}
	return match.RunPrefilter(ctx, db, prefilterCfg, time.Now())
}
