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
	"net/http"
	"os"

	"gogetjob/internal/poller"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

func main() {
	dbPath := flag.String("db", "data/gogetjob.db", "path to the SQLite database")
	configPath := flag.String("config", "config.yaml", "path to the YAML config (optional)")
	prefilterPath := flag.String("prefilter", "profile/prefilter.yaml", "path to the pre-filter word lists (private)")
	scoreProfilePath := flag.String("score-profile", "profile/score-profile.md", "path to the profile jobs are scored against (private; read only when ANTHROPIC_API_KEY is set)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: gogetjob [-db path] [-config path] [-prefilter path] [-score-profile path] <migrate|poll|company|serve>")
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
		scoreCfg, err := loadScoreConfig(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		// Without an API key Scorer stays nil: the scoring stage then logs
		// one line and does nothing. A missing profile stops here, before
		// any fetch.
		scoreCfg.Scorer, err = buildScorer(*configPath, *scoreProfilePath)
		if err != nil {
			log.Fatal(err)
		}
		notifyCfg, err := loadNotifyConfig(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		// Without the Telegram variables, notifyCfg.Sender stays nil: the
		// notify stage then logs one line and sends nothing.
		notifyCfg.Sender, err = buildSender(nil)
		if err != nil {
			log.Fatal(err)
		}
		jsonLDCfg, err := loadJSONLDConfig(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		workdayPython, err := loadWorkdayPython(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		if workdayPython != "" {
			// A broken Python fails only the Workday boards (nothing is
			// delisted); one line here says why.
			if err := source.CheckWorkdayPython(context.Background(), workdayPython); err != nil {
				log.Printf("%v: every Workday board will fail this run", err)
			}
		}
		sources, err := initPollSources(nil, maxBodyBytes, *prefilterPath, jsonLDCfg, workdayPython)
		if err != nil {
			log.Fatal(err)
		}
		detailCfg.Sources = sources // the detail stage asks the same clients
		companyPoller := poller.New(db, sources, pollCfg)
		// A non-zero exit tells cron, or an agent, that someone must look.
		if err := runPoll(context.Background(), db, companyPoller, *prefilterPath, detailCfg, scoreCfg, notifyCfg); err != nil {
			log.Fatal(err)
		}
	case "company":
		// The clients check the slug here. Only `add` of a JSON-LD board
		// sends requests: it reads the board's list once (describeList).
		sources := initSources(nil, 0, nil, source.JSONLDConfig{})
		if err := runCompany(context.Background(), db, sources, flag.Args()[1:], os.Stdout); err != nil {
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

// initPollSources builds the clients for a poll: the Workday client gets
// the location.keep words of the pre-filter file at prefilterPath, so it
// fetches only jobs in those countries. httpClient, maxBodyBytes and
// jsonLDCfg are passed on to initSources. A workdayPython other than ""
// makes the Workday client send its requests through the Python worker
// (curl_cffi) instead of httpClient.
func initPollSources(httpClient *http.Client, maxBodyBytes int64, prefilterPath string, jsonLDCfg source.JSONLDConfig, workdayPython string) (map[string]source.Source, error) {
	workdayLocationKeep, err := loadWorkdayLocationKeep(prefilterPath)
	if err != nil {
		return nil, err
	}
	if len(workdayLocationKeep) == 0 {
		log.Printf("workday: no location.keep words in %s: boards are read whole, not by country", prefilterPath)
	}
	sources := initSources(httpClient, maxBodyBytes, workdayLocationKeep, jsonLDCfg)
	if workdayPython != "" {
		wdClient := source.NewWorkdayPythonClient(workdayPython, maxBodyBytes)
		wd := source.NewWorkday(wdClient, maxBodyBytes, workdayLocationKeep)
		sources[wd.Name()] = wd
	}
	return sources, nil
}

// initSources builds one client per ATS. All of them send their requests
// with httpClient; nil means each client's own default (tests pass one
// that leads to a fake server). maxBodyBytes <= 0 means
// source.DefaultMaxBodyBytes. workdayLocationKeep are the pre-filter's
// location.keep words: the Workday client fetches only jobs in a country
// named by one of them (empty = whole boards). jsonLDCfg holds the page
// cache settings of the JSON-LD client; `company` passes the zero value,
// because it reads no job page.
func initSources(httpClient *http.Client, maxBodyBytes int64, workdayLocationKeep []string, jsonLDCfg source.JSONLDConfig) map[string]source.Source {
	gh := source.NewGreenhouse(httpClient, maxBodyBytes)
	ab := source.NewAshby(httpClient, maxBodyBytes)
	lv := source.NewLever(httpClient, maxBodyBytes)
	pe := source.NewPersonio(httpClient, maxBodyBytes)
	sr := source.NewSmartRecruiters(httpClient, maxBodyBytes)
	wd := source.NewWorkday(httpClient, maxBodyBytes, workdayLocationKeep)
	jl := source.NewJSONLD(httpClient, maxBodyBytes, jsonLDCfg)
	mapSources := map[string]source.Source{
		gh.Name(): gh,
		ab.Name(): ab,
		lv.Name(): lv,
		pe.Name(): pe,
		sr.Name(): sr,
		wd.Name(): wd,
		jl.Name(): jl,
	}
	return mapSources
}
