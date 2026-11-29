-- prefilter-words.sql: real values to build the pre-filter word lists from
-- (issue #5). Listed jobs only, most common first. Read-only.
--
--   sqlite3 -readonly data/gogetjob.db < docs/queries/prefilter-words.sql

.mode list
.separator ' | '

.print '== employment_type (NULL = unknown) =='
SELECT count(*), coalesce(employment_type, 'NULL')
FROM jobs WHERE delisted_at IS NULL
GROUP BY employment_type ORDER BY count(*) DESC;

.print ''
.print '== location (NULL or empty = missing) =='
SELECT count(*), coalesce(nullif(location, ''), '(missing)')
FROM jobs WHERE delisted_at IS NULL
GROUP BY location ORDER BY count(*) DESC;

.print ''
.print '== offices (JSON array) =='
SELECT count(*), offices
FROM jobs WHERE delisted_at IS NULL AND offices IS NOT NULL AND offices <> '[]'
GROUP BY offices ORDER BY count(*) DESC;

.print ''
.print '== title =='
SELECT count(*), trim(title)
FROM jobs WHERE delisted_at IS NULL
GROUP BY trim(title) ORDER BY count(*) DESC, trim(title);
