-- 001_init.sql: first version of the schema.
-- Times are stored as UTC text in RFC 3339 format, e.g. '2026-11-21T13:00:00Z'.

CREATE TABLE companies (
    id                   INTEGER PRIMARY KEY,
    name                 TEXT NOT NULL,
    ats                  TEXT NOT NULL CHECK (ats IN ('greenhouse', 'lever', 'ashby', 'custom')),
    ats_slug             TEXT NOT NULL,          -- the company's id in that ATS, e.g. 'nebius'
    careers_url          TEXT,
    active               INTEGER NOT NULL DEFAULT 1,
    last_polled_at       TEXT,
    last_success_at      TEXT,
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    created_at           TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (ats, ats_slug)
);

CREATE TABLE jobs (
    id            INTEGER PRIMARY KEY,
    company_id    INTEGER NOT NULL REFERENCES companies(id),
    source_job_id TEXT NOT NULL,                 -- the job's id inside the ATS
    title         TEXT NOT NULL,
    location      TEXT,
    url           TEXT NOT NULL,
    description   TEXT,                          -- full JD text
    content_hash  TEXT NOT NULL,                 -- fingerprint of title+location+description
    first_seen_at TEXT NOT NULL,
    last_seen_at  TEXT NOT NULL,
    delisted_at   TEXT,                          -- NULL while the job is still listed
    UNIQUE (company_id, source_job_id)
);

CREATE TABLE scores (
    id              INTEGER PRIMARY KEY,
    job_id          INTEGER NOT NULL REFERENCES jobs(id),
    overall         REAL NOT NULL,
    categories      TEXT NOT NULL,               -- JSON: {"tech_fit": 8, "seniority_fit": 6, ...}
    reasoning       TEXT NOT NULL,
    salary_estimate TEXT,
    model           TEXT NOT NULL,
    prompt_version  TEXT NOT NULL,
    created_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE TABLE applications (
    job_id           INTEGER PRIMARY KEY REFERENCES jobs(id),
    state            TEXT NOT NULL CHECK (state IN
                       ('new', 'scored', 'notified', 'approved', 'applying', 'submitted', 'failed', 'skipped')),
    state_changed_at TEXT NOT NULL,
    error            TEXT
);

CREATE TABLE feedback (
    id         INTEGER PRIMARY KEY,
    job_id     INTEGER NOT NULL REFERENCES jobs(id),
    verdict    TEXT NOT NULL CHECK (verdict IN ('like', 'dislike')),
    reason     TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE TABLE company_info (
    company_id INTEGER PRIMARY KEY REFERENCES companies(id),
    summary    TEXT,
    size       TEXT,
    stage      TEXT,
    fetched_at TEXT NOT NULL                     -- refresh when older than ~30 days
);

CREATE INDEX idx_jobs_listed ON jobs(company_id) WHERE delisted_at IS NULL;
