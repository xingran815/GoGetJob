package main

// `gogetjob serve`: the web UI (#42). The pages and the server are in
// internal/web; this file reads the address and the stop signals. Rules:
// cmd/gogetjob/smoke_serve_test.go.

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"gogetjob/internal/web"
)

// runServe answers requests on serve.addr until Ctrl-C or SIGTERM (which
// systemd sends). Then the open requests finish and it returns nil. A
// second signal kills the process at once.
func runServe(db *sql.DB, configPath string) error {
	addr, err := loadServeAddr(configPath)
	if err != nil {
		return err
	}
	notifyCfg, err := loadNotifyConfig(configPath) // for base_url: the name the alerts' links use
	if err != nil {
		return err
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
	if err := web.Serve(ctx, listener, web.NewHandler(db, hosts)); err != nil {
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
