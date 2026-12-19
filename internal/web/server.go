// Package web is the web UI behind `gogetjob serve`. NewHandler answers the
// requests; Serve runs it until it is told to stop. Of the database it
// changes only the feedback table (issue #73), the progress of a job
// (issue #72) and the company list (issue #75). It also changes the files of
// the owner's profile (issue #76).
//
//	GET /jobs/{id}             one job with its newest score (job_page.go)
//	POST /jobs/{id}/feedback   like or dislike (feedback.go)
//	POST /jobs/{id}/progress   applied, interviewing, ... (progress.go)
//	GET /companies             the company list (companies_page.go)
//	POST /companies/checks     read a new board once (company_add.go)
//	POST /companies            save it (company_add.go)
//	POST /companies/{id}/deactivate, /activate   switch it off or on
//	GET /profile               scoring profile, word lists, alert line (profile_page.go)
//	POST /profile/{part}/preview   what a change would do (profile_preview.go)
//	POST /profile/{part}/edit      back to the form with the same text
//	POST /profile/{part}           save what was previewed
//	GET /static/style.css      the CSS of every page
//
// A page is one file in templates/ that defines "title" and "main";
// templates/layout.html is the frame around both. Text from a job or the
// model is hostile: html/template escapes it, so never use template.HTML.
//
// There is no login. Only the tailnet reaches the server, and a request is
// answered only when its Host header is a name the owner configured
// (onlyAllowedHosts), so no website can read a page through DNS rebinding.
package web

import (
	"bytes"
	"context"
	"database/sql"
	"embed"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"gogetjob/internal/board"
)

// Limits of the server. stopTimeout is longer than writeTimeout, so a
// request that is open at the stop can finish.
const (
	readTimeout  = 10 * time.Second // to read one request
	writeTimeout = 20 * time.Second // to answer it; a busy database waits up to 5 s (store.Open)
	idleTimeout  = 2 * time.Minute  // a connection without a request
	stopTimeout  = 30 * time.Second // for the open requests after the stop
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static/style.css
var staticFiles embed.FS

// NewHandler returns the handler for every address of the web UI. Each
// address it does not know is a 404. allowedHosts are the Host headers it
// answers, e.g. "100.64.0.7:8080"; every other one gets 421. A form that
// another site sends is refused with 403: the web UI has no login, so a
// page open in the owner's browser could otherwise answer for him.
//
// boardReader is for the check of a new board, profileFiles for the page
// /profile.
func NewHandler(db *sql.DB, allowedHosts []string, boardReader board.Reader, profileFiles ProfileFiles) http.Handler {
	checker := &boardChecker{reader: boardReader}
	mux := http.NewServeMux()
	mux.Handle("GET /jobs/{id}", jobPageHandler{db: db})
	mux.Handle("POST /jobs/{id}/feedback", feedbackHandler{db: db})
	mux.Handle("POST /jobs/{id}/progress", progressHandler{db: db})
	mux.Handle("GET /companies", companiesPageHandler{db: db, checker: checker})
	mux.Handle("POST /companies/checks", checkCompanyHandler{db: db, checker: checker})
	mux.Handle("POST /companies", saveCompanyHandler{db: db, checker: checker})
	mux.Handle("POST /companies/{id}/deactivate", companySwitchHandler{db: db})
	mux.Handle("POST /companies/{id}/activate", companySwitchHandler{db: db, activate: true})
	profilePages := newProfileHandler(db, profileFiles)
	mux.Handle("/profile", profilePages)
	mux.Handle("/profile/", profilePages)
	mux.HandleFunc("GET /static/style.css", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, staticFiles, "static/style.css")
	})
	return onlyAllowedHosts(allowedHosts, http.NewCrossOriginProtection().Handler(mux))
}

// onlyAllowedHosts passes a request on to next only when its Host header is
// one of allowedHosts, ignoring case. Any other one gets 421 Misdirected
// Request. Rules: TestHandler_AnswersOnlyAllowedHosts in server_test.go.
//
// Why: a website can point its own name at this server's address (DNS
// rebinding). The browser then lets the website's script read our pages,
// but every request carries the website's name as Host, so it gets 421.
func onlyAllowedHosts(allowedHosts []string, next http.Handler) http.Handler {
	isAllowed := make(map[string]bool, len(allowedHosts))
	for _, host := range allowedHosts {
		isAllowed[strings.ToLower(host)] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAllowed[strings.ToLower(r.Host)] {
			log.Printf("web: refused host=%q path=%q: not serve.addr or the host of notify.base_url", r.Host, r.URL.Path)
			http.Error(w, "unknown host name: open the page through the address of serve.addr or notify.base_url",
				http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Serve answers requests on listener until ctx ends. Then it takes no new
// request, lets the open ones finish and returns nil. It closes listener.
func Serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	server := &http.Server{
		Handler:      handler,
		ReadTimeout:  readTimeout,
		WriteTimeout: writeTimeout,
		IdleTimeout:  idleTimeout,
	}
	serveErr := make(chan error, 1) // room for one: the goroutine never waits
	go func() { serveErr <- server.Serve(listener) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	// WithoutCancel: ctx has ended, but the open requests get stopTimeout.
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
	defer cancel()
	if err := server.Shutdown(stopCtx); err != nil {
		return fmt.Errorf("serve: stop: %w", err)
	}
	return nil
}

// parsePage reads the template of one page, e.g. "job.html", together with
// the layout. It panics on a broken template: a mistake in the binary.
func parsePage(fileName string) *template.Template {
	functions := template.FuncMap{"showTime": showTime}
	return template.Must(template.New(fileName).Funcs(functions).
		ParseFS(templateFiles, "templates/layout.html", "templates/"+fileName))
}

// renderPage writes page, filled with data, as the answer.
func renderPage(w http.ResponseWriter, page *template.Template, data any) {
	renderPageWithStatus(w, http.StatusOK, page, data)
}

// renderPageWithStatus is renderPage with another status than 200.
func renderPageWithStatus(w http.ResponseWriter, status int, page *template.Template, data any) {
	// Into memory first: an error halfway must give a 500, not half a page.
	var body bytes.Buffer
	if err := page.ExecuteTemplate(&body, "layout", data); err != nil {
		answerServerError(w, fmt.Errorf("render %s: %w", page.Name(), err))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// No other site may show a page in a frame and lead the owner's clicks to it.
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.WriteHeader(status)
	if _, err := body.WriteTo(w); err != nil {
		log.Printf("web: write %s: %v", page.Name(), err)
	}
}

// answerServerError logs err and answers 500 without it.
func answerServerError(w http.ResponseWriter, err error) {
	log.Printf("web: %v", err)
	http.Error(w, "something went wrong, see the log of gogetjob serve", http.StatusInternalServerError)
}

// showTime writes a stored time for a reader: "2026-12-01T08:30:00Z" →
// "2026-12-01 08:30 UTC". A text that is not RFC 3339 stays as it is.
func showTime(stored string) string {
	parsed, err := time.Parse(time.RFC3339, stored)
	if err != nil {
		return stored
	}
	return parsed.UTC().Format("2006-01-02 15:04 UTC")
}
