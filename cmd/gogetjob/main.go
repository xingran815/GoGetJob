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
	"time"

	"gogetjob/internal/match"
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
		cfg, maxBodyBytes, err := loadPollConfig(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		words, ok, err := loadPrefilter(*prefilterPath)
		if err != nil {
			log.Fatal(err) // a broken word list stops the run before any fetch
		}
		ctx := context.Background()
		p := poller.New(db, initSources(maxBodyBytes), cfg)
		if err := p.Run(ctx); err != nil {
			log.Fatal(err)
		}
		// Without word lists every job would be kept, so skip the stage:
		// the jobs wait in state 'new' until the file is there.
		if !ok {
			log.Printf("match: prefilter skipped: %s not found", *prefilterPath)
			break
		}
		if err := match.RunPrefilter(ctx, db, words, time.Now()); err != nil {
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
// source.DefaultMaxBodyBytes.
func initSources(maxBodyBytes int64) map[string]source.Source {
	gh := source.NewGreenhouse(nil, maxBodyBytes)
	ab := source.NewAshby(nil, maxBodyBytes)
	lv := source.NewLever(nil, maxBodyBytes)
	mapSources := map[string]source.Source{
		gh.Name(): gh,
		ab.Name(): ab,
		lv.Name(): lv,
	}
	return mapSources
}
