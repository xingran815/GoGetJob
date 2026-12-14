package main

// `gogetjob notify -job N`: the debug run of the notify stage (#59). The
// work is match.RunNotifyDebug; this file reads the flag and the config.
// Rules: cmd/gogetjob/notify_test.go.

import (
	"context"
	"database/sql"
	"io"

	"gogetjob/internal/match"
	"gogetjob/internal/telegram"
)

// parseNotifyFlags reads the flags after `notify` and returns the job id
// (parseJobFlag).
func parseNotifyFlags(args []string) (jobID int64, err error) {
	return parseJobFlag("notify", "id of the job whose alert to show (jobs.id), whatever its state; nothing is sent", args)
}

// runNotifyDebug is `gogetjob notify -job N`: it prints the alert job
// jobID would get, from its newest scores row, with notify.base_url from
// the config. It builds no sender, so it needs no Telegram variables and
// cannot send.
func runNotifyDebug(ctx context.Context, db *sql.DB, configPath string, jobID int64, out io.Writer) error {
	notifyCfg, err := loadNotifyConfig(configPath)
	if err != nil {
		return err
	}
	return match.RunNotifyDebug(ctx, db, jobID, notifyCfg.BaseURL, telegram.FormatAlert, out)
}
