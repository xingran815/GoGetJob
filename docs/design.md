# GoGetJob — Design (Phase 0)

Personal, single-user job hunting tool: find new AI-infra jobs fast, score them
against my profile, alert me, and (later) help me apply semi-automatically.

## Runtime

Runs on my always-on Linux VM. One Go binary, two subcommands:

| Command | How it runs | What it does |
|---|---|---|
| `gogetjob poll` | cron, every 30 min; exits when done | fetch → dedup → mark delisted → filter → LLM score → Telegram alert → process Telegram button presses |
| `gogetjob serve` | systemd service, always on | web UI: profile & preferences, company list, job list, job detail, feedback |

- Both share one SQLite file, opened in **WAL mode** with a **busy_timeout**,
  so the web UI can read while `poll` writes.
- The web UI is reachable **only over Tailscale** (private network), not the
  public internet: it holds my CV, profile, and later can trigger applications.
  Telegram alerts link to `http://<vm-tailscale-name>:<port>/jobs/<id>`.

## Data (all git-ignored)

- `data/gogetjob.db` — SQLite database. Companies are managed in the web UI.
- `profile/` — hard filters, "what I want" text, story bank.

## Tables (v1)

- **companies** — name, ats (greenhouse | lever | ashby | custom), ats_slug,
  active, last_polled_at, last_success_at, consecutive_failures
- **jobs** — unique (ats, ats_slug, source_job_id); title, location, url,
  description, content_hash, first_seen_at, last_seen_at, delisted_at
- **scores** — job_id, per-category scores, overall, reasoning, salary_estimate,
  model, prompt_version, created_at
- **applications** — job_id, state, state_changed_at, error
  - states: new → scored → notified → approved → applying → submitted | failed
- **feedback** — job_id, verdict (like | dislike), reason, created_at
- **company_info** — company_id, summary, size, stage, fetched_at (TTL ~30 days)

Delisting: a job missing from a *successful* fetch gets `delisted_at` set.
A failed fetch never delists anything (failure isolation).

## Core interface

```go
type Source interface {
    Name() string // "greenhouse"
    Fetch(ctx context.Context, slug string) ([]Job, error)
}
```

## Layout

```
cmd/gogetjob/      entry point, subcommand wiring
internal/source/   Source interface + greenhouse, lever, ashby
internal/store/    SQLite access, migrations
internal/poller/   scheduling of a poll run, worker pool, dedup, delisting
internal/match/    hard filters + LLM scoring
internal/notify/   Telegram
internal/web/      htmx pages
internal/store/migrations/  SQL schema (embedded into the binary)
```

## Ownership

- Owner: Source interface + Greenhouse client, poller + worker pool,
  dedup / delisting, application state machine, matching orchestration.
- Claude: Lever & Ashby clients, migrations, web templates, Telegram,
  prompt drafts, test scaffolding.
