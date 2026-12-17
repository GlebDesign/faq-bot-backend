BEGIN;
ALTER TABLE coverage_runs ADD COLUMN results jsonb
 CHECK (results IS NULL OR jsonb_typeof(results) = 'array');
COMMIT;
