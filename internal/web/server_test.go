package web

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"gogetjob/internal/board"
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

// TestHandler_AnswersOnlyAllowedHosts: the web UI has no login, so a
// page is shown only to a request whose Host header is one of the names the
// owner configured. Any other name is refused with 421, so a website that
// points its own name at the server's address (DNS rebinding) reads nothing.
func TestHandler_AnswersOnlyAllowedHosts(t *testing.T) {
	allowedHosts := []string{"gogetjob.example.test:8080", "100.64.0.7:8080"} // made up
	handler := NewHandler(nil, allowedHosts, board.Reader{})                  // no DB: /static/style.css needs none

	tests := []struct {
		name       string
		host       string
		wantStatus int
	}{
		// --- shown ---
		{name: "name of notify.base_url", host: "gogetjob.example.test:8080", wantStatus: http.StatusOK},
		{name: "address of serve.addr", host: "100.64.0.7:8080", wantStatus: http.StatusOK},
		{name: "upper case is the same name", host: "GoGetJob.Example.Test:8080", wantStatus: http.StatusOK},
		// --- refused ---
		{name: "a website's own name (DNS rebinding)", host: "attacker.example.test:8080", wantStatus: http.StatusMisdirectedRequest},
		{name: "allowed name on another port", host: "gogetjob.example.test:9090", wantStatus: http.StatusMisdirectedRequest},
		{name: "allowed name without its port", host: "gogetjob.example.test", wantStatus: http.StatusMisdirectedRequest},
		{name: "allowed name with a trailing dot", host: "gogetjob.example.test.:8080", wantStatus: http.StatusMisdirectedRequest},
		{name: "no Host header", host: "", wantStatus: http.StatusMisdirectedRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/static/style.css", nil)
			request.Host = test.host
			answer := httptest.NewRecorder()
			handler.ServeHTTP(answer, request)
			if answer.Code != test.wantStatus {
				t.Errorf("Host %q: status = %d, want %d", test.host, answer.Code, test.wantStatus)
			}
		})
	}
}
