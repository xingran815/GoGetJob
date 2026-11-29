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

1. **Workday**: the most common system among big hardware vendors.
   - No official API. Careers sites use
     `POST https://{tenant}.wd{N}.myworkdayjobs.com/wday/cxs/{tenant}/{site}/jobs`
     with `{"limit":20,"offset":0,"searchText":"","appliedFacets":{}}`.
   - A company needs 3 values (tenant, `wdN` host, site), not one slug.
   - 20 jobs per page; `total` stops at 2,000. Big boards need
     server-side filters (`searchText`, location / job-family facets)
     instead of paging through everything.
   - The list has no description: one detail request per job; fetch it
     only for new jobs. Expect strict rate limits (429 →
     `ErrRateLimited`).
   - Good core-code exercise (paging, request budget, filters).
2. **SmartRecruiters**: documented public API,
   `GET https://api.smartrecruiters.com/v1/companies/{id}/postings`.
   Shaped like Greenhouse; common in Europe.
3. **Personio**: done (#11), public XML feed on `.jobs.personio.de`, then `.com`.
4. **JSON-LD**: a generic parser for career sites that embed a
   schema.org `JobPosting` block in each job page (for Google Jobs).
   Needs a list of job page URLs first (careers page links or sitemap).
   One parser covers many custom sites.

Seen but not worth a client yet (one small company each): Gem (shaped
like Greenhouse; cheap if needed), SAP SuccessFactors, rexx, Rippling,
HiBob, Kula, Breezy, BambooHR, GoHire, Oracle Recruiting Cloud, iCIMS.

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
  `kept` and is only tried again when its title or location changes. An
  ATS that fails for three polls in a row (not a rate limit) leaves its
  jobs stuck; the sign is `stuck=N` in the `match: detail` log line.
  Decide: reset `attempts` after a cool-down, or let the refresh (#10) do it.

- **ATS auto-detection** (Claude): try a slug on each ATS; `ErrNotFound`
  (404) tells which one it is not.
- **Nightly DB backup** on the VM.
- **`PostedAt` is a string** for now; may switch to `time.Time`.
- **Ashby location quirk** (harmless): the country is appended when the name
  lacks it, so `San Francisco, CA - US` becomes `San Francisco, CA - US, USA`.
