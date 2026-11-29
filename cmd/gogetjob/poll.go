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

// runPoll is one poll run, in three steps:
//
//  1. load the pre-filter word lists (a broken or empty file stops the
//     run here, before any fetch)
//  2. fetch and save every company
//  3. pre-filter the jobs in state 'new'
//
// Step 3 also runs when step 2 could not save some companies: the others
// are saved and should not wait. In that case runPoll returns an error
// that wraps errSavesFailed, names the failed saves and says what to
// decide. If step 3 fails too, both errors are returned together.
// A missing word list file skips step 3; that is not an error.
func runPoll(ctx context.Context, db *sql.DB, companyPoller *poller.Poller, prefilterPath string) error {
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

	if prefilterFound {
		if err := match.RunPrefilter(ctx, db, prefilterCfg, time.Now()); err != nil {
			return errors.Join(savesErr, err)
		}
	} else {
		// Without word lists every job would be kept, so skip the stage:
		// the jobs wait in state 'new' until the file is there.
		log.Printf("match: prefilter skipped: %s not found", prefilterPath)
	}

	return savesErr // nil when every company was saved
}
