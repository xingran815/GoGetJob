-- 015_candidates.sql: every job board the discovery has seen (issue #97).
--
-- A candidate is a job board that is not in the company list yet. Rows are
-- never deleted, so no board is vetted or suggested twice.
--
--   new ─▶ vet ─▶ approved ─▶ added          strong_passes or more, or the owner said Add
--            ├──▶ ask ─▶ approved / skipped  fewer passes: the owner decides
--            ├──▶ no_match                   0 passes; vetted again at next_vet_at
--            └──▶ incomplete                 the vet did not finish; again at next_vet_at
--   unsupported                              no client for its ATS
--
-- vet    read the board once and count its passes
-- pass   a job on the board that fits the owner
--
--   ats, slug       as in companies (ats_slug), letter for letter. Only an
--                   'unsupported' row may name an ats without a client, so
--                   ats has no CHECK
--   name            company name; NULL = not known
--   website         the address the board was found through; NULL = none
--   source          where it was found, e.g. 'file:boards.txt', 'manual'
--   status          one of the words above. The CHECK stops a misspelt one,
--                   which no query would find. A new word needs a rebuild of
--                   this table; that is simple while no table points at it
--   passes, jobs_seen, jds_read   numbers of the last vet (JD = job description)
--   examples        up to 3 passing jobs of the last vet, as JSON:
--                   [{"title":"Platform Engineer","location":"Oslo"}]
--   vet_error       what went wrong in the last vet: why it did not finish, or
--                   e.g. 'board not found' of a finished one; NULL = nothing
--   found_at        when the board was first saved here
--   vetted_at       when the last vet was saved; NULL = never
--   next_vet_at     no vet before this time; NULL = no date
--   decided_at      when the owner chose Add or Skip, else when the board was
--                   added; nothing else sets it. 'approved' with NULL = the
--                   vet approved it, so a later vet may change it
--   asked_at        when the owner was asked in Telegram; NULL = not yet
--   company_id      the companies row of an 'added' board; else NULL
--
-- All times are UTC RFC 3339.
--
-- A new table only: nothing to copy, nothing an older row could break.

CREATE TABLE candidates (
    id          INTEGER PRIMARY KEY,
    ats         TEXT NOT NULL,
    slug        TEXT NOT NULL,
    name        TEXT,
    website     TEXT,
    source      TEXT NOT NULL,
    status      TEXT NOT NULL CHECK (status IN
                  ('new', 'approved', 'ask', 'skipped', 'no_match',
                   'incomplete', 'added', 'unsupported')),
    passes      INTEGER NOT NULL DEFAULT 0,
    jobs_seen   INTEGER NOT NULL DEFAULT 0,
    jds_read    INTEGER NOT NULL DEFAULT 0,
    examples    TEXT NOT NULL DEFAULT '[]',
    vet_error   TEXT,
    found_at    TEXT NOT NULL,
    vetted_at   TEXT,
    next_vet_at TEXT,
    decided_at  TEXT,
    asked_at    TEXT,
    company_id  INTEGER REFERENCES companies(id),
    UNIQUE (ats, slug)
);
