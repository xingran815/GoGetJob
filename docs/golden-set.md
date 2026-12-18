# The golden set

About 60 real jobs, one row per job with the result it must get at every
stage (#70). It shows which stage a new word, prompt or score formula breaks.

```
              word filter   relevance check   score            alert
job A   ──▶   drop          –                 –                –
job B   ──▶   keep          drop              –                –
job C   ──▶   keep          pass              0 to 3 (capped)  no
job D   ──▶   keep          pass              8 to 10          yes, top fit
```

It is private, because the labels show what the owner wants. It lives in the
git-ignored `profile/golden/`, and the tests skip where that folder is missing
(CI, a fresh clone, a worktree).

| File | What |
|---|---|
| `golden.yaml` | the rows: facts, expected results, one line why |
| `jobs/<id>.txt` | the job text, never changed |
| `answers/<id>.json` | the model's answer of the last paid run |

## Run it

| Part | Checks | Cost |
|---|---|---|
| free | word filter, queue order, cap, overall, alert, message text | nothing, no network |
| paid | the prompt: one real scoring call per job with `check: pass` | about 1.1 cents per call, $0.50 in all |

The free part is in every `go test ./...`. Alone:

```bash
go test ./internal/match -run TestGolden -v
```

The paid part needs `ANTHROPIC_API_KEY` and takes about 2 minutes. It prints
the expected and the real results, the cost, and each call that failed or
whose answer failed a check (a job may take up to 3 calls). It also replaces
the recorded answers, which the free part uses from then on. Run it after a
change of the prompt, the schema, the model or `score-profile.md`:

```bash
ANTHROPIC_LIVE=1 go test ./internal/match -run TestGolden_Live -count=1 -v
```

In a worktree, link the private files first. `profile/` stays git-ignored
because it is a real folder:

```bash
mkdir -p profile && ln -s <main checkout>/profile/{golden,prefilter.yaml,score-profile.md} profile/
```

## When a row fails

1. The tool is wrong: fix the word list, the prompt or the formula.
2. The label is wrong: fix the label. With `corrected_on`, the owner set it:
   ask first.
3. The tool is wrong, and the fix is for later: add `known_miss` with the
   stage and the reason. The row then does not fail, and it fails again once
   the tool gets it right, so the line cannot be forgotten.

## Add a job

1. Copy the VM's database, never ask a live job board:

   ```bash
   ssh <vm> 'sqlite3 "file:gogetjob/data/gogetjob.db?mode=ro" ".backup /tmp/copy.db"' && scp <vm>:/tmp/copy.db . && ssh <vm> rm /tmp/copy.db
   ```

2. Print the row and save the text, with the job's id instead of 123:

   ```bash
   sqlite3 -cmd ".parameter set :id 123" copy.db < docs/queries/golden-job.sql
   ```

3. Paste the row into `golden.yaml` and add the labels. Decide them from the
   job text and the profile, not from the score the tool gave:

   ```yaml
       want: {filter: keep, queue: ranked, check: pass, score: [6.5, 8.5], alert: yes}
       why: "GPU clusters in a target country, asks for 3 years"
   ```

   | Label | Values |
   |---|---|
   | `filter` | `keep`, `drop` |
   | `queue` | `ranked` (a boost word matches), `zero` |
   | `check` | `pass`, `drop`: the relevance check (#69); its test comes with it |
   | `score` | lowest and highest overall that is fine, never one exact number |
   | `alert` | `yes`, `no`; must agree with `score` and `alert_line` |

   Leave out every stage after a `drop`.
4. With `check: pass`, run the paid part once: the new job needs an answer.

A row without an `id` has only a title. It checks the word filter and the
queue order, for a job whose text is not at hand.
