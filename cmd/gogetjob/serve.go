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
	"os"
	"os/signal"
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // after the first signal, the next one kills again

	listener, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	log.Printf("serve: listening on http://%s", listener.Addr())
	if err := web.Serve(ctx, listener, web.NewHandler(db)); err != nil {
		return err
	}
	log.Print("serve: stopped")
	return nil
}
