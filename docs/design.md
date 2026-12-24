# GoGetJob — Design (Phase 0)

Personal, single-user job hunting tool: find new AI-infra jobs fast, score them
against my profile, alert me, and (later) help me apply semi-automatically.

## Runtime

Runs on my always-on Linux VM. One Go binary, two subcommands:

| Command | How it runs | What it does |
|---|---|---|
| `gogetjob poll` | cron, every 30 min; exits when done | fetch → dedup → mark delisted → filter → LLM score → Telegram alert |
| `gogetjob serve` | systemd service, always on | web UI: profile & preferences, company list, job list, job detail, feedback, progress; receives the taps on the Telegram buttons |

- Both share one SQLite file, opened in **WAL mode** with a **busy_timeout**,
  so the web UI can read while `poll` writes.
- The web UI is reachable **only over Tailscale** (private network), not the
  public internet: it holds my CV, profile, and later can trigger applications.
  Telegram alerts link to `http://<vm-tailscale-name>:<port>/jobs/<id>`.
  `serve` listens on the VM's Tailscale address (`serve.addr`) and refuses an
  address that means every network.
- The first page is the job page, `GET /jobs/{id}` (#42). Every page shares
  `internal/web/templates/layout.html` and one CSS file. A form sent by
  another site gets a 403 (`http.CrossOriginProtection`, #73).
- `GET /companies` is the company list (#75): failing boards first, then the
  active ones, then the ones that are off, each with its open jobs, the jobs
  alerted and the jobs liked. The page and `gogetjob company` use the same
  functions. Adding a board there takes two steps:

```
form ─▶ slug check, already in the list? ─▶ one read in the background ─▶ "37 jobs found" ─▶ Save
        (no request)                        (one check at a time,         or why not         (the checked
                                             kept in memory only)                             board only)
```

## Data (all git-ignored)

- `data/gogetjob.db` — SQLite database. Companies are managed in the web UI.
- `profile/` — hard filters, "what I want" text, story bank.

## Tables (v1)

- **companies** — name, ats (greenhouse | lever | ashby | custom), ats_slug,
  active, last_polled_at, last_success_at, consecutive_failures, last_error
- **jobs** — unique (ats, ats_slug, source_job_id); title, location, url,
  description, content_hash, first_seen_at, last_seen_at, delisted_at
- **scores** — job_id, per-category scores, overall, reasoning, fits, gap,
  salary_estimate, model, prompt_version, created_at
- **applications** — job_id, state, state_changed_at, error, attempts, reason,
  relevance_verdict, relevance_score, relevance_attempts
  - reason: why a job is `filtered_out` (`location: US only`, or `check: place`
    from the relevance check, #69), or why a `notified` one had no alert of its
    own (`same job as 4812`, #68)
  - states: new → kept → detailed → scored → notified, or filtered_out; see
    "Two tracks" below
- **job_progress** — job_id, progress, set_by (owner | tool): the value that
  counts now; no row = none
- **progress_changes** — job_id, from_progress, to_progress, changed_at,
  changed_by (owner | tool), note; one row per change, rows are only added
- **feedback** — job_id, verdict (like | dislike), reason, created_at,
  telegram_callback_id; rows are only added, the newest one of a job counts
- **company_info** — company_id, summary, size, stage, fetched_at (TTL ~30 days)
- **candidates** — every board the discovery has seen, unique (ats, slug):
  name, website, source, status, passes, jobs_seen, jds_read, examples,
  vet_error, found_at, vetted_at, next_vet_at, decided_at, asked_at,
  company_id; see "Candidates" below. Rows are never deleted

Delisting: a job missing from a *successful* fetch gets `delisted_at` set.
A failed fetch never delists anything (failure isolation). Switching a company
off (`company deactivate <id>`, or the page `/companies`) delists all its
listed jobs at once, so no later stage spends a request, a scoring call or an
alert on them. After `company activate <id>` the next good fetch lists
the jobs it finds again.

Failing board: active, and the last good read (for a board never read: the day
it was added) is more than 24 hours ago. After the fetch stage the poll logs
one line per failing board. A board that moved to another ATS: deactivate the
old row, add the new one.

## Two tracks: state and progress (#72)

```
state      new ─▶ kept ─▶ detailed ─▶ scored ─▶ notified        applications.state
(the tool)  └───────┴─────────┴─▶ filtered_out

progress   – ─▶ documents ready ─▶ applied ─▶ interviewing ─▶ offer      job_progress
(the owner,            └──────────────┴────────────┴─▶ rejected / withdrawn
later phases)
```

| | state | progress |
|---|---|---|
| says | what the tool did with the job | what came after: documents, application, answer |
| changed by | the stages of `poll` | the owner on the job page; later Phases 4 and 5 |
| after a changed posting | back to `new` (not from `notified`) | stays |
| after a new score | `scored` | stays |
| after the delisting | stays | stays |
| history | none | `progress_changes`, shown on the job page |

- The owner sets any value on any job, in any order, also back to "–"
  (`store.SetProgress`).
- The tool uses `store.AdvanceProgress`. It only moves forward, only to
  documents ready or applied, and never away from a value the owner set by
  hand, also when that is "–". Else it gets an error and nothing is saved.
- A note without a new value is a history row too. It keeps the value the job
  has, also when the page was opened long ago, and does not count as setting it.
- A job with progress gets no alert. It stays `scored`, and the numbers of
  the `match: notify` log line leave it out. Back at "–", it can get one.
- A new value is one more line in `progressList`
  (`internal/store/progress.go`): the tables have no CHECK on the values.
- The old reserved states (`approved`, `applying`, `submitted`, `failed`,
  `skipped`) are used by no code and stay unused.

## One alert per job in several cities (#68)

```
4812  GPU Engineer   Oslo        8.6 ─┐
4813  GPU Engineer   Sampleton   7.9 ─┼─▶ one message, built from 4812: "Oslo; Sampleton; Testville"
4814  GPU engineer   Testville   7.1 ─┘   4812 notified · 4813, 4814 notified, reason "same job as 4812"
```

- Same job = same company, same title and at least 80 % of the text the same.
  One title can be two jobs: a CPU expert and a GPU expert, both "Solutions
  Architect". The text is compared in phrases of three words, because one
  changed word (the city) would change a hash.
- Titles are compared in lowercase, and punctuation counts as a space:
  "Full-Stack" = "Full Stack", but "I/II" is not "III". `+` and `#` stay, so
  C++, C# and C are three jobs. Each posting keeps its own row and score.
- The group = the postings ready for an alert in this run. It counts once for
  `notify.max_per_run`. The message names each place once, at most 5, then
  "and N more".
- The send failed: the whole group waits for the next run. Only the posting
  that was sent counts a try. After 3 tries the group goes on without it.
- A new city within 30 days after the alert gets no message: `notified` with
  the reason. The 30 days count from the last message, so after them a new
  city gets an alert again. A delisted posting counts too: companies put a job
  up again under a new ID.
- `reason IS NULL` on a `notified` row means: it had a message of its own.

## Like and dislike (#73)

```
Telegram  [ 👍 Like ] [ 👎 Not for me ] ─ getUpdates ─▶ serve ─┐
                                                              ├─▶ feedback ─▶ docs/queries/feedback.sql
Job page  the same buttons, reasons, details ── form ─▶ serve ─┘
```

- `serve` asks Telegram for new taps (long polling), so nothing is open to
  the internet. Telegram keeps a tap up to 24 hours while `serve` is down.
- One tap = one row. Telegram can deliver a tap twice: its id
  (`telegram_callback_id`) is unique in the table.
- The data of a button is `<word>:<job id>`, e.g. `wrong_level:4812`. Old
  messages keep it for months, so a word never changes its meaning.
- The four reasons of a dislike are `store.DislikeReasons`. The job page can
  save details behind one, `wrong place: only on site`, or details alone. A
  like takes only details. The page shows the saved reason as chosen, so
  details added later keep it.
- Feedback changes no score, no state, no profile and no word list.

## Candidates (Phase 6, #97)

A candidate is a job board that is not in the company list yet. A vet reads
the board once and counts its passes, the jobs that fit.

```
new ─▶ vet ─▶ approved ─▶ added          strong_passes or more, or the owner said Add
         ├──▶ ask ─▶ approved / skipped  fewer passes: the owner decides
         ├──▶ no_match                   0 passes; vetted again after revet_after
         └──▶ incomplete                 the vet did not finish; again after retry_after
unsupported                              no client for its ATS; never vetted
```

| Function (`internal/store/candidates.go`) | From | To |
|---|---|---|
| `AddCandidate` | – | `new` or `unsupported`; nothing when the board is a company or a candidate already |
| `SaveVetResult` | `new`, `ask`, `no_match`, `incomplete`, `approved` by a vet | the four results above |
| `ApproveCandidate`, `SkipCandidate` | `ask`, `approved`, `skipped` | `approved`, `skipped` |
| `MarkCandidateAdded` | `approved` | `added`, with `company_id` |

- Every other change is refused, and the row stays as it is.
- `approved` with `decided_at` = the owner said so: no vet changes it. Without
  `decided_at` only a vet said so.
- `LoadDueCandidates` returns the boards to vet, oldest `found_at` first:
  `new`, and `no_match` and `incomplete` once `next_vet_at` has come. Not a
  board that is in the company list by now, e.g. added by hand.
- `examples` is JSON: `[{"title":"Platform Engineer","location":"Oslo"}]`, at
  most 3.

## Core interface

```go
type Source interface {
    Name() string // "greenhouse"
    Fetch(ctx context.Context, slug string) ([]Job, error)
}
```

## Matching pipeline (Phase 2, draft)

Agreed 2026-11-28. Each poll narrows ~1,700 jobs down to the few worth an
LLM call; extra requests go only to jobs that survive the cheap filter.

```
1. board list fetch        all jobs, one request per company (exists today)
        │
2. loose pre-filter        location, title, employment type
        │                  no network, no LLM; logs why a job is dropped
        │
3. single-job fetch        survivors only, once per new or changed job
        │                  Greenhouse only (Ashby's list already has everything)
        │
4. relevance check         a cheap model predicts the score (#69);
        │                  a job below the cut line is dropped
        │
5. strict filters + score  may use the detail data; then the LLM
        │
6. Telegram alert          Phase 3
```

Rules:

- **Pre-filter is loose.** A wrongly dropped job is lost for good; a wrongly
  kept one costs one request and one LLM call. Every drop is logged with
  its reason (e.g. `location: US only`) so the filter can be tuned.
- **Contracts are kept.** Ashby `employmentType` is `FullTime`, `Contract`
  or `Intern`; the pre-filter never drops `Contract`.
- **Detail fetch once per job, not per poll.** Fetch only when a job is new
  or changed (`content_hash` or Greenhouse `updated_at` moved), and record
  that it was fetched. Fits the `applications` state machine, e.g.
  `new → filtered_out` or `new → kept → detailed → scored`
  (`kept`: passed the pre-filter, waits for its description).
- **The relevance check is loose too** (#69). 83 % of the jobs that reach
  the scoring stage are not relevant, and a scoring call costs about 20 times
  as much as a check (estimate of 2026-12-22). So a cheap model (Haiku) reads
  each job first, with the same profile as the scorer, and predicts its four
  scores:

  ```
  detailed ──check──▶ below the cut line → filtered_out, reason "check: place"
                  ├─▶ any other score    → scoring call (highest first, same caps)
                  └─▶ failed             → waits; after 3 failed checks: scoring call
  ```

  - Go computes the predicted score like `overall`, with the same weights. A
    job that Haiku marks as ruled out (place 0 to 2, level 0 to 2, or a
    stated deal-breaker) loses 1 point. Not the scorer's cap at 3: the mark
    is sometimes wrong, and a promising job must still reach the scorer.
  - One number decides, the cut line `score.relevance.min_score`. Lower:
    fewer good jobs lost, more scoring calls. Dropped in the test of
    2026-12-22 (test half of 1,435 jobs, by the scorer's own score on the full
    text):

    | Cut line | 6.5 or more | 6 to 6.5 | below 6 |
    |---|---|---|---|
    | 5 (default) | 0 of 84 | 2 of 71 | 83 % |
    | 5.5 | 4 of 84 | 11 of 71 | 93 % |

    The jobs from 6 to 6.5 matter when `notify.min_overall` is 6 (the
    default): they are alerted too.
  - The reason of a drop names the first mark: `check: place`, `check: level`
    or `check: deal-breaker`; else `check: poor fit`.
  - A broken answer or a refusal is a failed check: it drops nothing.
  - Haiku reads the first 8,000 characters of a job text. About 6 % of the
    texts are longer; in the test none of the good ones among them was dropped.
  - Scoring order: predicted score, then boost rank, then newest. A job
    without a predicted score counts as on the cut line.
  - Order of the checks: fewest failed checks first, then as above.
  - 10 calls in a row without an answer, or 30 failed checks in a row, stop
    the check for this run; the kept jobs are still scored.
  - One check per job (`applications.relevance_verdict` and
    `relevance_score`); a changed posting is checked again. A job that has
    a score is not checked again, unless its posting changes.
  - The checks have their own caps, per run and per day.
  - The effort is `medium`, not `low`. The same 100 jobs on the API, on
    2026-12-22, with many hard cases among them:

    | Effort | answered without thinking | 6.5 or more, dropped | per check |
    |---|---|---|---|
    | low | 49 of 100 | 4 of 30 | $0.0003 |
    | medium | 4 of 100 | 0 of 30 | $0.0005 |

    Without thinking Haiku scores a job about 1.2 points too low. The table
    of the cut line was measured with headless Claude, where it thinks about
    every job; at `medium` the API gives the same scores on average.
  - The instructions are in `internal/match/relevance_v5.md`.
- **A failed detail fetch loses nothing.** The job stays waiting and is
  retried next poll, like the delisting rule: a failure never changes a
  decision.
- **Hidden jobs are evaluated and alerted like any other job**, and the
  Telegram alert marks them as hidden (e.g. a `hidden job` tag). Hidden =
  the company took it off its public board (Ashby `isListed: false`,
  `jobs.is_listed = 0`); it is still open and its link still works. Not
  the same as delisted (gone from the API).

What the single-job endpoint adds (Greenhouse,
`/v1/boards/{slug}/jobs/{id}?questions=true&pay_transparency=true`):

- `questions`: the application form. Eligibility questions ("Are you a
  U.S. citizen or lawful permanent resident…", "Will you require
  sponsorship?") hint that a job is US-only — useful for step 4, and
  later for the apply agent (Phase 5).
- `pay_input_ranges`: empty in 28 of 28 sampled jobs; salaries appear in
  the description text instead (517 Greenhouse jobs), left to the LLM.

Fields worth adding to the list fetch (survey 2026-11-28):

| Field | Source | Coverage | Use |
|---|---|---|---|
| `employmentType` | Ashby | all jobs | pre-filter (keep `Contract`; `Intern` undecided) |
| `offices[].location` | Greenhouse | all jobs | country for the location filter |
| `metadata` "Career Page - Remote/Local" | Greenhouse (DigitalOcean) | 121/121 | only remote signal on Greenhouse |
| `compensation` (`?includeCompensation=true`) | Ashby | 121/731 | salary min/max for scoring |
| `updated_at` | Greenhouse | all jobs | detect changes (rule above) |

Open: store each job's raw API JSON in one column (~10 KB per job) so no
field is ever lost, instead of picking fields one by one.

## Request limits

- List requests (#29): one worker pool per ATS (JSON-LD: one per site), at
  most `poll.workers_per_ats` (2) workers each. Each worker pauses
  `poll.request_delay` (1 s) before every request except its first; every
  `Source` calls `source.WaitBeforeRequest(ctx)` right before each request.
- Detail requests (#30): one at a time, a 250 ms pause between two (2 s when
  the request before went to the same company, #35), at most 500 per run;
  companies and ATSs take turns.
- A 429 stops only its host for the run (`source.HostPerBoard`); so do 5
  failed requests in a row (#32).
- No new request starts 10 min after the run's first (#32).
- A job with 3 failed requests gets 3 new tries 24 h after its last failure.

## Layout

```
cmd/gogetjob/      entry point, subcommand wiring
internal/source/   Source interface + greenhouse, lever, ashby
internal/store/    SQLite access, migrations
internal/poller/   scheduling of a poll run, worker pool, dedup, delisting
internal/match/    hard filters + LLM scoring
internal/notify/   Telegram
internal/web/      web UI: handlers, templates, CSS (embedded into the binary)
internal/store/migrations/  SQL schema (embedded into the binary)
```

## Ownership

- Owner: Source interface + Greenhouse client, poller + worker pool,
  dedup / delisting, application state machine, matching orchestration.
- Claude: Lever & Ashby clients, migrations, web templates, Telegram,
  prompt drafts, test scaffolding.
