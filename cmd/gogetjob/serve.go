package main

// `gogetjob serve`: the web UI (#42) and the taps on the buttons of the
// Telegram alerts (#73). The pages and the server are in internal/web, the
// tap receiver is in internal/telegram; this file reads the address, the
// Telegram variables and the stop signals, and builds the ATS clients for
// the check of a new board (#75). Rules:
// cmd/gogetjob/smoke_serve_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"gogetjob/internal/source"
	"gogetjob/internal/telegram"
	"gogetjob/internal/web"
)

// runServe answers requests on serve.addr and receives the Telegram taps
// until Ctrl-C or SIGTERM (which systemd sends). Then the open requests
// finish and it returns nil. A second signal kills the process at once.
//
// With neither Telegram variable set it only serves the pages; with one of
// them it does not start, as poll.
func runServe(db *sql.DB, configPath string) error {
	addr, err := loadServeAddr(configPath)
	if err != nil {
		return err
	}
	tapReceiver, err := telegram.NewTapReceiverFromEnv(db)
	if err != nil && !errors.Is(err, telegram.ErrNotConfigured) {
		return fmt.Errorf("serve: %w", err)
	}
	sources, requestDelay, err := initServeSources(configPath)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // after the first signal, the next one kills again

	listener, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	log.Printf("serve: listening on http://%s", listener.Addr())

	var receiving sync.WaitGroup
	if tapReceiver == nil {
		log.Printf("serve: no Telegram taps: %s and %s are not set", telegram.TokenEnv, telegram.ChatIDEnv)
	} else {
		log.Print("serve: receiving Telegram taps")
		receiving.Go(func() { tapReceiver.Run(ctx) })
	}

	err = web.Serve(ctx, listener, web.NewHandler(db, sources, requestDelay))
	stop() // also ends the receiver when the web server failed
	receiving.Wait()
	if err != nil {
		return err
	}
	log.Print("serve: stopped")
	return nil
}

// initServeSources builds the clients that check a new board on the page
// /companies, and returns the poll's pause between two requests. They send
// as the poll does, Workday through the Python worker. They need no
// pre-filter words: a check only counts the jobs of the whole board.
func initServeSources(configPath string) (sources map[string]source.Source, requestDelay time.Duration, err error) {
	pollCfg, maxBodyBytes, err := loadPollConfig(configPath)
	if err != nil {
		return nil, 0, err
	}
	workdayPython, err := loadWorkdayPython(configPath)
	if err != nil {
		return nil, 0, err
	}
	sources = initSources(nil, maxBodyBytes, nil, source.JSONLDConfig{})
	sendWorkdayThroughPython(sources, workdayPython, maxBodyBytes, nil)
	return sources, pollCfg.RequestDelay, nil
}
