-- golden-job.sql: one job as a new row of the golden set (docs/golden-set.md).
-- Reads the DB only. Prints the row for profile/golden/golden.yaml, without
-- its labels, and writes the job text to profile/golden/jobs/<id>.txt. Run
-- it in the repo root, with the job's id instead of 123:
--
--   sqlite3 -cmd ".parameter set :id 123" copy.db < docs/queries/golden-job.sql

.mode list
.headers off

SELECT '  - id: ' || j.id
    || char(10) || '    company: ' || json_quote(c.name)
    || char(10) || '    title: ' || json_quote(j.title)
    || char(10) || '    location: ' || json_quote(COALESCE(j.location, ''))
    || char(10) || '    type: ' || json_quote(COALESCE(j.employment_type, ''))
    || char(10) || '    departments: ' || COALESCE(j.departments, '[]')
    || iif(j.is_listed, '', char(10) || '    hidden: true')
    || char(10) || '    url: ' || json_quote(j.url)
FROM jobs j
JOIN companies c ON c.id = j.company_id
WHERE j.id = :id;

SELECT 'job text: ' || writefile('profile/golden/jobs/' || id || '.txt', COALESCE(description, '')) || ' bytes'
FROM jobs
WHERE id = :id;
