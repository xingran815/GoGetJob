// Command gogetjob is a personal job-hunting tool.
//
//	gogetjob migrate   create / upgrade the database
//	gogetjob poll      one fetch-score-alert run (cron, every 30 min)
//	gogetjob company   add / list companies (until the web UI does it)
//	gogetjob serve     web UI (systemd, always on, Tailscale only)
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"

	"gogetjob/internal/poller"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

func main() {
	dbPath := flag.String("db", "data/gogetjob.db", "path to the SQLite database")
	configPath := flag.String("config", "config.yaml", "path to the YAML config (optional)")
	prefilterPath := flag.String("prefilter", "profile/prefilter.yaml", "path to the pre-filter word lists (private)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: gogetjob [-db path] [-config path] [-prefilter path] <migrate|poll|company|serve>")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(2)
	}

	db, err := store.Open(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	switch cmd := flag.Arg(0); cmd {
	case "migrate":
		if err := store.Migrate(db); err != nil {
			log.Fatal(err)
		}
		log.Println("database is up to date")
	case "poll":
		pollCfg, maxBodyBytes, err := loadPollConfig(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		detailCfg, err := loadDetailConfig(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		workdayLocationKeep, err := loadWorkdayLocationKeep(*prefilterPath)
		if err != nil {
			log.Fatal(err)
		}
		if len(workdayLocationKeep) == 0 {
			log.Printf("workday: no location.keep words in %s: boards are read whole, not by country", *prefilterPath)
		}
		sources := initSources(maxBodyBytes, workdayLocationKeep)
		detailCfg.Sources = sources // the detail stage asks the same clients
		companyPoller := poller.New(db, sources, pollCfg)
		// A non-zero exit tells cron, or an agent, that someone must look.
		if err := runPoll(context.Background(), db, companyPoller, *prefilterPath, detailCfg); err != nil {
			log.Fatal(err)
		}
	case "company":
		if err := runCompany(context.Background(), db, flag.Args()[1:]); err != nil {
			log.Fatal(err)
		}
	case "serve":
		log.Fatal("serve: not implemented yet (Phase 3)")
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		flag.Usage()
		os.Exit(2)
	}
}

// initSources builds one client per ATS. maxBodyBytes <= 0 means
// source.DefaultMaxBodyBytes. workdayLocationKeep are the pre-filter's
// location.keep words: the Workday client fetches only jobs in a country
// named by one of them (empty = whole boards).
func initSources(maxBodyBytes int64, workdayLocationKeep []string) map[string]source.Source {
	gh := source.NewGreenhouse(nil, maxBodyBytes)
	ab := source.NewAshby(nil, maxBodyBytes)
	lv := source.NewLever(nil, maxBodyBytes)
	pe := source.NewPersonio(nil, maxBodyBytes)
	sr := source.NewSmartRecruiters(nil, maxBodyBytes)
	wd := source.NewWorkday(nil, maxBodyBytes, workdayLocationKeep)
	mapSources := map[string]source.Source{
		gh.Name(): gh,
		ab.Name(): ab,
		lv.Name(): lv,
		pe.Name(): pe,
		sr.Name(): sr,
		wd.Name(): wd,
	}
	return mapSources
}
