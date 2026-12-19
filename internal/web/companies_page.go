package web

// The company list, GET /companies, and switching a company off and on
// (issue #75). Adding one is in company_add.go. The rules and their tests
// are in companies_page_test.go.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"gogetjob/internal/store"
)

var companiesTemplate = parsePage("companies.html")

// companiesPage is what templates/companies.html shows.
type companiesPage struct {
	Groups  []companyGroup // failing, active, off
	Form    companyForm    // what the add form holds
	Message string         // why the form was refused; "" = it was not
	Check   *boardCheck    // the check the address asks for; nil = none
	ATSMenu []string       // the board types of the form
}

// companyGroup is the companies in one state. A company is in one group.
type companyGroup struct {
	ID        string // of the heading, for the links at the top
	Label     string
	Companies []companyRow
}

// companyRow is one company of the list.
type companyRow struct {
	store.Company
	store.CompanyCounts
	FailingDays int    // full days; 0 = not failing
	LastRead    string // "read 12 min ago", or "not read yet, added 3 h ago"
}

// companiesPageHandler answers GET /companies. ?check=<id> shows that check
// of a new board too.
type companiesPageHandler struct {
	db      *sql.DB
	checker *boardChecker
}

// ServeHTTP reloads the page by itself while the check runs.
func (handler companiesPageHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var page companiesPage
	if checkID := r.URL.Query().Get("check"); checkID != "" {
		check, ok := handler.checker.find(checkID)
		if !ok {
			page.Message = checkIsGone
		} else {
			page.Check, page.Form = &check, check.companyForm
		}
	}
	if page.Check != nil && page.Check.IsRunning {
		w.Header().Set("Refresh", "2") // seconds
	}
	renderCompaniesPage(w, r, handler.db, http.StatusOK, page)
}

// renderCompaniesPage adds the list to page and answers with it.
func renderCompaniesPage(w http.ResponseWriter, r *http.Request, db *sql.DB, status int, page companiesPage) {
	groups, err := loadCompanyGroups(r.Context(), db, time.Now())
	if err != nil {
		answerServerError(w, err)
		return
	}
	page.Groups, page.ATSMenu = groups, store.KnownATS()
	renderPageWithStatus(w, status, companiesTemplate, page)
}

// loadCompanyGroups reads every company: the failing ones first, the
// longest failing at the top; then the other active ones and the ones that
// are off, both by name.
func loadCompanyGroups(ctx context.Context, db *sql.DB, now time.Time) ([]companyGroup, error) {
	companies, err := store.ListCompanies(ctx, db)
	if err != nil {
		return nil, err
	}
	countsByCompany, err := store.LoadCompanyCounts(ctx, db)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(companies, func(a, b store.Company) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})

	failing := companyGroup{ID: "failing", Label: "Failing"}
	active := companyGroup{ID: "active", Label: "Active"}
	off := companyGroup{ID: "off", Label: "Off"}
	for _, company := range companies {
		row := companyRow{Company: company, CompanyCounts: countsByCompany[company.ID], LastRead: describeLastRead(company, now)}
		row.FailingDays, err = company.FailingDays(now)
		if err != nil {
			// Not a healthy board: it goes to the failing ones, where its
			// unreadable time is shown.
			log.Printf("web: company list: %v", err)
		}
		group := &active
		switch {
		case !company.Active:
			group = &off
		case row.FailingDays > 0 || err != nil:
			group = &failing
		}
		group.Companies = append(group.Companies, row)
	}
	slices.SortStableFunc(failing.Companies, func(a, b companyRow) int {
		return cmp.Compare(b.FailingDays, a.FailingDays)
	})
	return []companyGroup{failing, active, off}, nil
}

// describeLastRead says when the board was read without an error.
func describeLastRead(company store.Company, now time.Time) string {
	if company.LastSuccessAt.Valid {
		return "read " + describeAge(company.LastSuccessAt.String, now)
	}
	return "not read yet, added " + describeAge(company.CreatedAt, now)
}

// describeAge writes a stored time as its distance from now. A text that is
// not RFC 3339 stays as it is.
//
//	"just now", "12 min ago", "47 h ago", "3 days ago"
func describeAge(stored string, now time.Time) string {
	parsed, err := time.Parse(time.RFC3339, stored)
	if err != nil {
		return stored
	}
	age := now.Sub(parsed)
	switch {
	case age < time.Minute:
		return "just now"
	case age < time.Hour:
		return fmt.Sprintf("%d min ago", int(age.Minutes()))
	case age < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(age.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(age.Hours())/24)
}

// companySwitchHandler answers POST /companies/{id}/deactivate and
// /activate with the functions of `gogetjob company deactivate` and
// `activate`.
type companySwitchHandler struct {
	db       *sql.DB
	activate bool // false = switch off
}

// ServeHTTP goes back to the list (303); an unknown id is a 404.
func (handler companySwitchHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	companyID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if handler.activate {
		_, err = store.ActivateCompany(r.Context(), handler.db, companyID)
	} else {
		_, err = store.DeactivateCompany(r.Context(), handler.db, companyID, time.Now())
	}
	if errors.Is(err, store.ErrUnknownCompany) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		answerServerError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/companies#company-%d", companyID), http.StatusSeeOther)
}
