package main

// `gogetjob notify -job N`: the debug run of the notify stage (#59). The
// work is match.RunNotifyDebug; this file reads the flag and the config.
// Rules: cmd/gogetjob/notify_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"

	"gogetjob/internal/match"
	"gogetjob/internal/telegram"
)

// parseNotifyFlags reads the flags after `notify` and returns the job id.
// A missing or bad -job, or an argument that is not a flag (`notify 12`
// instead of `notify -job 12`), is an error.
func parseNotifyFlags(args []string) (jobID int64, err error) {
	notifyFlags := flag.NewFlagSet("notify", flag.ContinueOnError)
	jobFlag := notifyFlags.Int64("job", 0, "id of the job whose alert to show (jobs.id), whatever its state; nothing is sent")
	if err := notifyFlags.Parse(args); err != nil {
		return 0, err
	}
	if notifyFlags.NArg() > 0 {
		return 0, fmt.Errorf("notify: unexpected argument %q: use -job N", notifyFlags.Arg(0))
	}
	if *jobFlag <= 0 {
		return 0, errors.New("notify: -job N is required, N is a job id (jobs.id)")
	}
	return *jobFlag, nil
}

// runNotifyDebug is `gogetjob notify -job N`: it prints the alert of job
// jobID alone (without its other cities, #68), from its newest scores row,
// with notify.top_overall and notify.base_url from the config. It builds no
// sender, so it needs no Telegram variables and cannot send.
func runNotifyDebug(ctx context.Context, db *sql.DB, configPath string, jobID int64, out io.Writer) error {
	notifyCfg, err := loadNotifyConfig(configPath)
	if err != nil {
		return err
	}
	return match.RunNotifyDebug(ctx, db, jobID, notifyCfg, telegram.DescribeAlert, out)
}
