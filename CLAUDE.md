# GoGetJob — notes for Claude

Personal, single-user job-hunting tool for the repo owner. Goal: discover new
AI-infra / HPC / GPU jobs fast, score them against his profile, alert him, and
later help him apply semi-automatically. Full design: `docs/design.md`.

Private context (who the owner is, target locations, machines) lives in the
git-ignored file `CLAUDE.local.md`, imported here:

@CLAUDE.local.md

## How we work together (important)

- **The owner writes the core code himself** — he is learning Go, Agentic AI, and system design.
  Core = `Source` interface + Greenhouse client, poller + worker pool,
  dedup / delisting, application state machine, matching orchestration.
  For core code: explain, review, hint — **don't write it unless he asks**.
- **Claude writes the rest**: new ATS clients (following his Greenhouse
  pattern), SQL migrations, web templates, Telegram, prompt drafts, test
  scaffolding, CI. Useful pattern: Claude writes failing tests, he makes them
  pass. For core code, Claude writes the tests only, not the interface or
  types, unless he asks.
- **Explanations: diagrams(svg) and figures when applicable, short text.** Long text is hard for him to
  read. Define terms; don't use ambiguous shorthand.
- Reviews: run `go vet`, `staticcheck ./...` and `go test ./...` yourself, then list must-fix
  vs. should-fix vs. style, short. Point out Go conventions (initialisms
  `ID`/`URL`, camelCase, `err` naming, lowercase error strings, no trailing period).
- Talk to him in the language he writes in (Chinese or English).
- Git: **never commit unless he asks.** Commit messages and PR descriptions
  carry no Claude attribution (no `Co-Authored-By`, no "Generated with").

## GitHub flow

Public repo: `github.com/xingran815/GoGetJob`.

1. **Issue** first: scope + acceptance criteria, label (`phase-2`, `ci`, ...).
2. **Branch + PR**: one branch per issue; PR body says `Closes #N`.
3. **Merge** only when CI is green. `main` is protected: PR required, check
   "build and test" must pass, no force-push.

- CI (`.github/workflows/ci.yml`), one job "build and test" on every PR and
  push to `main`: `go build ./...`, `gofmt -l`, `go vet`, `staticcheck`
  (2026.2.2), `go test -race ./...` (includes the binary smoke test
  `cmd/gogetjob/smoke_test.go`), and the Workday tests through the Python
  worker.
- Deploy to the VM after merge, from `main` (`docs/deploy.md`).
- **No personal data** (anything from `CLAUDE.local.md`) in issues, PRs,
  commits or committed files.

## Commands

```bash
go build ./cmd/gogetjob          # build the binary
gofmt -l .                       # layout: lists files that need gofmt -w
go vet ./...                     # likely bugs
staticcheck ./...                # bugs + style; all checks via staticcheck.conf
go test ./...                    # all tests
go test -race ./...              # all tests with the race detector, as CI runs them
go run ./cmd/gogetjob migrate    # create/upgrade the DB
go run ./cmd/gogetjob poll -stages detail,score,notify   # only these stages; names: fetch, prefilter, detail, score, notify
                                                        # pipeline order whatever the typed order; no -stages = all five
go run ./cmd/gogetjob score -job N[,N...]   # debug: score these jobs now and print everything; writes no score, changes no state
go run ./cmd/gogetjob notify -job N         # debug: print the alert of job N alone, without its other cities; sends nothing, writes nothing
go run ./cmd/gogetjob company add <ats> <slug> <name>   # ats: greenhouse, ashby, lever, personio, smartrecruiters, workday, jsonld
                                                        # workday slug: tenant/wdN/site, e.g. acme/wd1/AcmeCareers
                                                        # jsonld slug: the https list URL, a sitemap or a careers page
go run ./cmd/gogetjob company list       # with the ids and each board's last error
go run ./cmd/gogetjob company deactivate <id>   # the poll skips the board; its listed jobs are delisted at once
go run ./cmd/gogetjob company activate <id>     # the poll reads the board again; the next good fetch lists its jobs again
go run ./cmd/gogetjob discover import <file>    # load a list of boards as candidates; sends no request
                                                # one board per line: <ats> <slug> [name ...], as in docs/boards.example.txt
go run ./cmd/gogetjob discover add <url>        # find a company's job board from its website (https) and add it as a candidate
                                                # real requests to the website, at most resolve_max_requests; no board: exit code 1, and the website is kept as unsupported
go run ./cmd/gogetjob discover unsupported      # count the companies per job system the tool has no client for; sends no request
                                                # with a system (or custom) after it: list its companies
go run ./cmd/gogetjob discover           # vet the candidates that are due: reads each board once, slowly (real requests), never during a poll
                                         # then adds approved boards to the company list, at most max_adds_per_day; -no-add: adds none
                                         # with the two TELEGRAM_ variables set, it sends which boards it added and asks about boards with few passes, at most max_asks_per_run
                                         # prints: discover: vetted=N approved=N ask=N no_match=N incomplete=N stopped_hosts=N added=N waiting=N
go run ./cmd/gogetjob serve      # web UI on serve.addr (default 127.0.0.1:8080): /jobs/<id>, /companies, /profile; Ctrl-C stops it
                                 # with the two TELEGRAM_ variables set, it also receives the taps on the alerts and on the questions about boards
go mod tidy                      # sync go.mod/go.sum after adding/removing imports
```

Requires Go ≥ 1.26 (set by `modernc.org/sqlite`).

Pre-commit hook (`.githooks/pre-commit`): runs `gofmt -l`, `go vet` and
`staticcheck` before every commit that touches Go files and cancels the
commit if one fails. It needs staticcheck 2026.2.2, the version CI uses
(the version is set in the hook, `ci.yml` and `REVIEW.md`). One-time setup
per clone:

```bash
go install honnef.co/go/tools/cmd/staticcheck@2026.2.2
git config core.hooksPath .githooks
```

## Architecture decisions (agreed)

- Language: Go. One binary, subcommands:
  - `gogetjob migrate` — create/upgrade the DB
  - `gogetjob poll` — cron every 30 min on his always-on VM: fetch → dedup →
    mark delisted → hard filter → LLM score → Telegram alert; then exits
  - `gogetjob discover` — cron, slowly: vets the job boards that wait as
    candidates for the company list (#100), adds approved ones, at most
    15 a day (#101), and asks in Telegram about boards with few passes (#102)
  - `gogetjob serve` — web UI (htmx + `html/template`) and the taps on the
    Telegram buttons (long polling, #73), systemd, always on
- Web UI reachable **only via Tailscale** (his tailnet), never public. Telegram
  alert links point to `http://<vm-tailscale-name>:<port>/jobs/<id>`. Alerts
  must be useful on their own (company, title, score, 1–2 line reason, link).
- Storage: SQLite via `modernc.org/sqlite` (pure Go, no cgo), **WAL mode +
  busy_timeout** so poll and serve can share the file.
- Company list is managed **in the web UI** and lives in the DB. All personal
  data (`data/`, `profile/`, `*.db`, `.env`) is git-ignored.
- Job sources: public ATS APIs (Greenhouse, Lever, Ashby, Personio,
  SmartRecruiters, Workday) and career sites with schema.org JobPosting
  JSON-LD; not LinkedIn scraping.
- Delisting rule: a job missing from a **successful** fetch gets `delisted_at`.
  A failed fetch never delists anything. So `Source.Fetch` must return
  `(nil, err)` on any failure and `(empty, nil)` for an empty board.
  Second case: `company deactivate` delists all listed jobs of the company
  it switches off.
- Request limits (#29, #30, #32, #35): one worker pool per ATS, detail
  requests one at a time, a 429 stops only its host for the run. The
  numbers: `docs/design.md`, "Request limits". Every `Source` calls
  `source.WaitBeforeRequest(ctx)` right before each request.
- A discovery run (#100) has one worker per ATS, a pause of 5 to 7 s before
  each request, and sends none while the poll holds `data/poll.lock`.
- LLM: plain API calls (Anthropic Go SDK,
  `github.com/anthropics/anthropic-sdk-go`), no LangChain/LangGraph. Scoring =
  per-category scores with quoted JD evidence, structured JSON output,
  company info cached (~30-day TTL). Agent loop for applying (Phase 5) is
  hand-written; it never submits without his approval.
- Debug records, written always (in production too): every scoring call is
  a `score_calls` row (#58), every alert send an `alert_sends` row (#59),
  failed ones too; never the bot token or the chat id. Details:
  `docs/deploy.md`; queries: `docs/queries/`.

## Layout

```
cmd/gogetjob/             entry point, subcommands
internal/source/          Source interface + Job, sentinel errors, one client per ATS,
                          Workday's Python worker (workday_worker.py)
internal/store/           Open (WAL pragmas), Migrate, migrations/*.sql (embedded), companies
internal/board/           slug check and one read of a new board, for `company add` and the web UI; the board of a website, for `discover add`
internal/poller/          poll run, one worker pool per ATS, upsert, delisting, run summary
internal/match/           (Phase 2) pre-filter, detail stage, LLM scoring
internal/discover/        one discovery run: the vet of the waiting candidates, the check of the poll lock, the add of approved boards, when which message is sent
internal/settings/        the files of the page /profile: save in one step, old versions, the alert line in config.yaml
internal/web/             web UI of serve: handlers, templates/, static/ (embedded); writes only feedback, progress, companies and the profile files
internal/util/            small helpers that import nothing from this module
docs/                     design.md, phase2-plan.html, deploy.md, todo.md, queries/
requirements.txt          Python packages of the Workday worker (curl_cffi)
```

Tests live next to the code (Go convention); fixtures in `testdata/`.

## Status

- Phase 0 (design) and Phase 1 (fetcher: ATS clients, poller, VM cron) —
  **done**.
- **Phase 2 Matching — in progress**: plan in `docs/phase2-plan.html`, work
  in the `phase-2` GitHub issues.
- **Phase 3 alerts + web UI — started**: Telegram alerts (#43), the job
  page of `serve` (#42), like / dislike (#73), the progress of a job
  (#72), the company list (#75) and the profile page (#76) are done; the job
  list is #74.
- Later: Phase 4 tailored CV/cover letter · 5 apply
  agent · 6 auto-grow company list.
- Smaller open items: `docs/todo.md`.
