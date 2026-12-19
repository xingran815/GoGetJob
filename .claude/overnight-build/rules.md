These rules are for the builder session of a night run (overnight-build
skill). They add to the general rules of that skill.

- **Core code is delegated.** `CLAUDE.md` says the owner writes the core
  code himself. For night runs he delegated it (2026-12-19): you write
  all of it, the tests first.
- **Go code** follows the `readable-go` skill.
- **No request to a real job board, ATS or career site.** Tests use fake
  servers and the fixtures in `testdata/`.
- **No Telegram message and no real scoring call** to the LLM API. Tests
  use fakes for both.
- **Migrations.** A new migration file gets the next free number on your
  branch. Never change a migration that is already on `main`.
- **Docs in the same change.** When a command, a config key or a rule in
  `CLAUDE.md` changes, update `CLAUDE.md` and the file in `docs/` that
  describes it. This is the one case where you edit `CLAUDE.md`.
