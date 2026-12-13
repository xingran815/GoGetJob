package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/poller"
)

// errSavesFailed marks a poll run that finished, but could not save every
// company. Test for it with errors.Is.
var errSavesFailed = errors.New("poll finished, but not everything was saved")

// runPoll is one poll run, in six steps:
//
//  1. load the pre-filter word lists (a broken or empty file stops the
//     run here, before any fetch)
//  2. fetch and save every company
//  3. pre-filter the jobs in state 'new'
//  4. detail stage: the jobs in state 'kept' get their description
//  5. scoring stage: the jobs in state 'detailed' get their scores
//  6. notify stage: the good jobs in state 'scored' get their alert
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
func runPoll(ctx context.Context, db *sql.DB, companyPoller *poller.Poller, prefilterPath string, detailCfg match.DetailConfig, scoreCfg match.ScoreConfig, notifyCfg match.NotifyConfig) error {
	prefilterCfg, prefilterFound, err := loadPrefilter(prefilterPath)
	if err != nil {
		return err
	}

	savesErr := companyPoller.Run(ctx)
	if savesErr != nil {
		savesErr = fmt.Errorf("%w; nothing is lost, the next run tries again; "+
			"decision needed: fix the cause, or skip the company (set companies.active = 0):\n%w",
			errSavesFailed, savesErr)
	}

	var prefilterErr error
	if prefilterFound {
		// The detail stage judges a new employment type or location.
		detailCfg.EmploymentTypeDrop = prefilterCfg.EmploymentTypeDrop
		detailCfg.Location = prefilterCfg.Location
		scoreCfg.BoostWords = prefilterCfg.Boost // the scoring order (#40)
		prefilterErr = match.RunPrefilter(ctx, db, prefilterCfg, time.Now())
	} else {
		// Without word lists every job would be kept, so skip the stage:
		// the jobs wait in state 'new' until the file is there.
		log.Printf("match: prefilter skipped: %s not found", prefilterPath)
	}

	detailErr := match.RunDetail(ctx, db, detailCfg, time.Now())
	scoreErr := match.RunScore(ctx, db, scoreCfg, time.Now())
	notifyErr := match.RunNotify(ctx, db, notifyCfg, time.Now())

	return errors.Join(savesErr, prefilterErr, detailErr, scoreErr, notifyErr) // nil when all five are nil
}
