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
- **Claude writes the rest**: Lever/Ashby clients (following his Greenhouse
  pattern), SQL migrations, web templates, Telegram, prompt drafts, test
  scaffolding. Useful pattern: Claude writes failing tests, he makes them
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

## Commands

```bash
go build ./cmd/gogetjob          # build the binary
gofmt -l .                       # layout: lists files that need gofmt -w
go vet ./...                     # likely bugs
staticcheck ./...                # bugs + style; all checks via staticcheck.conf
go test ./...                    # all tests
go run ./cmd/gogetjob migrate    # create/upgrade the DB
go run ./cmd/gogetjob company add <ats> <slug> <name>   # ats: greenhouse, ashby, lever
go run ./cmd/gogetjob company list
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o gogetjob-linux-arm64 ./cmd/gogetjob  # VM build
go mod tidy                      # sync go.mod/go.sum after adding/removing imports
```

Pre-commit hook (`.githooks/pre-commit`): runs `gofmt -l`, `go vet` and
`staticcheck` before every commit that touches Go files and cancels the
commit if one fails. One-time setup per clone:

```bash
go install honnef.co/go/tools/cmd/staticcheck@latest
git config core.hooksPath .githooks
```

Requires Go ≥ 1.26 (set by `modernc.org/sqlite`); the VM needs a matching
`linux-arm64` build.

VM deployment (host and SSH alias in `CLAUDE.local.md`): `~/gogetjob/` with
`bin/gogetjob`, `config.yaml`, `data/gogetjob.db`, `logs/poll.log`, and
`poll.sh` (cd + `flock -n data/poll.lock` + `migrate && poll`, appends to
the log), which cron calls. `migrate` runs before every poll (a no-op when
the schema is current), so a new binary never polls against an old schema.
Deploy = cross-compile, `scp` the binary to `bin/` (the next poll migrates;
run `migrate` by hand to check it at once).

## Architecture decisions (agreed)

- Language: Go. One binary, subcommands:
  - `gogetjob migrate` — create/upgrade the DB
  - `gogetjob poll` — cron every 30 min on his always-on VM: fetch → dedup →
    mark delisted → hard filter → LLM score → Telegram alert → process Telegram
    button presses; then exits
  - `gogetjob serve` — web UI (htmx + `html/template`), systemd, always on
- Runs on his always-on Linux VM (details in `CLAUDE.local.md`).
- Web UI reachable **only via Tailscale** (his tailnet), never public. Telegram
  alert links point to `http://<vm-tailscale-name>:<port>/jobs/<id>`. Alerts
  must be useful on their own (company, title, score, 1–2 line reason, link).
- Storage: SQLite via `modernc.org/sqlite` (pure Go, no cgo), **WAL mode +
  busy_timeout** so poll and serve can share the file.
- Company list is managed **in the web UI** and lives in the DB. All personal
  data (`data/`, `profile/`, `*.db`, `.env`) is git-ignored.
- Job sources: ATS public APIs (Greenhouse, Lever, Ashby), not LinkedIn scraping.
- Delisting rule: a job missing from a **successful** fetch gets `delisted_at`.
  A failed fetch never delists anything. So `Source.Fetch` must return
  `(nil, err)` on any failure and `(empty, nil)` for an empty board.
- LLM: plain API calls (Anthropic Go SDK,
  `github.com/anthropics/anthropic-sdk-go`; model chosen in Phase 2), no LangChain/LangGraph. Scoring =
  per-category scores with quoted JD evidence, structured JSON output,
  company info cached (~30-day TTL). Agent loop for applying (Phase 5) is
  hand-written; it never submits without his approval.
- Semi-automatic applying: he approves each job; agent fills forms, pauses on
  captchas and unknown questions.

## Layout

```
cmd/gogetjob/             entry point, subcommands
internal/source/          source.go (Source interface, Job), errors.go (sentinels),
                          greenhouse.go, ashby.go, lever.go, htmltext.go, body.go
                          (+ tests, testdata/)
internal/store/           Open (WAL pragmas), Migrate, migrations/*.sql (embedded),
                          companies.go (AddCompany, ListCompanies)
internal/poller/          poll run, worker pool, upsert, delisting, run summary
internal/match/           (later) hard filters + LLM scoring
internal/notify/          (later) Telegram
internal/web/             (later) htmx pages
docs/design.md            design doc
```

Tests live next to the code (Go convention); fixtures in `testdata/`.

## Roadmap / status

- Phase 0 (design, skeleton, schema) — **done**
- Phase 1 Fetcher
  - Greenhouse client + tests — **done** (tests pass)
  - Poller — **done** (tests pass with `-race`): worker pool, per-company
    `FetchTimeout`, upsert + content hash, delisting, company bookkeeping;
    settings from `config.yaml`. Deferred items in `docs/todo.md`
  - `company add` / `list` subcommand — **done** (until the web UI manages
    companies). 429 is logged, not counted as a failure (`docs/todo.md`)
  - Ashby client — **done**. 19 companies (ClusterMAX 3.0 tiers Platinum →
    Participation): 7 Greenhouse, 12 Ashby; ~1,700 jobs per poll
  - VM deploy + cron every 30 min — **done** (cron running since 2026-11-27)
  - Lever client — **done**, deployed 2026-11-28. Description includes the
    `lists[]` requirement sections; a 404 on api.lever.co retries
    api.eu.lever.co. Only ClusterMAX company on Lever: Scaleway (company 20)
  - **Phase 1 done.** Can wait: ATS auto-detection (Claude), nightly DB
    backup on the VM
  - **Next:** decide how matching finds new jobs (recommended: poller inserts
    `applications` rows with state `new`), then Phase 2
- Phase 2 Matching · Phase 3 Alerts + web UI · Phase 4 tailored CV/cover letter
  · Phase 5 apply agent · Phase 6 auto-grow company list (funding news, HN)

## Open items / later

- Sentinel errors `ErrNotFound` (404) / `ErrRateLimited` (429) — **done**, used
  by Greenhouse and Ashby. `ErrNotFound` will drive ATS auto-detection.
- Ashby location quirk: the country is appended when the name lacks it, so
  `San Francisco, CA - US` becomes `San Francisco, CA - US, USA`. Harmless.
- `PostedAt` is a string for now; may switch to `time.Time`.
- `migrate` verified on the Mac (fresh DB, re-run is a no-op); `internal/store`
  has tests. Not yet run on the VM.
