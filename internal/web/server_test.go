package web

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
)

// The stop comes while a request is open: the request still gets its whole
// answer, and only then Serve returns, without an error.
func TestServe_StopLetsTheOpenRequestFinish(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	requestIsOpen, mayAnswer := make(chan struct{}), make(chan struct{})
	slowHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestIsOpen)
		<-mayAnswer
		io.WriteString(w, "whole answer")
	})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, listener, slowHandler) }()

	answered := make(chan string, 1)
	go func() {
		answer, err := http.Get("http://" + listener.Addr().String())
		if err != nil {
			answered <- err.Error()
			return
		}
		defer answer.Body.Close()
		body, _ := io.ReadAll(answer.Body)
		answered <- string(body)
	}()

	<-requestIsOpen
	stop()
	// The listener closes first: once a new connection is refused, the stop
	// has begun and the request is still open.
	for {
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			break
		}
		conn.Close()
	}
	select {
	case err := <-served:
		t.Fatalf("Serve returned (%v) while a request was open", err)
	default:
	}
	close(mayAnswer)

	if got := <-answered; got != "whole answer" {
		t.Errorf("the open request got %q, want the whole answer", got)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve after a stop: %v, want nil", err)
	}
}
