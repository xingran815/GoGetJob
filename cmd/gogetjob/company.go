package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"gogetjob/internal/store"
)

const companyUsage = `usage:
  gogetjob company add <ats> <slug> <name...>   ats: greenhouse, lever, ashby, personio, smartrecruiters, workday
                                                (workday slug: tenant/wdN/site, e.g. acme/wd1/AcmeCareers)
  gogetjob company list`

// runCompany handles `gogetjob company ...` until the web UI manages
// companies (Phase 3). args are the words after "company".
func runCompany(ctx context.Context, db *sql.DB, args []string) error {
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
		id, err := store.AddCompany(ctx, db, name, ats, slug)
		if err != nil {
			return err
		}
		fmt.Printf("added company %d: %s (%s/%s)\n", id, name, ats, slug)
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
