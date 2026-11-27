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
