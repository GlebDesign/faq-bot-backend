BEGIN;
ALTER TABLE job_outbox DROP COLUMN claim_generation;
COMMIT;
