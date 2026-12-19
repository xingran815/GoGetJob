package main

// `gogetjob serve`: the web UI (#42) and the taps on the buttons of the
// Telegram alerts (#73). The pages and the server are in internal/web, the
// tap receiver is in internal/telegram; this file reads the address, the
// Telegram variables and the stop signals, and builds the ATS clients for
// the check of a new board (#75). Rules:
// cmd/gogetjob/smoke_serve_test.go.

import (
	"cmp"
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

	"gogetjob/internal/board"
	"gogetjob/internal/poller"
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
	boardReader, err := initBoardReader(configPath)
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

	err = web.Serve(ctx, listener, web.NewHandler(db, boardReader))
	stop() // also ends the receiver when the web server failed
	receiving.Wait()
	if err != nil {
		return err
	}
	log.Print("serve: stopped")
	return nil
}

// initBoardReader builds what checks a new board on the page /companies. It
// sends as the poll does: same pause, same deadline, Workday through the
// Python worker. It needs no pre-filter words: a check only counts the jobs
// of the whole board.
func initBoardReader(configPath string) (board.Reader, error) {
	pollCfg, maxBodyBytes, err := loadPollConfig(configPath)
	if err != nil {
		return board.Reader{}, err
	}
	workdayPython, err := loadWorkdayPython(configPath)
	if err != nil {
		return board.Reader{}, err
	}
	sources := initSources(nil, maxBodyBytes, nil, source.JSONLDConfig{})
	sendWorkdayThroughPython(sources, workdayPython, maxBodyBytes, nil)
	return board.Reader{
		Sources:      sources,
		Pacer:        source.NewRequestPacer(pollCfg.RequestDelay),
		FetchTimeout: cmp.Or(pollCfg.FetchTimeout, poller.DefaultFetchTimeout),
	}, nil
}
