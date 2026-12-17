BEGIN;
ALTER TABLE coverage_runs DROP COLUMN results;
COMMIT;
