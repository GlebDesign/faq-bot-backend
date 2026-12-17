BEGIN;
ALTER TABLE job_outbox ADD COLUMN claim_generation bigint NOT NULL DEFAULT 0 CHECK (claim_generation >= 0);
COMMIT;
