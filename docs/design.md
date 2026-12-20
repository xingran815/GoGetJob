# GoGetJob — Design (Phase 0)

Personal, single-user job hunting tool: find new AI-infra jobs fast, score them
against my profile, alert me, and (later) help me apply semi-automatically.

## Runtime

Runs on my always-on Linux VM. One Go binary, three subcommands
that run on their own:

| Command | How it runs | What it does |
|---|---|---|
| `gogetjob poll` | cron, every 30 min; exits when done | fetch → dedup → mark delisted → filter → LLM score → Telegram alert |
| `gogetjob discover` | cron, every few hours; exits when done | vets the job boards that wait as candidates for the company list, slowly, never during a poll; adds approved ones, a few per day; tells the owner in Telegram and asks about boards with few passes |
| `gogetjob serve` | systemd service, always on | web UI: profile & preferences, company list, job list, job detail, feedback, progress; receives the taps on the Telegram buttons |

- All three share one SQLite file, opened in **WAL mode** with a **busy_timeout**,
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

- `GET /profile` changes the scoring profile, the word lists and the alert
  line (#76). Each edit takes the same steps, and the preview asks the
  functions the poll uses:

```
edit ─▶ Preview: which jobs, how many alerts, what cost ─▶ Save ─▶ the next poll reads it
        (signed, so only a previewed text can be saved)      └──▶ data/versions/: the old text, the last 20
```

  Of `config.yaml` the page shows and changes only `notify.min_overall` and
  `notify.top_overall`: the file also names a program that the poll runs, and
  the page has no login. A request under a foreign host name gets a 421, as on every page.

## Data (all git-ignored)

- `data/gogetjob.db` — SQLite database. Companies are managed in the web UI.
- `data/versions/` — old versions of what the page `/profile` changed.
- `profile/` — hard filters, "what I want" text, story bank.

## Tables (v1)

- **companies** — name, ats (greenhouse | lever | ashby | custom), ats_slug,
  active, last_polled_at, last_success_at, consecutive_failures, last_error
- **jobs** — unique (ats, ats_slug, source_job_id); title, location, url,
  description, content_hash, first_seen_at, last_seen_at, delisted_at
- **scores** — job_id, per-category scores, overall, reasoning, fits, gap,
  salary_estimate, model, prompt_version, created_at
- **applications** — job_id, state, state_changed_at, error, attempts, reason
  - reason: why a job is `filtered_out` (`location: US only`), or why a
    `notified` one had no alert of its own (`same job as 4812`, #68)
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
  company_id, added_at, stopped_at_jd_limit; see "Candidates" below. Rows are
  never deleted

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
(the tool)  └───────┴─▶ filtered_out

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

- Same job = same company and same title. Titles are compared in lowercase, and
  punctuation counts as a space: "Full-Stack" = "Full Stack", but "I/II" is not
  "III". `+` and `#` stay, so C++, C# and C are three jobs. Each posting keeps
  its own row and its own score.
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
Job page  the same two buttons + own words ─── form ──▶ serve ─┘
```

- `serve` asks Telegram for new taps (long polling), so nothing is open to
  the internet. Telegram keeps a tap up to 24 hours while `serve` is down.
- One tap = one row. Telegram can deliver a tap twice: its id
  (`telegram_callback_id`) is unique in the table.
- The data of a button is `<word>:<job id>`, e.g. `wrong_level:4812`. Old
  messages keep it for months, so a word never changes its meaning.
- Feedback changes no score, no state, no profile and no word list.

## Candidates (Phase 6, #97)

A candidate is a job board that is not in the company list yet. A vet reads
the board once and counts its passes, the jobs that fit.

```
new ─▶ vet ─▶ approved ─▶ added          strong_passes or more, or the owner said Add
         ├──▶ ask ─▶ approved / skipped  fewer passes: the owner decides
         ├──▶ no_match                   0 passes; vetted again after revet_after
         └──▶ incomplete                 the vet did not finish; again after retry_after
unsupported ─▶ new                       no client for its ATS; never vetted until there is one
```

| Function (`internal/store/candidates.go`) | From | To |
|---|---|---|
| `AddCandidate` | – | `new` or `unsupported`; nothing when the board is a company or a candidate already |
| `SaveVetResult` | `new`, `ask`, `no_match`, `incomplete`, `approved` by a vet | the four results above |
| `ApproveCandidate`, `SkipCandidate` | `ask`, `approved`, `skipped` | `approved`, `skipped` |
| `MarkCandidateAsked` | any | the same status, with `asked_at` |
| `AddApprovedCandidate` | `approved` | `added`, with `company_id` and `added_at`; writes the `companies` row too |
| `UpdateUnsupportedCandidate` | `unsupported` | `new` with the `ats` and `slug` of its board, or `unsupported` with another job system; nothing when the board is a company or a candidate already |
| `LinkApprovedCompanies` | `approved`, and the board is a company already | `added`, with `company_id` |

- `gogetjob discover import <file>` adds the boards of a list with
  `AddCandidate` (#98), `source` = `file:<file name>`. It sends no request.
- `gogetjob discover add <url>` adds the board of one website (#103), `source` =
  `manual`; see "From a website to its board" below.
- Every other change is refused, and the row stays as it is.
- `approved` with `decided_at` = the owner said so: no vet changes it. Without
  `decided_at` only a vet said so.
- `LoadDueCandidates` returns the boards to vet, oldest `found_at` first:
  `new`, and `no_match` and `incomplete` once `next_vet_at` has come. Not a
  board that is in the company list by now, e.g. added by hand.
- `examples` is JSON: `[{"title":"Platform Engineer","location":"Oslo"}]`, at
  most 3.

### From a website to its board (#103)

`gogetjob discover add <url>` calls `board.Resolver.Resolve`:

```
url
 1. the address itself is a board ────────────────────────▶ found, without a request
 2. a link, frame or script on the page names a board ────▶ found, the first one counts
 3. the same on up to 3 careers pages of the same site ───▶ found
 4. one of the pages read is itself a job list ───────────▶ found, as `jsonld`
 5. else ─────────────────────────────────────────────────▶ not found; the website is saved as `unsupported`
```

`board.ReadAddress` knows these addresses, with or without `www.`, also of a page
below the board:

| ATS | Address | Slug |
|---|---|---|
| greenhouse | `boards.greenhouse.io/<slug>`, `job-boards.greenhouse.io/<slug>`, `…/embed/job_board?for=<slug>` | `<slug>` |
| lever | `jobs.lever.co/<slug>` | `<slug>` |
| ashby | `jobs.ashbyhq.com/<slug>` | `<slug>` |
| personio | `<slug>.jobs.personio.de`, `<slug>.jobs.personio.com` | `<slug>` |
| smartrecruiters | `jobs.smartrecruiters.com/<slug>`, `careers.smartrecruiters.com/<slug>` | `<slug>` |
| workday | `<tenant>.wd<N>.myworkdayjobs.com/[<language>/]<site>` | `<tenant>/wd<N>/<site>` |

- A careers page: the text or the path of the link has career, jobs, karriere,
  stellen, vacatures, work with us or join, also inside a longer word
  (`/joinus`), but not in "bestellen" (to order) or "joint". It is on the host of
  the website or a subdomain. A careers page can name more. An http link is asked
  by https. When the first page redirects to another host, that host is the
  website too.
- Requests: at most `resolve_max_requests`, a redirect counts as one, with the
  pause of a discovery run between two. It does not wait for a poll. A 429 ends
  the search.
- Only https and only public addresses, redirects too
  (`internal/source/public_only.go`). The page is only searched for addresses.
  No address longer than 2000 characters.
- A job list is a page with an ItemList, or a sitemap, with at least one job URL.
  A sitemap index (a list of sitemaps) is not followed. A list on a careers page
  comes before one on the first page; that one counts only when a careers word is
  in one of its URLs, else it can be a list of products.
- The name is the title of the first page, else the host. A url that is a board
  itself gives no name, so the company will be called like the slug.
- The job system: the first link or frame to another site with a careers word in
  its text, host or path (not "join"), or the host a careers page leads to. Not
  LinkedIn and other sites with the jobs of many companies (`jobSites`); these are
  never asked either.

### Companies whose job system has no client (#104)

A website without a board is kept as an `unsupported` candidate. The count per
job system shows which client is worth writing next.

| Column | Value |
|---|---|
| `ats` | the registered name of the job system's host (`jobs.example-ats.test` → `example-ats.test`), or `custom`: the jobs are on the own site, or nothing points anywhere |
| `slug` | where the jobs are: the page on the job system, else the careers page, else the website |
| `website` | the address as typed |

```
start of every discovery run, without a request:
unsupported ── `slug` is a board address now (`board.ReadAddress`), or ──▶ new, with the right ats and slug
               `ats` is the name of a client and `slug` fits it            vetted in the same run
```

- Why `slug` is the page on the job system: an address on the company's own site
  can never become a board address. The home page of a job system, or a page
  that another company has already, names no company: then it is the careers page.
- An address with a password or a hidden character, or of more than 500
  characters, is not saved; the next one in the order of the table counts.
- A new client needs its hosts in `board.ReadAddress`; then the companies with a
  page on its hosts move. The others need `discover add <website>` again.
- The same website is saved once, with or without `www.` or a slash at the end. A
  second `discover add` can name the job system or the careers page of the row, or
  turn it into the board that was found. It never goes back to `custom`. Two pages
  of one site (`/` and `/en`) are two websites, because one host can have many
  companies; they become one row only when they name the same address of the jobs.
- A row whose board is a candidate or a company already stays `unsupported` and
  in the count. The log of each run says how many.
- A website whose first page cannot be read is not saved.

### The vet: which jobs are passes (#99)

```
one job of the board
   ├─ the poll's pre-filter drops it ──────────────▶ no pass
   ├─ its title has a word of `title` ─────────────▶ pass
   ├─ its JD has 1 word of `strong`, or
   │  `weak_needed` different words of `weak` ─────▶ pass
   └─ else ────────────────────────────────────────▶ no pass
```

JD = job description. The words are in the private `profile/discover.yaml`
(example: `docs/discover.example.yaml`); they match like the pre-filter's.
`match.VetCandidate` does one vet and saves the result; `gogetjob discover`
calls it (below).

Workday and SmartRecruiters have no JD in their list, so each JD costs one
request. The vet asks for as few as it can:

1. Count the passes by title. `strong_passes` reached: done.
2. Ask for the JDs one by one, jobs with a `weak` word in the title first. Stop
   at `strong_passes` passes or after `max_jds_per_board` requests.
3. The answer can bring the real place and employment type: the pre-filter
   judges them again, as in the detail stage. A pass by title has no such
   answer, so on Workday it can be a job the detail stage would drop.

| What happened | Saved as |
|---|---|
| read to the end, or stopped in step 1 or 2 | finished: `passes`, `jobs_seen`, `jds_read`, up to 3 `examples`; `vet_error` says how many JDs could not be read; `stopped_at_jd_limit` = 1 when `max_jds_per_board` left jobs unread |
| the board does not exist | finished, 0 passes, `vet_error` = `board not found` |
| a 429 | not finished |
| `max_failed_in_a_row` JD requests failed in a row, or every JD request failed | not finished |
| the list failed in another way | not finished |

- A vet that did not finish becomes `incomplete`, never `no_match`. A cancelled
  run saves nothing.
- These limits do not hold for a JSON-LD board: its list is its job pages, up to
  `jsonld.pages_per_poll` (200) requests per vet. A bigger board is `incomplete`
  until the page cache holds all its pages.
- `jobs_seen` counts the jobs in the list. Of a Workday board that is only the
  wanted countries and remote (`location.keep` in `profile/prefilter.yaml`).

### A discovery run: vet all that wait, add a few, tell the owner (#100, #101, #102)

`gogetjob discover` is one run (`internal/discover`). It is slow on purpose and
never in the way of a poll.

```
unsupported boards that have a client now become new (#104)
        │
candidates that are due, oldest first, at most max_boards_per_run
        │
one worker per ATS ──▶ before each request: pause, then wait while a poll runs
        │              vet ──▶ save the result
        │
add approved boards to the company list (next section)
        │
Telegram: which boards were added, a question per board at `ask`
        │
discover: vetted=6 approved=1 ask=1 no_match=2 incomplete=2 stopped_hosts=1 added=1 waiting=0
```

| Rule | How |
|---|---|
| one worker per ATS | no host gets two requests at a time. All JSON-LD sites share one worker, unlike in the poll |
| pause | `request_delay` plus a random part up to `request_jitter`, before every request of a worker but its first |
| a 429 | the board is `incomplete`; its host gets no more requests in this run: the whole ATS, one Workday tenant, or one JSON-LD site. The boards not asked stay due |
| a poll runs | no request starts; the worker looks at `poll_lock` again every `poll_wait` |
| Ctrl-C, SIGTERM | no new board; a vet in progress is thrown away and its row stays as it was; no further board is added, no message is sent |
| a database error | stops that worker; the exit code is 1 |

- The pauses and the wait for a poll do not count for the deadline of a list
  (`source.WithAnswerTimeout`). Else a pause of 5 s would use up the 8 s of a
  board with two list requests.
- The lock is looked at with a shared `flock` that is given back at once, so a
  poll can start at any moment (but see `poll.sh` in `docs/deploy.md`).
- `vetted_at` and `next_vet_at` count from the start of the run.
- A board that is left out because its host answered 429 does not count for
  `max_boards_per_run`. Else a long list of boards on one such host would keep
  all others waiting.
- Two 429s do not stop a JSON-LD site, because the poll needs the client as it is:
  one on `robots.txt` (it means 10 s between two pages), and one on a job page
  when the page cache already has all pages of the board.

### Adding approved boards (#101)

The step after the vets. It sends no request. It is slow because every new board
costs requests at each poll, and its jobs need detail requests and scoring.

```
approved boards, most passes first, then oldest found_at
   ├─ a 429 stopped a host of its ATS in this run ──▶ waits
   ├─ max_adds_per_day added today (UTC) ───────────▶ it and the rest wait
   ├─ more than max_backlog jobs wait ──────────────▶ it and the rest wait
   └─ else: a `companies` row, the candidate becomes `added`
```

- The backlog is the jobs in state `kept` or `detailed` that are not delisted.
- The day is counted with `added_at`, the time of the add. `decided_at` is not
  used: the owner may have approved the board days before.
- After a 429 the whole ATS waits, also when only one Workday tenant or one
  JSON-LD site was stopped.
- The `companies` row and the candidate change in one transaction. The slug
  check is that of `company add`. The company gets the candidate's `name`, or
  the slug without one.
- A board that cannot be added (a bad slug) stays `approved`, the log names it,
  and the next one goes on.
- A board that is in `companies` already, e.g. added by hand, becomes `added`
  with that company's id. It has no `added_at` and does not count for the day.
- `discover -no-add` does nothing of this.

### Messages about boards (#102)

The last step of a run, all silent. Without the two Telegram variables the run
logs one line instead.

```
Discovery: 3 boards added                        one message, only when boards were added
ExampleChips · workday · 12 of 640 jobs pass
ExampleCloud · greenhouse · 7 of 120
ExampleLabs · ashby · 5 of 31
4 more wait: 15 added today                      one line per reason

New board? ExampleSoft · lever · 2 of 85 jobs pass      one per board at `ask` without
· Platform Engineer, Zorb Cluster — Oslo                `asked_at`, most passes first,
· Site Reliability Engineer — Remote                    at most max_asks_per_run
[ Add ] [ Skip ]
```

```
[ Add ]  ─ getUpdates ─▶ serve ─▶ approved ─▶ "Added to the queue" [ Skip instead ] ─▶ a later run adds it
[ Skip ] ─ getUpdates ─▶ serve ─▶ skipped  ─▶ "Skipped" [ Add instead ]
once the board is in the company list, also by hand: "Already added", nothing changes
```

- When the vet stopped at `max_jds_per_board`, the first line of a question ends
  with `2 pass, 200 of 640 JDs read`.
- A question about a `jsonld` board has a second line, `Site: jobs.example.com`: it
  can be any website, and its name is only what the imported list claims.
- `asked_at` is set after the send that worked. A failed question is asked again
  in the next run; the message about added boards is not repeated. After a
  failure that the next message would hit too (Telegram is down, a 429), the run
  sends none. No failed send changes the exit code.
- The data of the buttons is `add_board:<candidate id>` and
  `skip_board:<candidate id>`. As with the words of #73, they never change their
  meaning. A tap that comes twice is harmless: it names the choice.
- After a tap `serve` writes the whole message again from the `candidates` row.
- `discover -no-add` still asks; only the adding waits.

Config, block `discover` of `config.yaml`:

| Key | Default | Meaning |
|---|---|---|
| `words` | `profile/discover.yaml` | the word lists |
| `strong_passes` | 5 | this many passes: approved, so added without a question |
| `weak_needed` | 3 | different `weak` words that make a JD a pass |
| `max_jds_per_board` | 200 | most JD requests for one board; 0 = titles only |
| `max_failed_in_a_row` | 5 | failed JD requests in a row that end the vet |
| `revet_after` | 2160h | a board with 0 passes is vetted again after 90 days |
| `retry_after` | 24h | a vet that did not finish is tried again |
| `request_delay` | 5s | a worker's pause before each request but its first |
| `request_jitter` | 2s | longest random part on top of it |
| `max_boards_per_run` | 500 | most boards in one run; 0 = none |
| `poll_lock` | `data/poll.lock` | the file that is locked while a poll runs; "" = do not look |
| `poll_wait` | 30s | look at a held lock again after this time |
| `max_adds_per_day` | 15 | most boards added per calendar day in UTC; 0 = none |
| `max_backlog` | 500 | no board is added while more jobs than this wait |
| `max_asks_per_run` | 10 | most questions in one run; 0 = none |
| `resolve_max_requests` | 5 | most requests of `discover add` to one website |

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
4. strict filters + score  may use the detail data; then the LLM
        │
5. Telegram alert          Phase 3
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
- A discovery run (#100): one worker per ATS, 5 to 7 s before every request,
  none while a poll runs; a 429 stops its host for the run.
- `discover add` (#103): at most `discover.resolve_max_requests` (5) requests per
  website, 5 to 7 s between two.

## Layout

```
cmd/gogetjob/      entry point, subcommand wiring
internal/source/   Source interface + greenhouse, lever, ashby
internal/store/    SQLite access, migrations
internal/poller/   scheduling of a poll run, worker pool, dedup, delisting
internal/match/    hard filters + LLM scoring, the vet of a new job board
internal/notify/   Telegram
internal/discover/ one discovery run over the candidates
internal/settings/ the files of the page /profile and their old versions
internal/web/      web UI: handlers, templates, CSS (embedded into the binary)
internal/store/migrations/  SQL schema (embedded into the binary)
```

## Ownership

- Owner: Source interface + Greenhouse client, poller + worker pool,
  dedup / delisting, application state machine, matching orchestration.
- Claude: Lever & Ashby clients, migrations, web templates, Telegram,
  prompt drafts, test scaffolding.
