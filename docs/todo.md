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
Run:        ├─ stop handing out companies (select: send or ctx done)
            ├─ workers finish the company in hand; a fetch cut off by
            │  the cancel is NOT counted as markFailure
            └─ after wg.Wait: if ctx was cancelled → return "poll cancelled"
main:       └─ print "poll: interrupted, stopped cleanly", exit code 1
```

Four small changes:

1. `main.go`: build ctx from the signals (Ctrl-C = SIGINT, and SIGTERM,
   which cron/systemd send) instead of `context.Background()`.
2. `Run`, send loop: wait for "a worker took it" **or** "ctx cancelled";
   on cancel, stop sending.
3. `process`: if the fetch failed *because* the run was cancelled, skip
   `markFailure` (the company did nothing wrong).
4. End of `Run`: if ctx was cancelled, return that as the error, so `main`
   prints one clear message instead of a list of "context canceled".

## Rate limits (429): investigate when one shows up

Agreed rule for now (simple): a 429 (`source.ErrRateLimited`) is logged, sets
`last_polled_at`, leaves `consecutive_failures` alone and delists nothing.
A company stuck behind rate limits shows up as an old `last_success_at`
(e.g. older than ~2h → flag it in the UI / alert, Phase 3).

Detail stage (#30): a 429 stops only the host it came from, for the rest of
the run (Workday: that tenant; SmartRecruiters: all its companies). One
request at a time, `detail.request_delay` between two. Log line:
`match: detail rate limited ats=… host=… job=…`.

No 429 seen yet. **When one shows up, investigate before changing code:**

- Which ATS, how many companies in the same run, at what time?
- Did *every* company on that ATS get a 429? Rate limits are usually per IP /
  API key, so they hit the whole ATS, not one company.
- Does the response have a `Retry-After` header?

Possible fixes, depending on what we find:

- After the first 429 from an ATS in a run, skip that ATS's other companies
  for the rest of the run.
- Fewer workers per ATS, or a short pause between requests to one ATS.
- Counting rate-limited runs per company (rejected for now: needs a new
  column, and `last_success_at` already gives the signal).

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
   - Time: one board has 5 minutes for all its queries, about a second
     per page of 20 jobs. More than roughly 5,000 jobs for one board
     (wanted countries plus remote) runs out of time and fails every
     poll; nothing is delisted. Measured: 2,567 jobs took 160 s.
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
   at most 50 per poll; a board appears only when every listed page has
   been read. Open:
   - Career pages with plain links and no `ItemList`, gzip sitemaps, and
     microdata (`itemtype=`) instead of JSON-LD are not read.
   - `robots.txt` is not read: check it by hand when adding a site.
   - `validThrough` is not acted on: a job past its date stays until it
     leaves the list.
   - Country codes stay as sent (`Lyon, FR`), not turned into names.
   - A job whose page URL changes (a title edit on some sites) is
     delisted and comes back as a new job.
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
   - A page that fails 3 polls in a row before it was ever read is taken
     as "no job here" (one log line), so the board can finish without it.
   - A new big board fails its first polls (1,184 pages = 24 polls = 12
     hours), then appears whole.

Seen but not worth a client yet (one small company each): Gem (shaped
like Greenhouse; cheap if needed), SAP SuccessFactors, rexx, Rippling,
HiBob, Kula, Breezy, BambooHR, GoHire, Oracle Recruiting Cloud, iCIMS.

## JSON-LD client: later (review of #24)

- **Slugs from the web UI** (Phase 3): today only `company add` takes a
  slug. When the web UI does, refuse hosts that resolve to loopback,
  private, link-local or CGNAT addresses: a `net.Dialer.Control` check
  after DNS (it also catches a DNS answer that changes later). Add CSRF
  protection to that form.
- **Job text is hostile**: the site writes it. Phase 3 shows it with
  `html/template` only (never `template.HTML`); Telegram alerts send plain
  text, or escape it for `parse_mode`; LLM prompts put it between
  delimiters, as data.
- **A board that is still filling counts as failed**: a new big board
  answers "not finished" for its first polls, and the poller counts each
  one with `markFailure`. Idea: a sentinel error that the poller treats
  like a rate limit. The poller is core code.
- **`page_delay` is per board, not per host**: two boards on one host
  (one sitemap, two filters) are read by two workers, so the host gets two
  requests at the same time.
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

## Smaller items

- **Stuck detail jobs** (#9): after 3 failed detail requests a job stays
  `kept`. ~~It is only tried again when its title or location changes.
  Decide: reset `attempts` after a cool-down, or let the refresh (#10) do
  it.~~ Done (#30): a stuck job waits 24 h after its last failure
  (`applications.last_failed_at`), then gets 3 new tries.

- **`company check`**: a new command that asks each added company's board
  whether its slug is correct (one request per company; "not found" = wrong
  slug). `company add` stays as it is: it checks only the form of the slug
  and sends no request.
- **ATS auto-detection** (Claude): try a slug on each ATS; `ErrNotFound`
  (404) tells which one it is not.
- **Nightly DB backup** on the VM.
- **`PostedAt` is a string** for now; may switch to `time.Time`.
- **Ashby location quirk** (harmless): the country is appended when the name
  lacks it, so `San Francisco, CA - US` becomes `San Francisco, CA - US, USA`.
