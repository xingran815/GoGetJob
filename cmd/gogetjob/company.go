package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"gogetjob/internal/poller"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

const companyUsage = `usage:
  gogetjob company add <ats> <slug> <name...>   ats: greenhouse, lever, ashby, personio, smartrecruiters, workday, jsonld
                                                (workday slug: tenant/wdN/site, e.g. acme/wd1/AcmeCareers)
                                                (jsonld slug: the https list URL, a sitemap or a careers page,
                                                 e.g. https://jobs.example.com/sitemap.xml; an optional
                                                 #filter keeps only URLs that contain it: ...sitemap.xml#/job/)
  gogetjob company list
  gogetjob company deactivate <id>              the poll skips the board; its listed jobs are delisted
  gogetjob company activate <id>                the poll reads the board again`

// runCompany handles `gogetjob company ...` until the web UI manages
// companies (Phase 3). args are the words after "company". sources are the
// ATS clients: `add` asks the company's client whether the slug is well
// formed, before anything is stored. Then it reads the list of a JSON-LD
// board once and prints what the list holds (describeList). What it prints
// goes to out (main: os.Stdout).
func runCompany(ctx context.Context, db *sql.DB, sources map[string]source.Source, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(companyUsage)
	}
	switch args[0] {
	case "add":
		// The name may have spaces without quotes: company add lever mistral Mistral AI
		if len(args) < 4 {
			return errors.New(companyUsage)
		}
		ats, slug, name := args[1], args[2], strings.Join(args[3:], " ")
		if err := checkSlug(sources, ats, slug); err != nil {
			return err
		}
		id, err := store.AddCompany(ctx, db, name, ats, slug)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "added company %d: %s (%s/%s)\n", id, name, ats, slug)
		if line := describeList(ctx, sources, ats, slug, id); line != "" {
			fmt.Fprintln(out, line)
		}
		return nil
	case "list":
		companies, err := store.ListCompanies(ctx, db)
		if err != nil {
			return err
		}
		printCompanies(out, companies)
		return nil
	case "deactivate", "activate":
		return switchCompany(ctx, db, args, out)
	default:
		return fmt.Errorf("unknown company command %q\n%s", args[0], companyUsage)
	}
}

// switchCompany handles `company deactivate <id>` and `company activate
// <id>`; args are these two words. It sends no request to the board, and
// prints what it changed.
func switchCompany(ctx context.Context, db *sql.DB, args []string, out io.Writer) error {
	if len(args) != 2 {
		return errors.New(companyUsage)
	}
	companyID, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil {
		return fmt.Errorf("company %s: %q is not a company id; `gogetjob company list` shows the ids", args[0], args[1])
	}

	var result store.CompanySwitch
	if args[0] == "deactivate" {
		result, err = store.DeactivateCompany(ctx, db, companyID, time.Now())
	} else {
		result, err = store.ActivateCompany(ctx, db, companyID)
	}
	if err != nil {
		return err
	}

	company := fmt.Sprintf("company %d: %s (%s/%s)", companyID, result.Company.Name, result.Company.ATS, result.Company.Slug)
	switch {
	case !result.HasChanged && result.Company.Active:
		fmt.Fprintf(out, "%s is already on, nothing changed\n", company)
	case !result.HasChanged:
		fmt.Fprintf(out, "%s is already off, jobs delisted: %d\n", company, result.DelistedJobs)
	case result.Company.Active:
		fmt.Fprintf(out, "activated %s, the next poll reads its board\n", company)
	default:
		fmt.Fprintf(out, "deactivated %s, jobs delisted: %d\n", company, result.DelistedJobs)
	}
	return nil
}

// checkSlug asks the client of ats whether slug has the form that ATS
// needs. An ATS with no such rule, or with no client, passes: an unknown
// ATS is refused by store.AddCompany.
func checkSlug(sources map[string]source.Source, ats, slug string) error {
	slugChecker, ok := sources[ats].(source.SlugChecker)
	if !ok {
		return nil
	}
	if err := slugChecker.CheckSlug(slug); err != nil {
		return fmt.Errorf("%s slug %q: %w", ats, slug, err)
	}
	return nil
}

// jobURLLister is an optional extra of a Source: a client that can read
// the list of a board's job page URLs without reading a job page (JSON-LD).
// It is declared here, where it is used.
type jobURLLister interface {
	ListJobURLs(ctx context.Context, slug string) ([]string, error)
}

var _ jobURLLister = (*source.JSONLD)(nil)

// listCheckTimeout is how long describeList may take. A sitemap index
// needs one request per child sitemap, a second apart.
const listCheckTimeout = time.Minute

// useAListOfJobPages is the advice in every warning about a wrong list page.
const useAListOfJobPages = "use the sitemap or the careers page whose ItemList names the job pages"

// describeList reads the list of the board just added (company companyID)
// and returns the line `company add` prints about it. The company stays
// stored whatever the line says: a board may have no job today, and a site
// may be down for a minute. The first line fits a good list; the other
// three are warnings and end with howToCorrectSlug:
//
//	job URLs in the list: 37 (first: https://jobs.example.com/job/1)
//	warning: the list cannot be read: jsonld https://...: list ...: status 404: ...
//	warning: the list has 0 job URLs. ...
//	warning: the list names only its own page, not job pages. ...
//
// An ATS whose client cannot list job URLs gets "" and no request.
func describeList(ctx context.Context, sources map[string]source.Source, ats, slug string, companyID int64) string {
	lister, ok := sources[ats].(jobURLLister)
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, listCheckTimeout)
	defer cancel()
	// Two requests to one site are as far apart as in a poll.
	ctx = source.WithRequestPacer(ctx, source.NewRequestPacer(poller.DefaultRequestDelay))

	jobURLs, err := lister.ListJobURLs(ctx, slug)
	switch {
	case err != nil:
		return fmt.Sprintf("warning: the list cannot be read: %v. Unless the site is only slow, down or limiting requests for a moment, "+
			"the slug is wrong, and every poll fails this board. %s", err, howToCorrectSlug(companyID))
	case len(jobURLs) == 0:
		// The case a poll cannot tell from a board without jobs (#31, point 7).
		return "warning: the list has 0 job URLs. If the company has open jobs, the slug is the wrong page: " + useAListOfJobPages + ". " +
			"As it is, the poll fails this board for a day and then takes it as a board without jobs. " + howToCorrectSlug(companyID)
	case namesOnlyItsOwnPage(slug, jobURLs):
		return "warning: the list names only its own page, not job pages. The slug is the wrong page: " + useAListOfJobPages + ". " +
			"As it is, every poll finds no job there and takes this as a board without jobs. " + howToCorrectSlug(companyID)
	}
	return fmt.Sprintf("job URLs in the list: %d (first: %s)", len(jobURLs), jobURLs[0])
}

// namesOnlyItsOwnPage reports whether every job URL is the list page
// itself (the slug without its "#filter"): a home page whose ItemList
// lists only that home page.
func namesOnlyItsOwnPage(slug string, jobURLs []string) bool {
	listURL, _, _ := strings.Cut(slug, "#")
	for _, jobURL := range jobURLs {
		if strings.TrimSuffix(jobURL, "/") != strings.TrimSuffix(listURL, "/") {
			return false
		}
	}
	return true
}

// howToCorrectSlug says what to do after a warning. A slug is never changed:
// the wrong row is switched off, else every poll still asks for it.
func howToCorrectSlug(companyID int64) string {
	return fmt.Sprintf("To correct it, run `gogetjob company deactivate %d` and add the board again with the right slug.", companyID)
}

func printCompanies(out io.Writer, companies []store.Company) {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tATS\tSLUG\tACTIVE\tFAILS\tLAST SUCCESS\tLAST ERROR")
	for _, c := range companies {
		lastSuccess := "-"
		if c.LastSuccessAt.Valid {
			lastSuccess = c.LastSuccessAt.String
		}
		lastError := "-"
		if c.LastError.Valid {
			lastError = c.LastError.String
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%t\t%d\t%s\t%s\n",
			c.ID, c.Name, c.ATS, c.Slug, c.Active, c.ConsecutiveFailures, lastSuccess, lastError)
	}
	w.Flush()
}
