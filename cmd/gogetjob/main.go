// Command gogetjob is a personal job-hunting tool.
//
//	gogetjob migrate   create / upgrade the database
//	gogetjob poll      one fetch-score-alert run (cron, every 30 min);
//	                   poll -stages score,notify runs only those stages
//	gogetjob score     score -job N[,N...]: send these jobs to the model
//	                   now, one call each, and print everything about the
//	                   calls (debugging)
//	gogetjob notify    notify -job N: print the alert of one posting alone;
//	                   sends nothing (debugging)
//	gogetjob company   add / list companies, switch one off or on
//	                   (the page /companies of serve does it too)
//	gogetjob discover  read the job boards that wait as candidates for the
//	                   company list, slowly, judge them, and add approved
//	                   ones, a few per day (cron); -no-add adds none;
//	                   discover import <file>: load a list of job boards as
//	                   candidates; sends no request;
//	                   discover add <url>: find the job board of a company
//	                   from its website and add it as a candidate;
//	                   discover unsupported: count the companies per job
//	                   system without a client
//	gogetjob serve     web UI on serve.addr, and the taps on the buttons of
//	                   the Telegram alerts (systemd, always on, Tailscale
//	                   only); never migrates the database. Its page
//	                   /profile changes the files of -prefilter and
//	                   -score-profile and the alert line in -config
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"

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
		fmt.Fprintln(os.Stderr, "usage: gogetjob [-db path] [-config path] [-prefilter path] [-score-profile path] <migrate|poll|score|notify|company|discover|serve>")
		fmt.Fprintln(os.Stderr, "       gogetjob [flags] poll [-stages "+allStageNames+"]")
		fmt.Fprintln(os.Stderr, "       gogetjob [flags] score -job N[,N...]")
		fmt.Fprintln(os.Stderr, "       gogetjob [flags] notify -job N")
		fmt.Fprintln(os.Stderr, "       gogetjob [flags] discover [-no-add]")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(2)
	}

	// Before the database is opened: a bad flag leaves nothing behind.
	var stages []pollStage
	var scoreJobIDs []int64
	var notifyJobID int64
	var isDiscoveryRun, noAdd bool // of `discover` without a further word
	switch flag.Arg(0) {
	case "poll":
		stages = parsePollFlags(flag.Args()[1:])
	case "score":
		var err error
		if scoreJobIDs, err = parseScoreFlags(flag.Args()[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	case "notify":
		var err error
		if notifyJobID, err = parseNotifyFlags(flag.Args()[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	case "discover":
		isDiscoveryRun = flag.NArg() == 1 || strings.HasPrefix(flag.Arg(1), "-")
		if isDiscoveryRun {
			var err error
			if noAdd, err = parseDiscoverFlags(flag.Args()[1:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
		}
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
		log.Print(describeStages(stages))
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
		if slices.Contains(stages, stageScore) {
			// Without an API key Scorer stays nil: the scoring stage then
			// logs one line and does nothing. A missing profile stops
			// here, before any fetch.
			scoreCfg.Scorer, err = buildScorer(*configPath, *scoreProfilePath)
			if err != nil {
				log.Fatal(err)
			}
		}
		notifyCfg, err := loadNotifyConfig(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		if slices.Contains(stages, stageNotify) {
			// Without the Telegram variables, notifyCfg.Sender stays nil:
			// the notify stage then logs one line and sends nothing.
			notifyCfg.Sender, err = buildSender(nil)
			if err != nil {
				log.Fatal(err)
			}
		}
		var sources map[string]source.Source // nil: no stage sends a request to a board
		if needsSources(stages) {
			sources, err = initPollSourcesFromConfig(*configPath, maxBodyBytes, *prefilterPath)
			if err != nil {
				log.Fatal(err)
			}
		}
		detailCfg.Sources = sources // the detail stage asks the same clients
		companyPoller := poller.New(db, sources, pollCfg)
		// A non-zero exit tells cron, or an agent, that someone must look.
		if err := runPoll(context.Background(), db, companyPoller, *prefilterPath, detailCfg, scoreCfg, notifyCfg, stages...); err != nil {
			log.Fatal(err)
		}
	case "score":
		if err := runScoreDebug(context.Background(), db, *configPath, *scoreProfilePath, scoreJobIDs, os.Stdout); err != nil {
			log.Fatal(err)
		}
	case "notify":
		if err := runNotifyDebug(context.Background(), db, *configPath, notifyJobID, os.Stdout); err != nil {
			log.Fatal(err)
		}
	case "company":
		// The clients check the slug here. Only `add` of a JSON-LD board
		// sends requests: it reads the board's list once (describeList).
		sources := initSources(nil, 0, nil, source.JSONLDConfig{})
		if err := runCompany(context.Background(), db, sources, flag.Args()[1:], os.Stdout); err != nil {
			log.Fatal(err)
		}
	case "discover":
		var err error
		if isDiscoveryRun {
			err = runDiscoverVets(db, *configPath, *prefilterPath, noAdd, os.Stdout)
		} else if flag.Arg(1) == "add" {
			err = runDiscoverAdd(db, *configPath, flag.Args()[2:], os.Stdout)
		} else {
			// The clients only check the slugs here.
			sources := initSources(nil, 0, nil, source.JSONLDConfig{})
			err = runDiscover(context.Background(), db, sources, flag.Args()[1:], os.Stdout)
		}
		if errors.Is(err, errNoBoardFound) {
			os.Exit(1) // it has printed why
		}
		if err != nil {
			log.Fatal(err)
		}
	case "serve":
		if err := runServe(db, *configPath, newProfileFiles(*dbPath, *configPath, *prefilterPath, *scoreProfilePath)); err != nil {
			log.Fatal(err)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		flag.Usage()
		os.Exit(2)
	}
}

// parsePollFlags reads the flags after `poll` and returns the chosen
// stages in pipeline order. A bad flag, an argument that is not a flag
// (`poll score` instead of `poll -stages score`), an unknown stage or an
// empty list exits with code 2 before anything runs.
func parsePollFlags(args []string) []pollStage {
	pollFlags := flag.NewFlagSet("poll", flag.ExitOnError)
	stagesFlag := pollFlags.String("stages", allStageNames, "comma-separated stages to run, in pipeline order whatever the typed order (for debugging)")
	pollFlags.Parse(args) // ExitOnError: exits 2 on a bad flag
	if pollFlags.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "poll: unexpected argument %q: use -stages %s\n", pollFlags.Arg(0), allStageNames)
		os.Exit(2)
	}
	stages, err := parseStages(*stagesFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	return stages
}

// initPollSourcesFromConfig builds the clients for a poll, after a check
// of the Workday Python (workday.python in the YAML file at configPath).
// A broken Python is logged, not returned: it fails only the Workday
// boards, and nothing is delisted.
func initPollSourcesFromConfig(configPath string, maxBodyBytes int64, prefilterPath string) (map[string]source.Source, error) {
	jsonLDCfg, err := loadJSONLDConfig(configPath)
	if err != nil {
		return nil, err
	}
	workdayPython, err := loadWorkdayPython(configPath)
	if err != nil {
		return nil, err
	}
	if workdayPython != "" {
		if err := source.CheckWorkdayPython(context.Background(), workdayPython); err != nil {
			log.Printf("%v: every Workday board will fail this run", err)
		}
	}
	return initPollSources(nil, maxBodyBytes, prefilterPath, jsonLDCfg, workdayPython)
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
	sendWorkdayThroughPython(sources, workdayPython, maxBodyBytes, workdayLocationKeep)
	return sources, nil
}

// sendWorkdayThroughPython replaces the Workday client in sources by one
// that sends its requests through the Python worker; "" changes nothing.
func sendWorkdayThroughPython(sources map[string]source.Source, workdayPython string, maxBodyBytes int64, workdayLocationKeep []string) {
	if workdayPython == "" {
		return
	}
	wdClient := source.NewWorkdayPythonClient(workdayPython, maxBodyBytes)
	wd := source.NewWorkday(wdClient, maxBodyBytes, workdayLocationKeep)
	sources[wd.Name()] = wd
}

// initSources builds one client per ATS. All of them send their requests
// with httpClient; nil means each client's own default (tests pass one
// that leads to a fake server). maxBodyBytes <= 0 means
// source.DefaultMaxBodyBytes. workdayLocationKeep are the pre-filter's
// location.keep words: the Workday client fetches only jobs in a country
// named by one of them (empty = whole boards). jsonLDCfg holds the page
// cache settings of the JSON-LD client; `company` and `serve` pass the zero
// value, because they read no job page.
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
