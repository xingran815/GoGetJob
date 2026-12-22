package web

// Adding a company (issue #75), in two steps, so that a typo never gets
// into the list:
//
//	POST /companies/checks   check the slug, then read the board once, in the background
//	GET  /companies?check=…  the page shows "checking", then the number of jobs
//	POST /companies          save the company of a good check
//
// The rules and their tests are in company_add_test.go.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gogetjob/internal/board"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// doubleClickWindow is how long a finished check answers the same form
// again: a board can be read before the second click of a double click.
const doubleClickWindow = 5 * time.Second

// maxCompanyFieldLength is the limit of the name and the slug, in characters.
const maxCompanyFieldLength = 500

// checkIsGone is the message for a check the server does not know.
const checkIsGone = "this check is gone: a newer one took its place, or the server was restarted. Check the board again."

// companyForm is what the add form sends.
type companyForm struct {
	ATS  string
	Slug string
	Name string
}

// boardCheck is one read of a board that is not in the list yet.
type boardCheck struct {
	companyForm
	ID         string // random, so an old page never confirms another check
	IsRunning  bool
	Reading    board.Reading // what a good check found
	Err        error         // why the board cannot be added; nil = it can
	finishedAt time.Time
}

// Problem says in plain words why the check failed. Err has the details.
func (check boardCheck) Problem() string {
	switch {
	case errors.Is(check.Err, source.ErrNotFound):
		return fmt.Sprintf("%s has no board %q: check the board type and the slug", check.ATS, check.Slug)
	case errors.Is(check.Err, source.ErrRateLimited):
		return "the board asks for fewer requests: try again in some minutes"
	case errors.Is(check.Err, context.DeadlineExceeded):
		return "the board did not answer in time: try again later"
	}
	return "the board cannot be read"
}

// errOtherCheckRuns means another board is being checked right now.
var errOtherCheckRuns = errors.New("another board is being checked right now: wait until that is done")

// boardChecker reads new boards, one at a time, so that the pauses between
// two requests hold across checks. It remembers only the last check.
type boardChecker struct {
	reader board.Reader // used only by the one running check

	mu   sync.Mutex // guards last and what it points at
	last *boardCheck
}

// start begins a check of the board in form and returns its id at once. A
// second click on the same form gets the id of the first.
func (checker *boardChecker) start(form companyForm) (checkID string, err error) {
	checker.mu.Lock()
	defer checker.mu.Unlock()
	if last := checker.last; last != nil {
		isSecondClick := last.companyForm == form && (last.IsRunning || time.Since(last.finishedAt) < doubleClickWindow)
		if isSecondClick {
			return last.ID, nil
		}
		if last.IsRunning {
			return "", errOtherCheckRuns
		}
	}
	check := &boardCheck{companyForm: form, ID: rand.Text(), IsRunning: true}
	checker.last = check
	go checker.run(check, form)
	return check.ID, nil
}

// run reads the board and stores the result in check. It does not use the
// context of the request: the browser has its answer long before. It ends
// after board.ReadTimeout.
func (checker *boardChecker) run(check *boardCheck, form companyForm) {
	reading, err := checker.readBoard(form)
	if err != nil {
		log.Printf("web: check of a new board failed ats=%s slug=%q: %q", form.ATS, form.Slug, err.Error())
	}

	checker.mu.Lock()
	defer checker.mu.Unlock()
	check.Reading, check.Err = reading, err
	check.IsRunning, check.finishedAt = false, time.Now()
}

// readBoard reads the board in form. A panic in a client becomes an error:
// outside a request nothing else would catch it, and it would end `serve`.
func (checker *boardChecker) readBoard(form companyForm) (reading board.Reading, err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("the client of %s crashed: %v", form.ATS, cause)
			debug.PrintStack()
		}
	}()
	return checker.reader.Read(context.Background(), form.ATS, form.Slug)
}

// find returns a copy of the check with this id.
func (checker *boardChecker) find(checkID string) (boardCheck, bool) {
	checker.mu.Lock()
	defer checker.mu.Unlock()
	if checker.last == nil || checker.last.ID != checkID {
		return boardCheck{}, false
	}
	return *checker.last, true
}

// checkCompanyHandler answers POST /companies/checks.
type checkCompanyHandler struct {
	db      *sql.DB
	checker *boardChecker
}

// ServeHTTP starts the check and goes to its page (303). A form that cannot
// become a company sends no request: the list comes back with the reason.
func (handler checkCompanyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "the form cannot be read", http.StatusBadRequest)
		return
	}
	ats := r.PostForm.Get("ats")
	form := companyForm{
		ATS:  ats,
		Slug: board.CleanSlug(ats, strings.TrimSpace(r.PostForm.Get("slug"))),
		Name: strings.Join(strings.Fields(r.PostForm.Get("name")), " "),
	}
	if err := checkCompanyForm(handler.checker.reader.Sources, form); err != nil {
		renderCompaniesPage(w, r, handler.db, http.StatusBadRequest, companiesPage{Form: form, Message: err.Error()})
		return
	}
	known, err := store.FindCompany(r.Context(), handler.db, form.ATS, form.Slug)
	if err != nil {
		answerServerError(w, err)
		return
	}
	if known != nil {
		renderCompaniesPage(w, r, handler.db, http.StatusConflict, companiesPage{Form: form, Message: describeKnownCompany(*known)})
		return
	}
	checkID, err := handler.checker.start(form)
	if err != nil {
		renderCompaniesPage(w, r, handler.db, http.StatusConflict, companiesPage{Form: form, Message: err.Error()})
		return
	}
	http.Redirect(w, r, "/companies?check="+checkID, http.StatusSeeOther)
}

// checkCompanyForm returns what is wrong with the form, without a request.
func checkCompanyForm(sources map[string]source.Source, form companyForm) error {
	switch {
	case !slices.Contains(store.KnownATS(), form.ATS):
		return fmt.Errorf("unknown board type %q", form.ATS)
	case form.Slug == "":
		return errors.New("the slug is missing")
	case form.Name == "":
		return errors.New("the name is missing")
	case utf8.RuneCountInString(form.Slug) > maxCompanyFieldLength || utf8.RuneCountInString(form.Name) > maxCompanyFieldLength:
		return fmt.Errorf("the slug or the name is longer than %d characters", maxCompanyFieldLength)
	}
	return board.CheckSlug(sources, form.ATS, form.Slug)
}

// describeKnownCompany is the message for a board that is in the list.
func describeKnownCompany(company store.Company) string {
	message := fmt.Sprintf("%s/%s is already in the list: %s", company.ATS, company.Slug, company.Name)
	if !company.Active {
		message += ". It is off: switch it on below"
	}
	return message
}

// saveCompanyHandler answers POST /companies: the form with the field check.
type saveCompanyHandler struct {
	db      *sql.DB
	checker *boardChecker
}

// ServeHTTP saves the company as it was checked and goes back to the list
// (303). Without a good check it saves nothing (409).
func (handler saveCompanyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	check, ok := handler.checker.find(r.PostFormValue("check"))
	if !ok {
		renderCompaniesPage(w, r, handler.db, http.StatusConflict, companiesPage{Message: checkIsGone})
		return
	}
	if check.IsRunning || check.Err != nil {
		renderCompaniesPage(w, r, handler.db, http.StatusConflict, companiesPage{Form: check.companyForm, Message: "this board has no good check yet"})
		return
	}
	companyID, err := store.AddCompany(r.Context(), handler.db, check.Name, check.ATS, check.Slug)
	if errors.Is(err, store.ErrCompanyExists) {
		handler.answerKnownCompany(w, r, check)
		return
	}
	if err != nil {
		answerServerError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/companies#company-%d", companyID), http.StatusSeeOther)
}

// answerKnownCompany answers when the checked board is in the list by now.
// With the same name it is the second click on "Save", which must not look
// like a failure; else another page or `company add` was faster (409).
func (handler saveCompanyHandler) answerKnownCompany(w http.ResponseWriter, r *http.Request, check boardCheck) {
	known, err := store.FindCompany(r.Context(), handler.db, check.ATS, check.Slug)
	if err == nil && known == nil {
		err = fmt.Errorf("company %s/%s exists, but cannot be found", check.ATS, check.Slug)
	}
	if err != nil {
		answerServerError(w, err)
		return
	}
	if known.Name != check.Name {
		renderCompaniesPage(w, r, handler.db, http.StatusConflict, companiesPage{Message: describeKnownCompany(*known)})
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/companies#company-%d", known.ID), http.StatusSeeOther)
}
