---
# Settings for the AI review bot. Read from main only; a PR can't change them for itself.
# Each step runs in a throwaway container with the repo at /work. test_setup has network: it downloads the
# Go modules and installs staticcheck. test and lint then run offline on a read-only snapshot of it.
#   test = the two steps of CI (.github/workflows/ci.yml)
#   lint = the three checks of the pre-commit hook (.githooks/pre-commit); staticcheck reads staticcheck.conf
# The image must be at least the `go` line of go.mod: a PR that raises it needs this file raised first.
test_image: golang:1.26-trixie
test_setup: go mod download && go install honnef.co/go/tools/cmd/staticcheck@2026.2.2
test: go build ./... && go test ./...
lint: f=$(gofmt -l .); [ -z "$f" ] || printf "would reformat %s\n" $f; go vet ./...; v=$?; staticcheck ./...; s=$?; [ -z "$f" ] && [ $v -eq 0 ] && [ $s -eq 0 ]
test_network: false
test_timeout_min: 10
# Deep review for the code that writes jobs and delists them: a mistake there loses or hides jobs without
# an error. internal/store/migrations/ and .github/workflows/ are Deep already.
sensitive_paths: [internal/poller/]
---
# Review rules

GoGetJob is a one-person job search tool: `gogetjob poll` runs from cron, fetches job boards, stores the jobs
in SQLite and filters them. Nobody watches a run, so the worst bug is a quiet one: a job that is lost, delisted
by mistake or dropped by a filter without a trace. The owner is learning Go and reads every line.

## Important when broken

- **A failed fetch never delists.** `Source.Fetch` returns `(nil, err)` on any failure and `(empty, nil)` only
  for a board that really is empty. A client that returns a partial list with a nil error (a failed page, a
  cut-off body, an error page with status 200) makes the poller delist live jobs.
- **Sentinel errors stay checkable.** HTTP 404 is `source.ErrNotFound`, 429 is `source.ErrRateLimited`, wrapped
  with `%w` and checked with `errors.Is`. A rate limit is not a failure: it adds nothing to
  `consecutive_failures` or `attempts`.
- **Every response body is read through a size limit** (`decodeBody`, `decodeXMLBody`, `maxBodyBytes`), and
  every request carries the caller's `ctx` and the tool's `userAgent` (except Workday through the Python
  worker, which sends Chrome's User-Agent, #35).
- **One company, one transaction**: jobs, their `applications` rows and the delisting are saved together or not
  at all. A stage that fails changes nothing. No transaction stays open during an HTTP request.
- **A state is never overwritten blindly.** Stage updates keep their `AND state = ...` guard. A changed job
  goes back to `new` only from the Phase 2 states; `notified` and later states are left alone.
- **Stored data is not lost by an update**: `first_seen_at` is set only on insert, and an empty `posted_at`
  from a board never replaces a stored date.
- **The pre-filter drops only on a positive match.** Missing or unreadable data (empty location, unknown
  employment type, bad departments JSON) keeps the job. A contract is never dropped for being a contract.
- **Migrations are append-only.** A migration that is on `main` is never edited: a schema change is a new
  numbered file in `internal/store/migrations/`, and it must work on a database that already holds rows.
- **The database stays shareable**: `store.Open` keeps WAL mode, `busy_timeout` and `foreign_keys`. The SQLite
  driver stays `modernc.org/sqlite` (pure Go, no cgo).
- **Times are UTC, RFC 3339**, and come from the run's clock (`now`) passed down, not from `time.Now()` inside
  a stage or a query.
- **No personal data in the repo** (it is public): no real names, e-mail addresses, home or target places of
  the owner, host names, IP addresses, tokens or chat ids in code, comments, tests, fixtures, docs or log
  examples. Word lists and the profile live in the git-ignored `profile/` and `data/`. Invented test data is
  marked `// made up` and uses hosts such as `example.test`.
- **Tests never call a real job board.** They use `httptest` servers and files in `testdata/`. A test that
  needs the network also fails in the bot's test run, which is offline.

## Also check (Nit unless it causes a failure above)

- A change in behaviour comes with a test, and the test name says the rule
  (`TestStage_FailedRunChangesNothing`, `"contract recruiter still dropped"`).
- A new ATS client follows the existing ones: same constructor shape, same error mapping, a fixture in
  `testdata/`, tests for 404, 429, an empty board and a too-large body, and its name added wherever the others
  are listed (the `companies.ats` CHECK in a new migration, `company add`, `CLAUDE.md`).
- Names: a decision is `keep`, `drop` or `unknown`; states are the DB values (`new`, `kept`, `detailed`,
  `filtered_out`). Report a second word for an idea that already has one, an abbreviation that must be decoded,
  or a function whose name doesn't say what it does. One Nit per name, with the proposed name.
- A rename mixed into a behaviour change: say so once, in the summary. Renames belong in their own commit.
- Error strings: lower case, no trailing period, they name the thing that failed (`"delist jobs for company
  %d: %w"`). Log lines start with the stage and use `key=value`.
- SQL: columns in the same order as the `Scan` arguments; a `COALESCE` or `nullIfEmpty` where a NULL can arrive.

## Don't report

- gofmt, `go vet` and staticcheck findings: the lint step posts them.
- `internal/match/golden_test.go` being skipped: it needs the private `profile/` files and runs only on the
  owner's machine. Don't ask for those files to be committed.
- The open items in `docs/todo.md` (e.g. `Poller.Run` must not run concurrently, no clean shutdown on Ctrl-C),
  unless the PR makes one of them worse.
- Fields that look redundant (e.g. an `isRemote` flag next to a location): ATS fields are kept for later
  analysis on purpose.
- Missing features of later phases (scoring, alerts, web UI, apply agent): see Status in `CLAUDE.md`.
- `docs/phase2-plan.html`, `go.sum` and recorded board answers in `testdata/`: don't review their content,
  except for personal data.
