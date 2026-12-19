These rules are for the builder session of a night run (overnight-build
skill). They add to the general rules of that skill.

- **Core code is delegated.** `CLAUDE.md` says the owner writes the core
  code himself. For night runs he delegated it (2026-12-19): you write
  all of it, the tests first.
- **Go code** follows the `readable-go` skill.
- **No request to a real job board, ATS or career site.** Tests use fake
  servers and the fixtures in `testdata/`. Do not run `gogetjob poll`,
  `gogetjob score`, `gogetjob notify` or `gogetjob company add` to see
  whether something works, and do not use `curl` against a board.
- **No Telegram message and no real scoring call** to the LLM API. Tests
  use fakes for both.
- **The deployed tool** runs on the same machine. Do not look for it and
  do not touch it: its folder, database, config, cron job or service.
- **Migrations.** A new migration file gets the next free number on your
  branch. Never change a migration that is already on `main`.
- **Docs in the same change.** When your change adds or changes a
  subcommand, a flag or a config key, or makes a line of `CLAUDE.md`
  wrong, update that line in `CLAUDE.md` and every file in `docs/` that
  names it (search for the name). Edit `CLAUDE.md` for nothing else.
