package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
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
  gogetjob company list`

// runCompany handles `gogetjob company ...` until the web UI manages
// companies (Phase 3). args are the words after "company". sources are the
// ATS clients: `add` asks the company's client whether the slug is well
// formed, before anything is stored. Then it reads the list of a JSON-LD
// board once and prints what the list holds (describeList).
func runCompany(ctx context.Context, db *sql.DB, sources map[string]source.Source, args []string) error {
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
		fmt.Printf("added company %d: %s (%s/%s)\n", id, name, ats, slug)
		if line := describeList(ctx, sources, ats, slug); line != "" {
			fmt.Println(line)
		}
		return nil
	case "list":
		companies, err := store.ListCompanies(ctx, db)
		if err != nil {
			return err
		}
		printCompanies(companies)
		return nil
	default:
		return fmt.Errorf("unknown company command %q\n%s", args[0], companyUsage)
	}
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

// jobURLLister is the extra of an ATS client that can read the list of a
// board's job page URLs without reading a job page (JSON-LD). It is
// declared here, where it is used.
type jobURLLister interface {
	ListJobURLs(ctx context.Context, slug string) ([]string, error)
}

// listCheckTimeout is how long describeList may take. A sitemap index
// needs one request per child sitemap, a second apart.
const listCheckTimeout = time.Minute

// emptyListWarning is the line for a list without job URLs: the case a
// poll cannot tell from a board without jobs (#31, point 7).
const emptyListWarning = "warning: the list has 0 job URLs. If the company has open jobs, the slug is the wrong page: " +
	"use the sitemap or the careers page whose ItemList names the job pages. " +
	"As it is, the poll fails this board for a day and then takes it as a board without jobs."

// describeList reads the list of the board just added and returns the
// line `company add` prints about it. The company stays stored whatever
// the line says: a board may have no job today, and a site may be down
// for a minute.
//
//	job URLs in the list: 37 (first: https://jobs.example.com/job/1)
//	warning: the list has 0 job URLs. ...
//	warning: the list was not checked: jsonld https://...: list ...: status 404: ...
//
// An ATS whose client cannot list job URLs gets "" and no request.
func describeList(ctx context.Context, sources map[string]source.Source, ats, slug string) string {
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
		return fmt.Sprintf("warning: the list was not checked: %v", err)
	case len(jobURLs) == 0:
		return emptyListWarning
	}
	return fmt.Sprintf("job URLs in the list: %d (first: %s)", len(jobURLs), jobURLs[0])
}

func printCompanies(companies []store.Company) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tATS\tSLUG\tACTIVE\tFAILS\tLAST SUCCESS")
	for _, c := range companies {
		lastSuccess := "-"
		if c.LastSuccessAt.Valid {
			lastSuccess = c.LastSuccessAt.String
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%t\t%d\t%s\n",
			c.ID, c.Name, c.ATS, c.Slug, c.Active, c.ConsecutiveFailures, lastSuccess)
	}
	w.Flush()
}
