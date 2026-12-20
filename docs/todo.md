# Later: open items to come back to

## Poller: `Run` must not run concurrently

`Run` stores the run's timestamp in `p.now` (a field of `Poller`). Two `Run`
calls on the same `Poller` at the same time would both write it: a data race.

- Today it can't happen: `gogetjob poll` calls `Run` once per process.
- A `sleep` does not fix a race; it only changes the timing. Only a real
  ordering does (a lock, a channel, `wg.Wait`).
- Fix, when needed (e.g. if `serve` ever triggers polls):
  - make `now` a local variable in `Run` and pass it down to the workers,
    instead of a field; **or**
  - at least document on `Run`: "must not be called concurrently".

## Poll: clean shutdown and an exit message (decision 5)

Today Ctrl-C / SIGTERM kills `poll` at once. Data stays safe (each company
is saved in one transaction; SQLite rolls back an unfinished one), but
there is no clean stop and no message.

```
Ctrl-C ─▶ main: signal cancels ctx
            │
handle:     ├─ stop taking companies from the queue (check ctx first)
            ├─ workers finish the company in hand; a fetch cut off by
            │  the cancel is NOT counted as markFailure
            └─ after wg.Wait: if ctx was cancelled → return "poll cancelled"
main:       └─ print "poll: interrupted, stopped cleanly", exit code 1
```

Four small changes:

1. `main.go`: build ctx from the signals (Ctrl-C = SIGINT, and SIGTERM,
   which cron/systemd send) instead of `context.Background()`.
2. `handle`, queue loop: before taking the next company, check ctx; on
   cancel, stop (since #29 each pool's queue is filled at once, so `Run`
   has no send loop to stop).
3. `process`: if the fetch failed *because* the run was cancelled, skip
   `markFailure` (the company did nothing wrong).
4. End of `Run`: if ctx was cancelled, return that as the error, so `main`
   prints one clear message instead of a list of "context canceled".

## Rate limits (429): investigate when one shows up

Agreed rule for now (simple): a 429 (`source.ErrRateLimited`) is logged, sets
`last_polled_at` and `last_error`, leaves `consecutive_failures` alone and
delists nothing. A company stuck behind rate limits shows up as an old
`last_success_at`: after 24 hours the poll logs `poll: board failing for …`
(#25); the company page (#75) will show it.

Prevention since #29 (stage 1, the lists): one worker pool per ATS (JSON-LD:
one per site) with at most `poll.workers_per_ats` (2) workers, and a pause of
`poll.request_delay` (1 s) before every request of a worker except its first.
A 429 error names the `Retry-After` header; it is only logged.
Since the pause makes a board take longer to read, watch the poll log for
"board changed while reading" (SmartRecruiters, Workday): a busy board may
fail it more often.

Detail stage (#30): a 429 stops only the host it came from, for the rest of
the run (Workday: that tenant; SmartRecruiters: all its companies). One
request at a time, `detail.request_delay` between two. Log line:
`match: detail rate limited ats=… host=… job=…`.

Since #32 two more things end the requests of a run; nothing is saved, the
next run starts fresh:

- 5 failed requests in a row to one host (`detail.host_failures_in_a_row`)
  stop that host. Log line: `match: detail host stopped ats=… host=… job=…
  failures=5 …`. Every failed request counts, also a 404 of a job that just
  left the board: 5 such jobs in a row stop a healthy host for one run.
- No new request starts 10 min after the run's first one
  (`detail.time_budget`). Log line: `match: detail time budget 10m0s used
  up after N requests …`.

No 429 seen yet. **When one shows up, investigate before changing code:**

- Which ATS, how many companies in the same run, at what time?
- Did *every* company on that ATS get a 429? Rate limits are usually per IP /
  API key, so they hit the whole ATS, not one company.
- Does the response have a `Retry-After` header?

Possible fixes, depending on what we find:

- After the first 429 from an ATS in a run, skip that ATS's other companies
  for the rest of the run.
- Fewer workers per ATS, or a longer pause (`poll.request_delay`).
- Counting rate-limited runs per company (rejected for now: needs a new
  column, and `last_success_at` already gives the signal).

### After #29 and #30: tune the pause and the concurrency

The numbers in #29 and #30 are first guesses, chosen without a single 429:
1 s pause and 2 workers per ATS for the lists, 250 ms pause and one loop for
the details (2 s between two requests to the same company or Workday host since #35). Adjust
them per ATS once there is data:

- **Too fast** (a 429 shows up): use the logged `Retry-After` value and the
  ATS it came from. Raise that ATS's pause, or lower its workers to 1.
- **Too slow** (no 429 for weeks, but a run takes long or a backlog waits):
  lower that ATS's pause or raise its workers, one step at a time.
- What to look at: 429 lines per ATS, the length of a poll run, the time one
  answer takes, `waiting=N` in the `match: detail` line.
- This needs the pause and the worker count as settings **per ATS**; #29 and
  #30 have one value for all.
- Later, maybe: do it in the run itself (slow down after a 429, speed up
  again after clean runs). Only when adjusting by hand becomes a burden.

## Company list: add AI labs and agent companies

The list today holds GPU clouds only. A probe of the public Greenhouse,
Ashby and Lever APIs found about 30 more boards worth adding. The names
are in the private `profile/companies-todo.md` (the list shows targets).

- Add them with `gogetjob company add`; check each board once, because
  the board names were guessed.
- Some companies answered on none of the three systems: they need the
  right board name or a new `Source` for another job board system.
- Pre-filter: never put `staff` on the title deny list. AI labs call
  every engineer "Member of Technical Staff".
- Large boards (several hundred jobs each) multiply the pre-filter's input.

## New ATS clients (survey 2026-11-29)

Which companies need which client is in the private
`profile/companies-todo.md`. Order: most value first.

1. **Workday**: done (#17), internal JSON API of the careers sites; slug
   `tenant/wdN/site`; jobs in the wanted countries plus remote jobs of
   every country (server-side filters, merged by job id), one detail
   request per job. A query at the 2,000 cap is split by country (#19).
   Open:
   - A board without a "Remote" filter value: remote jobs outside the
     wanted countries stay unseen (one log line per poll says so).
   - A single country with 2,000 or more jobs (wanted, or remote jobs in
     one country) fails every poll; it would need a second filter
     (`searchText`, job family).
   - Whole-board mode (no `location.keep` words) still fails at the cap.
     So does a board of 2,000 or more jobs whose country facet misses a
     job: it is read whole, not by sites (#22), and fails until every
     job has a country again; nothing is delisted.
   - Time: one board has 10 minutes for all its queries (5 before #29).
     Since #29 a page of 20 jobs takes about 1.9 s (0.9 s answer, 1 s
     pause). More than roughly 5,000 jobs for one board (wanted countries
     plus remote, plus the facet queries) runs out of time and fails every
     poll; nothing is delisted. Measured before the pause: 2,567 jobs took
     160 s; with the pause about 290 to 340 s.
   - ~~Place, date and employment type are in the detail answer, not in
     the list: needs more fields in `source.Detail`.~~ Done (#22): the
     detail fills them, and the detail stage judges a new place or type.
   - ~~A job first seen after Workday says "Posted 30+ Days Ago" has no
     `posted_at`.~~ Done (#22): "30+" is stored as 31 days back; a stored
     date is replaced only by a repost date (see `upsert`).
   - `company add` checks only the form of the slug (three parts), not
     that the board exists: no request is sent.
2. **SmartRecruiters**: done (#8), public postings API, one detail request per job.
3. **Personio**: done (#11), public XML feed on `.jobs.personio.de`, then `.com`.
4. **JSON-LD**: done (#23), a generic client for career sites that embed
   a schema.org `JobPosting` block in each job page (for Google Jobs);
   slug = the https list URL (sitemap, sitemap index, or a page with an
   `ItemList`), optional `#filter`. One request per job page, so pages
   are cached on disk (`jsonld.cache_dir`) and read again after a day,
   at most 200 per poll; a board appears only when every listed page has
   been read. Open:
   - Career pages with plain links and no `ItemList`, gzip sitemaps, and
     microdata (`itemtype=`) instead of JSON-LD are not read.
   - Of `robots.txt` only `Crawl-delay` is read (#31, at most 10 s): check
     its `Allow` / `Disallow` rules by hand when adding a site.
   - `validThrough` is not acted on: a job past its date stays until it
     leaves the list.
   - Country codes stay as sent (`Lyon, FR`), not turned into names.
   - A job whose page URL changes (a title edit on some sites) is
     delisted and comes back as a new job.
     Decided 2026-12-13 (#31, point 6): left as it is until it is seen
     more often (once so far). Idea for then: key the job by a stable id
     from the URL or the block's `identifier`, where that is stable (on
     one site `identifier.value` changes).
   - A changed description is seen up to a day late.
   - A job that really left the site but is still in the list stays for
     3 refreshes: a stored job is dropped only after 3 "no job here"
     answers in a row, one per poll (after a miss the page is read again
     on the next poll), so one bad answer never delists it.
   - A board whose list becomes empty fails for 24 h (`refresh_after`);
     only a list that stayed empty that long is believed (all its jobs
     are then delisted). The same for a new board with an empty list,
     after a lost cache file, and for a `#filter` that matches nothing
     while jobs are stored.
   - A wrong list page: `company add` reads the list once and warns
     when it cannot be read, has 0 job URLs, or names only its own page
     (#31, point 7). Not caught: a list whose URLs are other pages that
     are not job pages (the sitemap of a whole website), and a list page
     that redirects (`/` to `/de/`) and names only the page it lands on;
     the line's `first:` URL is the only hint. Boards added before are
     not checked (that is for `company check`). A wrong slug is never
     changed: `company deactivate <id>`, then add the board again (#25).
   - A page that fails 3 polls in a row before it was ever read is taken
     as "no job here" (one log line), so the board can finish without it.
   - A new big board fails its first polls (1,184 pages = 6 polls = 3
     hours), then appears whole.

Seen but not worth a client yet (one small company each): Gem (shaped
like Greenhouse; cheap if needed), SAP SuccessFactors, rexx, Rippling,
HiBob, Kula, Breezy, BambooHR, GoHire, Oracle Recruiting Cloud, iCIMS.

## JSON-LD client: later (review of #24)

- ~~**Slugs from the web UI** (Phase 3): refuse hosts that resolve to
  loopback, private, link-local or CGNAT addresses.~~ Done (#75): the
  default client of JSON-LD connects only to public addresses, checked after
  DNS (`source.NewPublicOnlyTransport`), in the poll and `company add` too.
- **A web page under a name that leads to the VM** (DNS rebinding, review of
  #75): the check for forms of another site compares Origin with Host, and
  such a page has both equal. It must know the tailnet address and port.
  Done for `/profile` (#76, `internal/web/own_host.go`), because it shows
  private text. Still open for the other pages: put `onlyForOwnHosts` around
  the whole handler.
- **`acme` and `Acme` are two companies** (review of #75), in `company add`
  and on the page. On Personio and Workday the slug is (part of) a host name,
  so both are the same board and its jobs are stored twice.
- **Job text is hostile**: the site writes it. Phase 3 shows it with
  `html/template` only (never `template.HTML`); Telegram alerts send plain
  text, or escape it for `parse_mode`; LLM prompts put it between
  delimiters, as data.
- **A board that is still filling counts as failed**: a new big board
  answers "not finished" for its first polls, and the poller counts each
  one with `markFailure`. Idea: a sentinel error that the poller treats
  like a rate limit. The poller is core code.
- **`page_delay` and `Crawl-delay` are per worker, not per host**: since
  #29 two boards on one host (one sitemap, two filters) share that host's
  pool, at most `poll.workers_per_ats` (2) workers. Each worker pauses on
  its own (`page_delay`, or the longer `Crawl-delay` of `robots.txt`), so
  the host can still get two requests at the same time.
- **Known limits of #31** (failed page reads, `robots.txt`):
  - A blocked board with only 1 or 2 listed pages never fails; it only
    logs the failed reads.
  - A new board whose pages are all blocked fails 3 polls. Then its pages
    are stored as "no job here", and the board is quiet for about a day
    before it fails again.
  - `robots.txt` is requested on every fetch that reads 2 or more pages;
    it is not cached.
  - The first job page after the `robots.txt` request waits only the
    worker's pause, not the `Crawl-delay`.
  - One job per `@id`: a listed page that holds a job and has job pages
    under it (`/careers`, `/careers/a`, `/careers/b`), all with one `@id`,
    hides the jobs under it. Not seen yet. Stricter rule for then: the
    `@id` without its fragment must name the base's URL.
  - One job per `@id`: when the base (`/job/2`) leaves the list or closes,
    the job goes on under its version's URL (`/job/2/fr`). The poller
    delists one and stores one: one false new-job alert.
- **A lost cache file while a site blocks its job pages delists the
  board** (since #23, found in the check of #31): every page fails 3 polls
  and is then stored as "no job here", so the 4th poll succeeds with 0
  jobs and the poller delists every stored job. Needs its own issue.
- **A manual poll next to cron**: a cache save first removes the board's
  old temp files. A manual `gogetjob poll` (cron holds `flock`, a manual
  run may not) can remove the other process's temp file; that save fails
  and the next poll reads those pages again. Nothing is lost.

## Pre-filter: German job boards

The pre-filter word lists are English. Personio boards are often German,
so a German title passes the title lists unseen.

- Seen in the first Personio dev poll (2026-11-29): an accounting clerk job
  ("Sachbearbeiter ... Buchhaltung") was dropped only because its
  department is "Finance", not because of its title.
- Fix: add German words to the lists in `profile/` (title deny list first:
  Buchhaltung, Vertrieb, Werkstudent, Praktikum, ...), with golden cases.
- Check `(m/w/d)` and `(all genders)` in titles: they must not match a word.

## Scoring: later (#28, #39)

Left out of #28 and #39 on purpose:

- **Score again after a profile change**: a new profile gives a new
  `prompt_version`, but jobs already `scored` keep their old score. A
  command to score old jobs again would fix that.
- **Batch API**: half the price, but the answer comes within 24 h instead
  of at once. Worth it for a large backlog, when alerts can wait.
- **Company information** (size, stage), cached for about 30 days as in
  the plan: gives the role and seniority scores more to go on.
- **Stuck scoring jobs**: after 3 failed calls a job stays `detailed` until
  its content changes. The detail stage gives its stuck jobs 3 new tries
  after 24 h (#30). Decide whether scoring should do the same.
- **Tokens of failed answers**: an answer that fails a check was paid for,
  but its tokens are in no `scores` row and not in the summary line, which
  counts saved answers only.
- **Checked red flags are not stored**: the stage drops a red flag whose
  quote is not in the job text, but red flags have no column; they are only
  in `result_json`, as the model sent them. The job page (#42) runs the check
  again (`match.ReadSavedScore`), against the job text of today. Before an
  alert shows red flags, do the same, or add a column for the checked list.

## Smaller items

- **Stuck detail jobs** (#9): after 3 failed detail requests a job stays
  `kept`. ~~It is only tried again when its title or location changes.
  Decide: reset `attempts` after a cool-down, or let the refresh (#10) do
  it.~~ Done (#30): a stuck job waits 24 h after its last failure
  (`applications.last_failed_at`), then gets 3 new tries.

- **`company check`**: a new command that asks each added company's board
  whether its slug is correct (one request per company; "not found" = wrong
  slug). The page `/companies` does this before it adds a board (#75).
  `company add` checks only the form of the slug and sends no request,
  except for a JSON-LD board: it reads that board's list once (1 request,
  plus 1 per child sitemap, 1 s apart, at most 1 minute) and warns when the list cannot be read, has 0 job URLs or names only its
  own page (#31, point 7).
- **ATS auto-detection** (Claude): try a slug on each ATS; `ErrNotFound`
  (404) tells which one it is not.
- **Nightly DB backup** on the VM.
- **`PostedAt` is a string** for now; may switch to `time.Time`.
- **Ashby location quirk** (harmless): the country is appended when the name
  lacks it, so `San Francisco, CA - US` becomes `San Francisco, CA - US, USA`.
