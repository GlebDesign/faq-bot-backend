BEGIN;
ALTER TABLE documents ADD COLUMN name text NOT NULL DEFAULT 'Документ'
 CHECK (char_length(name) BETWEEN 1 AND 200);
ALTER TABLE document_versions DROP CONSTRAINT document_versions_error_code_check;
ALTER TABLE document_versions ADD CONSTRAINT document_versions_error_code_check
 CHECK (error_code IN ('processing_failed','delete_failed','parse_failed','embedding_failed','unsupported_media_type'));
ALTER TABLE jobs ADD COLUMN error_code text CHECK (error_code IN ('processing_failed','delivery_failed','delete_failed'));
CREATE TABLE document_operations (
 id uuid PRIMARY KEY,
 account_id uuid NOT NULL REFERENCES accounts(id),
 actor_id uuid NOT NULL REFERENCES users(id),
 agent_id uuid NOT NULL,
 operation text NOT NULL CHECK (operation IN ('create','upload','reindex')),
 resource text NOT NULL,
 key_hash bytea NOT NULL CHECK (octet_length(key_hash)=32),
 payload_hash bytea NOT NULL CHECK (octet_length(payload_hash)=32),
 result jsonb CHECK (result IS NULL OR jsonb_typeof(result)='object'),
 FOREIGN KEY (account_id,agent_id) REFERENCES agents(account_id,id),
 UNIQUE (account_id,actor_id,agent_id,operation,resource,key_hash)
);
CREATE INDEX documents_page_idx ON documents(account_id,agent_id,created_at DESC,id DESC);
COMMIT;
