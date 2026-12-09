# Deploy to the VM

The VM is an always-on Linux ARM64 machine (host and SSH alias are in the
git-ignored `CLAUDE.local.md`). Deploy from `main`, after the PR is merged.

## Layout on the VM

```
~/gogetjob/
  bin/gogetjob        the binary (bin/gogetjob.prev = the one before)
  config.yaml         settings
  profile/prefilter.yaml   pre-filter word lists (private, not in git)
  data/gogetjob.db    SQLite DB (WAL)
  logs/poll.log       poll output
  poll.sh             what cron calls every 30 min
```

`poll.sh`: `cd` to the folder, take `flock -n data/poll.lock` (no two polls
at once), run `migrate && poll`, append to `logs/poll.log`.

`migrate` runs before every poll (a no-op when the schema is current), so a
new binary never polls against an old schema.

## Steps

```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o gogetjob-linux-arm64 ./cmd/gogetjob
scp gogetjob-linux-arm64 <vm>:gogetjob/bin/gogetjob.new
ssh <vm> 'cd gogetjob/bin && cp gogetjob gogetjob.prev && mv gogetjob.new gogetjob'
```

The pre-filter word lists are private, so they are copied by hand, once
and after every change (`mkdir` is only needed the first time):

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

The next cron poll migrates. To check at once: `ssh <vm> 'cd gogetjob && ./poll.sh'`
and read `logs/poll.log`. Roll back: `mv bin/gogetjob.prev bin/gogetjob`.

## Workday through Python

Each Workday request is sent by a Python worker (curl_cffi) instead of
Go: same method, URL and body, but sent as Chrome (TLS fingerprint,
User-Agent and headers, curl_cffi `impersonate`). The script is inside the
binary; the VM needs a Python with curl_cffi, once, **before deploying
a binary with #35**. curl_cffi needs Python 3.10 or newer (`python3
--version`); on Debian/Ubuntu `python3 -m venv` also needs
`sudo apt install python3-venv`.

```bash
scp requirements.txt <vm>:gogetjob/requirements.txt
ssh <vm> 'cd gogetjob && python3 -m venv venv && venv/bin/pip install -r requirements.txt'
```

- The default `workday.python` is `venv/bin/python`, relative to the
  folder the poll runs in (`poll.sh` does `cd ~/gogetjob`), so this venv
  needs no config line. Another place: set `workday.python` to its full
  path (cron has a short `PATH`).
- When that Python can't import curl_cffi, `poll` logs it at the start
  and every Workday board fails (nothing is delisted); the other ATSs
  poll as usual.
- `python: ""` under `workday:` goes back to Go's transport.
