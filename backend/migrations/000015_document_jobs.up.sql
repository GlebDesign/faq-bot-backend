BEGIN;

CREATE TABLE documents (
 id uuid PRIMARY KEY,
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 current_version bigint,
 tombstoned_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY (account_id, agent_id) REFERENCES agents(account_id, id),
 UNIQUE (account_id, agent_id, id),
 CHECK (current_version IS NULL OR current_version > 0)
);

CREATE TABLE document_versions (
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 document_id uuid NOT NULL,
 version bigint NOT NULL CHECK (version > 0),
 storage_key text NOT NULL CHECK (storage_key <> ''),
 status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','processing','ready','failed','deleting','deleted')),
 error_code text CHECK (error_code IN ('processing_failed','delete_failed')),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (account_id, agent_id, document_id, version),
 FOREIGN KEY (account_id, agent_id, document_id) REFERENCES documents(account_id, agent_id, id)
);

ALTER TABLE documents ADD CONSTRAINT documents_current_version_fk
 FOREIGN KEY (account_id, agent_id, id, current_version)
 REFERENCES document_versions(account_id, agent_id, document_id, version)
 DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE coverage_runs (
 id uuid PRIMARY KEY,
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 FOREIGN KEY (account_id, agent_id) REFERENCES agents(account_id, id),
 UNIQUE (account_id, agent_id, id)
);

CREATE TABLE jobs (
 id uuid PRIMARY KEY,
 operation_id uuid NOT NULL,
 schema_version integer NOT NULL CHECK (schema_version = 1),
 event_type text NOT NULL CHECK (event_type IN ('document.index','document.delete','document.reindex','coverage.run')),
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 document_id uuid,
 document_version bigint,
 coverage_run_id uuid,
 request_id text NOT NULL CHECK (char_length(request_id) BETWEEN 1 AND 128),
 trace_id text NOT NULL CHECK (char_length(trace_id) BETWEEN 1 AND 128),
 knowledge_revision bigint NOT NULL CHECK (knowledge_revision > 0),
 attempt integer NOT NULL CHECK (attempt BETWEEN 1 AND 100),
 status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','queued','processing','completed','failed','dead_lettered')),
 lease_until timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (operation_id, attempt),
 UNIQUE (id, attempt),
 UNIQUE (account_id, agent_id, document_id, document_version, id, knowledge_revision),
 UNIQUE (account_id, agent_id, coverage_run_id, id, knowledge_revision),
 FOREIGN KEY (account_id, agent_id) REFERENCES agents(account_id, id),
 FOREIGN KEY (account_id, agent_id, document_id, document_version)
 REFERENCES document_versions(account_id, agent_id, document_id, version),
 FOREIGN KEY (account_id, agent_id, coverage_run_id) REFERENCES coverage_runs(account_id, agent_id, id),
 CHECK ((event_type = 'coverage.run' AND coverage_run_id IS NOT NULL AND document_id IS NULL AND document_version IS NULL)
 OR (event_type <> 'coverage.run' AND coverage_run_id IS NULL AND document_id IS NOT NULL AND document_version IS NOT NULL))
);

CREATE FUNCTION guard_job_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'UPDATE' THEN
  IF ROW(NEW.id, NEW.operation_id, NEW.schema_version, NEW.event_type, NEW.account_id,
   NEW.agent_id, NEW.document_id, NEW.document_version, NEW.coverage_run_id,
   NEW.knowledge_revision, NEW.attempt, NEW.request_id, NEW.trace_id)
   IS DISTINCT FROM ROW(OLD.id, OLD.operation_id, OLD.schema_version, OLD.event_type,
   OLD.account_id, OLD.agent_id, OLD.document_id, OLD.document_version, OLD.coverage_run_id,
   OLD.knowledge_revision, OLD.attempt, OLD.request_id, OLD.trace_id) THEN
   RAISE EXCEPTION 'job identity is immutable' USING ERRCODE = '23514';
  END IF;
 ELSE
  PERFORM pg_advisory_xact_lock(hashtextextended(NEW.operation_id::text, 0));
  IF EXISTS (SELECT 1 FROM jobs j WHERE j.operation_id = NEW.operation_id
   AND ROW(j.event_type, j.account_id, j.agent_id, j.document_id, j.document_version,
    j.coverage_run_id, j.knowledge_revision)
   IS DISTINCT FROM ROW(NEW.event_type, NEW.account_id, NEW.agent_id, NEW.document_id,
    NEW.document_version, NEW.coverage_run_id, NEW.knowledge_revision)) THEN
   RAISE EXCEPTION 'operation scope is immutable' USING ERRCODE = '23514';
  END IF;
 END IF;
 RETURN NEW;
END;
$$;
CREATE TRIGGER jobs_identity_guard BEFORE INSERT OR UPDATE ON jobs
 FOR EACH ROW EXECUTE FUNCTION guard_job_identity();

ALTER TABLE document_versions
 ADD COLUMN knowledge_revision bigint CHECK (knowledge_revision > 0),
 ADD COLUMN current_job_id uuid,
 ADD CHECK (current_job_id IS NULL OR knowledge_revision IS NOT NULL),
 ADD FOREIGN KEY (account_id, agent_id, document_id, version, current_job_id, knowledge_revision)
 REFERENCES jobs(account_id, agent_id, document_id, document_version, id, knowledge_revision)
 DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE coverage_runs
 ADD COLUMN knowledge_revision bigint NOT NULL CHECK (knowledge_revision > 0),
 ADD COLUMN status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','running','completed','failed')),
 ADD COLUMN current_job_id uuid,
 ADD FOREIGN KEY (account_id, agent_id, id, current_job_id, knowledge_revision)
 REFERENCES jobs(account_id, agent_id, coverage_run_id, id, knowledge_revision)
 DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE job_outbox (
 job_id uuid NOT NULL REFERENCES jobs(id),
 attempt integer NOT NULL CHECK (attempt BETWEEN 1 AND 100),
 created_at timestamptz NOT NULL DEFAULT now(),
 lease_until timestamptz,
 published_at timestamptz,
 FOREIGN KEY (job_id, attempt) REFERENCES jobs(id, attempt),
 PRIMARY KEY (job_id, attempt)
);

CREATE TABLE job_inbox (
 job_id uuid NOT NULL REFERENCES jobs(id),
 attempt integer NOT NULL CHECK (attempt BETWEEN 1 AND 100),
 payload_hash bytea NOT NULL CHECK (octet_length(payload_hash) = 32),
 received_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY (job_id, attempt) REFERENCES jobs(id, attempt),
 PRIMARY KEY (job_id, attempt)
);

CREATE VIEW job_outbox_messages AS
 SELECT o.job_id, o.attempt, o.lease_until, o.published_at, o.created_at,
 jsonb_strip_nulls(jsonb_build_object(
 'schema_version', j.schema_version, 'event_type', j.event_type,
 'job_id', j.id, 'operation_id', j.operation_id, 'account_id', j.account_id,
 'agent_id', j.agent_id, 'request_id', j.request_id, 'trace_id', j.trace_id,
 'attempt', o.attempt, 'knowledge_revision', j.knowledge_revision,
 'document_id', j.document_id, 'document_version', j.document_version,
 'coverage_run_id', j.coverage_run_id)) AS message
 FROM job_outbox o JOIN jobs j ON j.id = o.job_id;

CREATE INDEX jobs_lease_idx ON jobs (lease_until, created_at) WHERE status IN ('queued','processing');
CREATE INDEX job_outbox_pending_idx ON job_outbox (lease_until, created_at) WHERE published_at IS NULL;
CREATE INDEX jobs_document_idx ON jobs (account_id, agent_id, document_id, document_version);
CREATE VIEW visible_document_versions AS
 SELECT v.* FROM documents d JOIN document_versions v
 ON (v.account_id, v.agent_id, v.document_id, v.version) = (d.account_id, d.agent_id, d.id, d.current_version)
 WHERE d.tombstoned_at IS NULL AND v.status = 'ready';

COMMIT;
