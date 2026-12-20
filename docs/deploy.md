# Deploy to the VM

The VM is an always-on Linux ARM64 machine (host and SSH alias are in the
git-ignored `CLAUDE.local.md`). Deploy from `main`, after the PR is merged.

## Layout on the VM

```
~/gogetjob/
  bin/gogetjob        the binary (bin/gogetjob.prev = the one before)
  config.yaml         settings
  .env                API key, Telegram token and chat ID (private, chmod 600, not in git)
  profile/prefilter.yaml   pre-filter word lists (private, not in git)
  profile/score-profile.md the profile jobs are scored against (private)
  profile/discover.yaml    word lists for new job boards (private, not in git)
  data/gogetjob.db    SQLite DB (WAL)
  data/versions/      old versions of what the page /profile changed (private)
  logs/poll.log       poll output
  logs/discover.log   discover output
  poll.sh             what cron calls every 30 min
  discover.sh         what cron calls for new job boards (see "Discovery run")
```

The web UI (`gogetjob serve`) is a systemd service: see "Web UI" below.

`poll.sh`: `cd` to the folder, take `flock -w 5 data/poll.lock` (no two polls
at once), run `migrate && poll`, append to `logs/poll.log`.

`migrate` runs before every poll (a no-op when the schema is current), so a
new binary never polls against an old schema.

## Steps

```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o gogetjob-linux-arm64 ./cmd/gogetjob
scp gogetjob-linux-arm64 <vm>:gogetjob/bin/gogetjob.new
ssh <vm> 'cd gogetjob/bin && cp gogetjob gogetjob.prev && mv gogetjob.new gogetjob'
```

The pre-filter word lists are private, so they are copied by hand, **only
the first time**. Afterwards the file on the VM is the original: change it on
the page `/profile` (see "Profile page" below).

```bash
ssh <vm> 'mkdir -p gogetjob/profile'
scp profile/prefilter.yaml <vm>:gogetjob/profile/prefilter.yaml
```

- Without that file `poll` still fetches, logs `match: prefilter skipped`,
  and the jobs wait in state `new`.
- With an empty or broken file `poll` stops before fetching and says why.
- A changed list only applies to jobs that are still `new`. Jobs already
  `filtered_out`, `kept` or `detailed` keep their state; re-judging them
  is not built yet.
- The `boost:` list in the same file (#40) sets which waiting jobs are
  scored first. It drops nothing, and a changed list applies to every
  `detailed` job from the next poll.
- **Copy a file with a new key only after the binary that knows it is
  deployed**: an unknown key is an error, and `poll` stops before fetching.
  The same on the way back: delete the `boost:` block on the VM before you
  roll back to a binary without it.

The next cron poll migrates. To check at once: `ssh <vm> 'cd gogetjob && ./poll.sh'`
and read `logs/poll.log`. Roll back: `mv bin/gogetjob.prev bin/gogetjob`.

## Workday through Python

Each Workday request is sent as Chrome by a Python worker (curl_cffi)
that is inside the binary (#35). The VM needs, once, **before deploying a
binary with #35**, a Python 3.10 or newer with curl_cffi (on Ubuntu
`python3 -m venv` also needs `sudo apt install python3-venv`):

```bash
scp requirements.txt <vm>:gogetjob/requirements.txt
ssh <vm> 'cd gogetjob && python3 -m venv venv && venv/bin/pip install -r requirements.txt'
```

- `workday.python` defaults to `venv/bin/python`, relative to the folder
  the poll runs in (`poll.sh` does `cd ~/gogetjob`), so this venv needs no
  config line. Elsewhere: set its full path (cron has a short `PATH`).
- When that Python can't import curl_cffi, `poll` logs it at the start
  and only the Workday boards fail (nothing is delisted).
- `python: ""` under `workday:` goes back to Go's transport.

## Scoring: API key and profile (#39)

The scorer calls the Anthropic API. The VM needs, once, **before deploying
a binary with the scorer**, the API key and the private score profile. The
owner copies the key; Claude never handles it.

```bash
scp profile/score-profile.md <vm>:gogetjob/profile/score-profile.md
scp .env <vm>:gogetjob/.env
ssh <vm> 'chmod 600 gogetjob/.env gogetjob/profile/score-profile.md'
```

`.env` holds `ANTHROPIC_API_KEY=...` (see `.env.example`). Cron
reads no shell files, so `poll.sh` loads it, after `cd` and before `exec`:

```sh
[ -f .env ] && { set -a; . ./.env; set +a; }
```

- `set -a` exports every variable the file sets, so `gogetjob poll` sees
  the key. The `[ -f .env ]` check keeps a missing file from stopping the
  whole poll.
- Copy the profile only the first time; afterwards change it on the page
  `/profile` (see "Profile page" below). A new profile gives a new
  `prompt_version`; jobs already scored keep their old score.
- With the key set and the profile missing or empty, `poll` stops at
  start with an error that names the file, and fetches nothing. So copy
  the profile before the key. Without a key, `poll` fetches and does not
  score.
- `score.model` and `score.effort` in `config.yaml` are optional; left
  out, the defaults in `internal/match/score.go` apply.

## Scoring record and debug run (#58)

Every scoring call is recorded in the database, always: table
`score_calls` (the text sent, the answer, failed calls too) and
`score_prompts` (the whole system prompt, once per `prompt_version`).
`migrate` creates both (009); `poll.sh` runs it before every poll.

- Old calls: the scoring stage deletes `score_calls` rows older than
  `score.keep_calls_days` (default 30; 0 = keep forever) at its start. A
  negative value stops the poll at start. `scores` and `score_prompts`
  rows are never deleted. About 1.5 MB a day at the cap of 150 calls.
- Look at the calls: `docs/queries/score-calls.sql` (all calls of one job,
  the failed calls of the last 7 days, tokens per day):

  ```bash
  ssh <vm> 'cd gogetjob && sqlite3 -readonly data/gogetjob.db < docs/queries/score-calls.sql'
  ```

- Send one job to the model now, whatever its state, and see everything
  (prompt version, user message, thinking summary, answer, checks, ids,
  tokens). It writes one `score_calls` row with `is_debug = 1` and nothing
  else: no score, no state change, no alert, not counted for
  `score.max_per_day`. It costs one call.

  ```bash
  ssh <vm> 'cd gogetjob && set -a && . ./.env && set +a && bin/gogetjob score -job 123'
  ```

  `-job` also takes a list (#64): `-job 123,456` sends two jobs, one after
  another, `-job 123,123,123` the same job three times, to see how much the
  scores vary. It costs one call per entry. A failed job does not stop the
  others; a wrong API key or the like does. At the end: one line per call
  with its scores or its error, and the tokens of all calls.

  The output holds the job text: it goes to your terminal, not to a log.
- A broken answer (all scores 0, empty texts, or "eligible" with
  location_fit 0) is a failed attempt, not a score (#64): the job is tried
  again in a later run, at most 3 times. Scores saved before #64 can be
  broken: run `docs/queries/redo-broken-scores.sql` once, after the deploy.
  It sends only those jobs back to `detailed`. The command reads the file
  on the Mac, from the repo folder:

  ```bash
  ssh <vm> 'sqlite3 gogetjob/data/gogetjob.db' < docs/queries/redo-broken-scores.sql
  ```
- A stated deal-breaker of the profile, or a level it rules out
  (`seniority_fit` 0 to 2), caps `overall` at 3, like `not_eligible` (#63).
  Scores saved before #63 have no such cap: run
  `docs/queries/redo-waiting-alerts.sql` once, after the deploy and before
  the next poll. It sends the jobs that wait for an alert back to
  `detailed`; jobs already alerted stay as they are. `flock` waits for a
  poll that still runs: an old one would score or alert them without the cap.

  ```bash
  ssh <vm> 'cd gogetjob && flock data/poll.lock sqlite3 data/gogetjob.db' < docs/queries/redo-waiting-alerts.sql
  ```

## Telegram alerts (#43)

Alerts go to the owner's phone through a Telegram bot. The sender reads two
environment variables, never `config.yaml`: `TELEGRAM_BOT_TOKEN` and
`TELEGRAM_CHAT_ID`. The owner does these steps once; Claude never handles
the token.

1. **Create the bot.** In Telegram, open `@BotFather`, send `/newbot`, give
   a name and a username that ends in `bot`. BotFather answers with the
   token (`123456789:AA...`). It is the bot's password: put it only in
   `.env`.
2. **Start a chat with the bot.** Open the new bot and press Start (or
   send it any message). A bot cannot write to someone who has not written
   to it first.
3. **Find the chat ID.** Add the token line to `.env` first, then read the
   bot's updates. The parentheses run it in a subshell: the token stays out
   of the shell history and is gone from the terminal afterwards.

   ```bash
   ( set -a; . ./.env; set +a; curl -s "https://api.telegram.org/bot$TELEGRAM_BOT_TOKEN/getUpdates" -d 'allowed_updates=["message","callback_query"]' )
   ```

   Keep `callback_query` (the taps on the buttons, #73) in that list: Telegram
   remembers the list and throws everything else away.

   If `gogetjob serve` already runs with this bot, stop it first and start it
   again afterwards: only one program at a time may ask for updates. `serve`
   asks only for taps, so the first answer can be empty: send the bot a new
   message and run the command again.

   The answer has `"chat":{"id":123456789,...}`: that number is the chat
   ID. An empty `"result":[]` means step 2 is missing, or was more than
   24 hours ago (Telegram keeps updates for 24 hours): send the bot a new
   message and run it again.
4. **Set the variables.** `.env` on the VM (`chmod 600`) gets two more
   lines; `poll.sh` already loads `.env` (see the scoring section above):

   ```sh
   TELEGRAM_BOT_TOKEN=123456789:AA...
   TELEGRAM_CHAT_ID=123456789
   ```

   Edit it on the VM, or in the Mac's `.env` and `scp` it as above.
5. **Check.** From the Mac, two made-up alerts to the real chat: a silent
   one, then a top fit that rings:

   ```bash
   ( set -a; . ./.env; set +a; TELEGRAM_LIVE=1 go test ./internal/telegram -run TestSend_Live -count=1 -v )
   ```

   On the VM, the first good job sends the first real alert; a wrong value
   shows up in `logs/poll.log` as below.

- Neither variable set: no bot yet, no alerts.
- Only one set: `poll` stops at the start, before fetching anything, with
  an error that names the missing one.
- Every failure that is not one alert's fault stops the alerts of that
  poll and counts no try; the next poll tries again. The token is never in
  a log line.
  - bad token (401) or malformed token (404): check `TELEGRAM_BOT_TOKEN`
  - "chat not found", "not enough rights", or the group became a
    supergroup (400): check `TELEGRAM_CHAT_ID`
  - another 400 while no send of the run reached the chat ("refused in a
    row, check the chat", or "refused and no send reached the chat"):
    most likely the chat; no job is blamed
  - bot blocked (403): unblock the bot in Telegram
  - rate limit (429): nothing to do; the error says how long to wait, when Telegram says
  - network or Telegram down (timeout, 5xx): nothing to do
- Telegram rejects one alert's text (400 "message is too long" or an empty
  text): only that job fails; the next polls try it again, 3 tries in all. A
  job in several cities then goes out with its next best posting (#68).
- Telegram refuses one alert with another 400, also without buttons, and
  a send of the same run reached the chat (before it, or right after it):
  that job's text is the likely cause, so it counts as a failed try for
  that job (3 in all) and the run goes on. If it is the only job of the
  run, the run stops and the job is tried again next poll.
- Telegram refuses a button (any other 400, e.g. because the host name in
  `notify.base_url` has no dot): the alert goes out again with the
  addresses as text, and if that is refused too, also without like and
  dislike (#73). The log line `match: notify buttons refused` and
  `alert_sends.buttons_refused` say why (#71).
- Only a top fit rings (`notify.top_overall`, default 8.0). The best job of a
  run is sent last, so it is the last message in the chat (#71).
- Set `notify.top_overall` in `config.yaml` only after the new binary is
  there: an older one stops every poll on a key it does not know. Before a
  rollback, delete the key.
- One job posted in several cities gives one message that names the cities
  (#68). A new city within 30 days after it gets none. The log says so:
  `match: notify joined job=4813: same job as 4812`, and `joined=` in the
  summary line counts them. All postings without a message of their own:

  ```bash
  ssh <vm> "cd gogetjob && sqlite3 -readonly data/gogetjob.db \"SELECT job_id, reason FROM applications WHERE state = 'notified' AND reason IS NOT NULL\""
  ```

- A job with progress, e.g. applied, gets no alert (#72). A binary from before
  #72 does not know the progress: after a rollback it can alert such a job.

## Alert record and debug run (#59)

Every alert send is recorded in the database, always: table `alert_sends`,
one row per send, failed ones too (the exact text, the `scores` row it was
built from, Telegram's status and message id, the error, `is_systemic`,
the duration, whether it was silent, its buttons). Never the token or the
chat ID. `migrate` creates it (010, 012);
`poll.sh` runs it before every poll. Rows are never deleted: only good jobs
get an alert, so the table stays small.

- Look at the sends: `docs/queries/alert-sends.sql` (all sends of one job,
  the failed sends of the last 7 days, jobs that got more than one alert):

  ```bash
  ssh <vm> 'cd gogetjob && sqlite3 -readonly data/gogetjob.db < docs/queries/alert-sends.sql'
  ```

- See the alert one job would get, whatever its state, from its newest
  `scores` row: it prints the message text, the buttons, whether it rings,
  and the `scores` row id. It sends nothing and writes nothing, so it needs
  no `.env`. A job without a `scores` row is an error. It shows this posting
  alone, without the other cities of the job (#68).

  ```bash
  ssh <vm> 'cd gogetjob && bin/gogetjob notify -job 123'
  ```

## Web UI (#42)

`gogetjob serve` shows one page per job, `/jobs/<id>`: the address the
alerts link to, the company list, `/companies`, and the page that changes
your wishes, `/profile` (see "Profile page" below). It also receives the
taps on the buttons of the alerts (next section). It has no login: only the
tailnet may reach it, so it listens on the VM's Tailscale address. `serve`
refuses to start with `0.0.0.0`, `[::]` or no host.

Do the steps in this order. The unit needs sudo: the owner installs it.

1. **The new binary first** (Steps, above). An older binary stops on a key
   it does not know, so a `serve:` block before the binary stops every poll.
   `serve` never migrates, so migrate before it starts (it waits for a poll
   that still runs):

   ```bash
   ssh <vm> 'cd gogetjob && flock data/poll.lock bin/gogetjob migrate'
   ```
2. **Then the two keys** in `config.yaml` on the VM (values made up;
   `tailscale ip -4` on the VM prints the real address):

   ```yaml
   notify:
     base_url: http://gogetjob.example.test:8080   # the VM's full Tailscale name (with dots), as the phone reaches it
   serve:
     addr: 100.64.0.7:8080                         # the VM's Tailscale address
   ```

   Both name the same port. Not set, `serve` listens on `127.0.0.1:8080`,
   which the phone cannot reach. `serve` answers only these two names (and
   `localhost` on `127.0.0.1`): opened through any other name, a page is
   `421 Misdirected Request`. Its first log lines list the names.
3. **The unit**, as `/etc/systemd/system/gogetjob-serve.service`; put the
   VM's user in place of `<user>`:

   ```ini
   [Unit]
   Description=GoGetJob web UI
   Wants=network-online.target
   After=network-online.target tailscaled.service

   [Service]
   User=<user>
   WorkingDirectory=/home/<user>/gogetjob
   # The Telegram variables, for the taps (#73).
   EnvironmentFile=/home/<user>/gogetjob/.env
   ExecStart=/home/<user>/gogetjob/bin/gogetjob serve
   # At boot the Tailscale address may not be there yet: serve then exits
   # with an error, and systemd tries again every 5 s.
   Restart=on-failure
   RestartSec=5

   [Install]
   WantedBy=multi-user.target
   ```

   ```bash
   sudo systemctl daemon-reload
   sudo systemctl enable --now gogetjob-serve
   ```
4. **Open the page.** On a device in the tailnet, open the link of an
   alert, or `http://<vm-tailscale-name>:8080/jobs/<id>` with a job id from
   the database. `/` and `/jobs` answer 404 until the job list exists (#74).

- After every later deploy: first `migrate` as in step 1, then `sudo
  systemctl restart gogetjob-serve`. Until then the old binary goes on
  running. On an old schema, pages can answer 500.
- A new company: `/companies`, "Add company". `serve` sends the check with the
  poll's settings (`poll.*`, `workday.python`), read at its start: a wrong
  value stops `serve` too.
- JSON-LD boards are read only from public addresses (#75). With a proxy in
  the environment (`HTTPS_PROXY`), the proxy needs a public address too.
- Is it running, and why not: `systemctl status gogetjob-serve` and
  `journalctl -u gogetjob-serve -n 50`. The first line names the address:
  `serve: listening on http://100.64.0.7:8080`.
- Roll back to a binary without #42: `sudo systemctl disable --now
  gogetjob-serve` and delete the `serve:` block first, or every poll stops.

## Like and dislike (#73)

Each alert has the buttons "👍 Like" and "👎 Not for me"; the job page has the
same two and a field for own words. `gogetjob serve` receives the taps, so it
needs the two Telegram variables of `poll`.

- **The unit needs `EnvironmentFile=`** (step 3 above). A unit installed
  before #73 lacks it: add the line, then `sudo systemctl daemon-reload` and,
  after `migrate`, `sudo systemctl restart gogetjob-serve`.
- The second log line says whether it works: `serve: receiving Telegram
  taps`, or `serve: no Telegram taps: … are not set`. With only one of the two
  set, `serve` does not start.
- Check: tap "👍 Like" below an alert. Within a second or two the button says
  "👍 Liked", and the log says `telegram: tap saved job=…`. Alerts sent
  before #73 have no such buttons: use the job page.
- `telegram: receive taps: …; trying again in …`: Telegram cannot be reached;
  the pages go on working. The pause grows from 1 s to 5 min. Telegram keeps
  taps up to 24 hours, so a short outage loses none.
  - status 401 or 404: check `TELEGRAM_BOT_TOKEN`
  - status 409: a second `serve` runs with the same bot (e.g. on the Mac), or
    the bot has a webhook. Only one may ask for taps.
- `telegram: tap ignored: …` says why a tap did not count: another chat (then
  check `TELEGRAM_CHAT_ID`), a broken button, or a job or board that is not in
  this database.
- How many alerts were right, for all, per score range and per reason:

  ```bash
  ssh <vm> 'sqlite3 -readonly gogetjob/data/gogetjob.db' < docs/queries/feedback.sql
  ```

  It changes nothing by itself: set `notify.min_overall`, `notify.top_overall`
  and the profile on the page `/profile`, with these numbers.

## Profile page (#76)

`/profile` changes the scoring profile, the word lists and the two alert
thresholds. You see what a change does before you save it. The next poll uses
it; no restart.

**The files on the VM are the original now.** Copy them to the Mac after a
change, for a backup and for the tests that read them:

```bash
scp <vm>:gogetjob/profile/prefilter.yaml <vm>:gogetjob/profile/score-profile.md profile/
```

**Never copy them the other way**: that would undo, without a question, what
you changed on the page. The same holds for `config.yaml`.

- The page opens under the names that `serve` answers (above: `serve.addr`
  and the host name of `notify.base_url`). Any other name gets a 421.
  `serve` reads `notify.base_url` at its start.
- `serve` changes the files that its flags name (`-prefilter`,
  `-score-profile`, `-config`), so give it the same ones as `poll`.
- Every save keeps the old text in `data/versions/<part>/`, named by the UTC
  time of the save, the last 20 per part. The page brings one back, with a
  preview. By hand, when `serve` is down:

  ```bash
  ssh <vm> 'cd gogetjob && ls data/versions/word-lists && cp data/versions/word-lists/<time> profile/prefilter.yaml'
  ```

  An old version of `config.yaml` is the whole file, in
  `data/versions/config/`; the page takes only the two thresholds out of it.
- The cost in the preview of the profile comes from the newest rows of
  `score_calls` and the list prices in `internal/match/preview.go`.

## Run only some stages (#57)

For debugging, `poll -stages` runs only the named stages, in pipeline order
(`fetch`, `prefilter`, `detail`, `score`, `notify`). Without the flag, all
five run; cron and `poll.sh` stay as they are.

```bash
ssh <vm> 'cd gogetjob && set -a && . ./.env && set +a && flock -w 5 data/poll.lock bin/gogetjob poll -stages score'
```

- `flock` keeps it from running at the same time as the cron poll; `.env`
  gives it the API key and the Telegram variables, as `poll.sh` does.
- A skipped stage costs nothing: no board request and no Workday Python
  check without `fetch` and `detail`; the word lists are loaded only for
  `prefilter`, `detail` and `score`. `fetch` reads only their
  `location.keep` words, for Workday (as in a full poll).
- A stage started alone only finds jobs waiting in its input state
  (`score` reads `detailed`, `notify` reads `scored`). On a database where
  every job is already scored, `-stages score` does nothing. Putting jobs
  back is SQL by hand, as in `docs/queries/redo-workday-details.sql`.
- The first log line says what runs:
  `poll: stages=score skipped=fetch,prefilter,detail,notify`.
- An unknown name or an empty list exits with code 2 and runs nothing.

## Import a list of job boards (#98)

`discover import` loads a list of job boards as **candidates**: boards that
are not in the company list yet (`docs/design.md`, "Candidates"). It sends no
request, and the poll does not read candidates.

```bash
scp boards.txt <vm>:gogetjob/data/boards.txt
ssh <vm> 'cd gogetjob && bin/gogetjob discover import data/boards.txt'
```

`no such table: candidates` means the database is not migrated yet: wait for
the next poll, or run `flock data/poll.lock bin/gogetjob migrate` there.

One board per line, `<ats> <slug> [name ...]`, the words of `company add`.
Example: `docs/boards.example.txt`. It prints one summary line, then one line
per invalid line:

```
discover import: added=412 company=9 candidate=30 invalid=2
line 17: unknown ats "greenhous"
line 80: workday slug "acme": slug has 1 parts, want 3: tenant/wdN/site, like acme/wd1/AcmeCareers
```

- `company`, `candidate`: the board is one already, so nothing changed. The
  same file can be imported again at any time.
- A word that starts with `#` begins a comment, so a name cannot have one
  (`Studio #5`). A `#` inside a word stays, as in a `jsonld` slug.
- Invalid lines are left out and the exit code is still 0. It is 1 when the
  file cannot be read or the database fails; after a database error, import
  the file again.

## Add the job board of a website (#103)

`discover add` looks for the job board of a company on its website and adds it as
a candidate (`docs/design.md`, "From a website to its board"). The next discovery
run vets it. It sends **real requests** to the website, at most 5, with 5 to 7 s
between two.

```bash
ssh <vm> 'cd gogetjob && bin/gogetjob discover add https://www.example.com'
```

| It prints | Exit code |
|---|---|
| `candidate added: ashby exampleco (ExampleCo)` | 0 |
| `already a candidate: …`, `already a company: …` | 0 |
| `no board found for https://www.example.com` | 1 |
| `discover add: https://www.example.com: unexpected status 404`: the website cannot be read | 1 |

- After `no board found` the website is kept for the day a client exists (next
  section): `unsupported candidate added: example-ats.test https://… (ExampleCo)`,
  or `… changed: …` or `already a candidate: …`.
- There can be more lines. `job system: jobs.example-ats.test`:
  the website uses a job system the tool has no client for. `not read: …`: a
  careers page that could not be read, so the board may be there.
- `scheme "http", want https`: type the address with `https://`.
- `… is not a public address`: the website, or a page it leads to, is in a private
  network. It is not asked.
- Wrong board (the website links to the board of another company first): the
  vet judges it like any other, and "Skip" in Telegram or `company deactivate`
  removes it. The right one: `company add`.
- Key in `config.yaml`, block `discover`, optional: `resolve_max_requests` (5).
  Add it on the VM only after the binary that knows it is deployed.

## Companies whose job system has no client (#104)

```bash
ssh <vm> 'cd gogetjob && bin/gogetjob discover unsupported'
ssh <vm> 'cd gogetjob && bin/gogetjob discover unsupported example-ats.test'
```

The first one counts the companies that `discover add` found no board for, per job
system, most companies first. The second one lists those of one system: name,
website, address of the jobs. Both send no request.

```
example-ats.test     14
custom               9
other-ats.test       3
```

- `custom`: the jobs are on the company's own site, or the website points to no
  job system.
- After the deploy of a new client, the next `gogetjob discover` moves the
  companies whose saved address is a board of that client to the boards to vet.
  The log says `discover: 14 unsupported boards have a client now and are new;
  0 stay, because …`.
- Companies that are still listed then have only their careers page or website as
  address: run `discover add <website>` again for them.

## Word lists for new job boards (#99)

A **vet** reads the board of a candidate once and counts its **passes**, the
jobs that fit you (`docs/design.md`, "The vet"). Only `gogetjob discover` (next
section) needs this file; the poll does not.

```bash
cp docs/discover.example.yaml profile/discover.yaml   # then put your own words in
scp profile/discover.yaml <vm>:gogetjob/profile/discover.yaml
```

| List | Where it must be | How many |
|---|---|---|
| `title` | in the title | 1 |
| `strong` | in the job description | 1 |
| `weak` | in the job description | `weak_needed` (3) different ones |

- The vet uses `profile/prefilter.yaml` too: a job the pre-filter drops is never
  a pass. Without either file `discover` stops and names the missing one.
- Broken YAML, an unknown key or three empty lists are an error that names the
  file, and the line when one line is wrong.
- An entry is read as in `prefilter.yaml`, without its digits: `z100` becomes
  `z`, which is in many texts. Leave such words out.
- The limits are in `config.yaml`, block `discover`: `words` (the path of this
  file), `strong_passes`, `weak_needed`, `max_jds_per_board`,
  `max_failed_in_a_row`, `revet_after`, `retry_after`, and those of the run
  (next section). All are optional. Add a key on the VM only after the binary
  that knows it is deployed: an unknown key stops the poll.

## Discovery run (#100, #101, #102)

`gogetjob discover` vets all candidates that are due, adds approved boards to the
company list, sends its Telegram messages, then exits. It sends **real
requests** to job boards, slowly: one worker per ATS, 5 to 7 s before each
request.

- At most 15 boards are added per day (UTC), most passes first, and none while
  more than 500 jobs wait for their description or their score
  (`docs/design.md`, "Adding approved boards").
- **To see the results of the vets first**, run `bin/gogetjob discover -no-add`:
  it adds nothing, but still asks in Telegram. Also in `discover.sh`, for as long
  as you like.
- An added board is a normal company: `company list` shows it, and
  `company deactivate <id>` switches it off.

Once, after the deploy of the binary and of `profile/discover.yaml`, make
`~/gogetjob/discover.sh` (`chmod +x`):

```sh
#!/bin/sh
# One discovery run; never two at once. Cron calls it.
cd "$HOME/gogetjob" || exit 1
[ -f .env ] && { set -a; . ./.env; set +a; unset ANTHROPIC_API_KEY; }
exec flock -n data/discover.lock bin/gogetjob discover >> logs/discover.log 2>&1
```

and a cron line (`crontab -e`), here every 6 hours:

```
20 */6 * * * $HOME/gogetjob/discover.sh
```

- **A `discover.sh` from before #102 lacks the `.env` line**: add it, or no
  message is sent. It drops the API key again: a discovery run scores nothing, so
  the Python worker for Workday need not see it.
- **Telegram** (the bot of "Telegram alerts" above), all silent: one message when
  boards were added, and at most `max_asks_per_run` (10) questions about boards
  with fewer than `strong_passes` passes.
  - "Add": a later discovery run adds the board, after those with more passes.
    "Skip": never. The message shows the choice and a button to change it, until
    the board is added.
  - `gogetjob serve` receives the taps. After the deploy, `migrate` and restart it
    before the first discovery run: the old one answers "this button does not
    work".
  - Neither variable set: the log says `no messages are sent: Telegram is not set
    up`. Only one set: `discover` does not start.
  - `… was not sent: telegram: …`: the exit code stays 0. A question is asked again
    in the next run, the message about added boards is not. What the errors mean:
    "Telegram alerts" above.
- A long run is fine: `flock -n` skips the next one while it goes on. 500 boards
  with one request each take about 50 minutes; one Workday board can need 200
  requests, about 25 minutes.
- **The poll goes first.** While `poll.sh` holds `data/poll.lock`, `discover`
  asks no board and looks again every 30 s. The log says `discover: a poll is
  running`. A poll started by hand without `flock` is not seen.
- **Change `flock -n` to `flock -w 5` in `poll.sh`** (wait up to 5 s), if it is
  older than #100. A look at the lock takes some microseconds; with `-n`, a poll
  that starts in just that moment is skipped.
- The log has one line per board and ends with the summary:

  ```
  discover: lever "example-co": ask passes=2 jobs_seen=41 jds_read=0 error=""
  discover: lever "example-two": added as company 41, passes=8
  discover: 7 approved boards wait: 15 added today
  discover: lever "example-co": the owner is asked, passes=2
  discover: vetted=6 approved=1 ask=1 no_match=2 incomplete=2 stopped_hosts=1 added=1 waiting=7
  ```

- `waiting`: approved boards that are not in the company list yet (0 after a
  stopped run: not counted). The lines before say why: `15 added today`,
  `backlog of 812 jobs`, `lever answered 429 in this run`, `-no-add`, or
  `the slug or the ATS is refused`.
- `incomplete`: the board could not be read; it is tried again after
  `retry_after`. `stopped_hosts`: hosts that answered 429 (too many requests).
  Their other boards wait for the next run.
- Stop a run: `pkill -TERM -f '^bin/gogetjob discover'`. The results so far are
  saved, and the exit code is 0. It is 1 for a wrong config, a missing file or a
  database error.
- `no such table: candidates`, `no such column: added_at` or
  `… stopped_at_jd_limit`: wait for the next poll, which migrates.
- Keys in `config.yaml`, block `discover`, all optional: `request_delay`,
  `request_jitter`, `max_boards_per_run`, `poll_lock`, `poll_wait`,
  `max_adds_per_day`, `max_backlog`, `max_asks_per_run`.
