package main

// `gogetjob serve`: the web UI (#42) and the taps on the buttons of the
// Telegram alerts (#73). The pages and the server are in internal/web, the
// tap receiver is in internal/telegram; this file reads the address, the
// Telegram variables and the stop signals, and builds the ATS clients for
// the check of a new board (#75) and names the files of the page /profile
// (#76). Rules:
// cmd/gogetjob/smoke_serve_test.go.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"gogetjob/internal/board"
	"gogetjob/internal/match"
	"gogetjob/internal/poller"
	"gogetjob/internal/settings"
	"gogetjob/internal/source"
	"gogetjob/internal/telegram"
	"gogetjob/internal/web"
)

// runServe answers requests on serve.addr and receives the Telegram taps
// until Ctrl-C or SIGTERM (which systemd sends). Then the open requests
// finish and it returns nil. A second signal kills the process at once.
//
// With neither Telegram variable set it only serves the pages; with one of
// them it does not start, as poll. profileFiles are what the page /profile
// changes; its OwnHostName comes from notify.base_url here.
func runServe(db *sql.DB, configPath string, profileFiles web.ProfileFiles) error {
	addr, err := loadServeAddr(configPath)
	if err != nil {
		return err
	}
	notifyCfg, err := loadNotifyConfig(configPath) // for base_url: the name the alerts' links use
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
	fc, err := readFileConfig(configPath)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	// Not loadNotifyConfig: a wrong alert line must not stop the page that shows it.
	if baseURL, err := url.Parse(strings.TrimSpace(fc.Notify.BaseURL)); err == nil {
		profileFiles.OwnHostName = baseURL.Hostname()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // after the first signal, the next one kills again

	listener, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	hosts := allowedHosts(listener.Addr().(*net.TCPAddr), notifyCfg.BaseURL)
	log.Printf("serve: listening on http://%s", listener.Addr()) // the first line: smoke_serve_test.go reads the address from it
	log.Printf("serve: answers hosts=%s", strings.Join(hosts, ","))

	var receiving sync.WaitGroup
	if tapReceiver == nil {
		log.Printf("serve: no Telegram taps: %s and %s are not set", telegram.TokenEnv, telegram.ChatIDEnv)
	} else {
		log.Print("serve: receiving Telegram taps")
		receiving.Go(func() { tapReceiver.Run(ctx) })
	}

	err = web.Serve(ctx, listener, web.NewHandler(db, hosts, boardReader, profileFiles))
	stop() // also ends the receiver when the web server failed
	receiving.Wait()
	if err != nil {
		return err
	}
	log.Print("serve: stopped")
	return nil
}

// allowedHosts returns the Host headers serve answers: the names a browser
// sends when it opens the page through listenAddr or baseURL (notify.base_url,
// "" = not set). Rules: TestAllowedHosts in serve_test.go.
//
//	listenAddr 127.0.0.1:8080             → "127.0.0.1:8080", "localhost:8080"
//	baseURL    http://gogetjob.example.test:8080 → "gogetjob.example.test:8080"
//	baseURL    https://gogetjob.example.test     → "gogetjob.example.test"
func allowedHosts(listenAddr *net.TCPAddr, baseURL string) []string {
	// 1. serve.addr, as the listener reports it: port 0 is a real port by now.
	hosts := []string{listenAddr.String()}
	if listenAddr.IP.IsLoopback() {
		hosts = append(hosts, net.JoinHostPort("localhost", strconv.Itoa(listenAddr.Port)))
	}

	// 2. notify.base_url, checked by loadNotifyConfig. A browser leaves out
	// the scheme's own port: http://name:80 sends "name".
	parsed, err := url.Parse(baseURL)
	if baseURL == "" || err != nil {
		return hosts
	}
	hosts = append(hosts, parsed.Host)
	if (parsed.Scheme == "http" && parsed.Port() == "80") || (parsed.Scheme == "https" && parsed.Port() == "443") {
		hosts = append(hosts, parsed.Hostname())
	}
	return hosts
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

// versionsFolder holds the old versions of the profile files. It is next to
// the database, because that folder is git-ignored and stays on the machine.
const versionsFolder = "versions"

// newProfileFiles names the files that the page /profile changes: the ones
// the poll reads, with the poll's own readers. Each has a folder for its old
// versions, e.g. data/versions/word-lists/.
func newProfileFiles(dbPath, configPath, prefilterPath, scoreProfilePath string) web.ProfileFiles {
	versionsDir := filepath.Join(filepath.Dir(dbPath), versionsFolder)
	return web.ProfileFiles{
		ScoreProfile: settings.NewFile(scoreProfilePath, filepath.Join(versionsDir, "score-profile")),
		WordLists:    settings.NewFile(prefilterPath, filepath.Join(versionsDir, "word-lists")),
		Config:       settings.NewFile(configPath, filepath.Join(versionsDir, "config")),
		ParseWordLists: func(text string) (match.PrefilterConfig, error) {
			return parsePrefilter(prefilterPath, []byte(text))
		},
		ParseNotify: func(configText string) (match.NotifyConfig, error) {
			fc, err := parseFileConfig(configPath, []byte(configText))
			if err != nil {
				return match.NotifyConfig{}, err
			}
			return fc.notifyConfig(configPath)
		},
	}
}
