-- 005_more_ats.sql: allow the ATSs of the new clients (issue #11).
--
-- companies.ats may now also be 'smartrecruiters', 'personio', 'workday' or
-- 'jsonld'. The CHECK is widened once for all four clients, so the table is
-- rebuilt only once.
--
-- SQLite cannot change a CHECK constraint, so the table is rebuilt. Migrate
-- runs this file in one transaction, so a failure changes nothing.
--
-- companies is a parent table: jobs and company_info point at it, and the
-- database is opened with foreign_keys ON. That setting cannot be changed
-- inside a transaction, so defer_foreign_keys postpones the check to the
-- commit. Dropping companies counts every child row as an orphan; putting
-- a row back into the new companies (same id) clears that row's count. So
-- the order is: park the rows, drop, create the new table under the real
-- name, put the rows back. (Renaming a companies_new instead would not
-- clear the counts, and the commit would fail.)
--
-- Limits of this rebuild, fine today because none of these exist:
--   - an index or trigger ON companies would be dropped without an error;
--   - a child table with ON DELETE CASCADE / SET NULL would lose its rows
--     or values, because DROP TABLE deletes the rows first.
-- A later migration that adds one of these must not be applied before 005.

PRAGMA defer_foreign_keys = ON;

CREATE TABLE companies_parked AS SELECT * FROM companies;

DROP TABLE companies;

CREATE TABLE companies (
    id                   INTEGER PRIMARY KEY,
    name                 TEXT NOT NULL,
    ats                  TEXT NOT NULL CHECK (ats IN
                           ('greenhouse', 'lever', 'ashby', 'custom',
                            'smartrecruiters', 'personio', 'workday', 'jsonld')),
    ats_slug             TEXT NOT NULL,          -- the company's id in that ATS, e.g. 'nebius'
    careers_url          TEXT,
    active               INTEGER NOT NULL DEFAULT 1,
    last_polled_at       TEXT,
    last_success_at      TEXT,
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    created_at           TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (ats, ats_slug)
);

INSERT INTO companies (id, name, ats, ats_slug, careers_url, active,
                       last_polled_at, last_success_at, consecutive_failures, created_at)
    SELECT id, name, ats, ats_slug, careers_url, active,
           last_polled_at, last_success_at, consecutive_failures, created_at
    FROM companies_parked;

DROP TABLE companies_parked;
