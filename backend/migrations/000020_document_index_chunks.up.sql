BEGIN;

CREATE TABLE document_index_chunks (
 job_id uuid PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
 chunks jsonb NOT NULL CHECK (jsonb_typeof(chunks) = 'object')
);

REVOKE ALL ON document_index_chunks FROM PUBLIC;

COMMIT;
