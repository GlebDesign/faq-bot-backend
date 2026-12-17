BEGIN;

CREATE TABLE document_originals (
 storage_key text PRIMARY KEY CHECK (storage_key <> ''),
 receipt uuid NOT NULL UNIQUE,
 media_type text NOT NULL CHECK (media_type IN (
  'application/pdf', 'text/plain', 'application/vnd.openxmlformats-officedocument.wordprocessingml.document'
 )),
 content bytea NOT NULL CHECK (octet_length(content) BETWEEN 1 AND 10485760),
 created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX document_versions_storage_key_idx ON document_versions(storage_key);

REVOKE ALL ON document_originals FROM PUBLIC;

COMMIT;
