BEGIN;

ALTER TABLE accounts ADD COLUMN company_name text
 CHECK (btrim(company_name) <> '' AND char_length(company_name) <= 200);

CREATE TABLE widget_allowed_origins (
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 origin text NOT NULL CHECK (char_length(origin) <= 255 AND origin ~ '^https?://[^/?#[:space:]@]+$'),
 PRIMARY KEY (account_id, agent_id, origin),
 FOREIGN KEY (account_id, agent_id) REFERENCES agents(account_id, id)
);
CREATE INDEX widget_allowed_origins_origin_idx ON widget_allowed_origins (origin);

CREATE TABLE widget_sessions (
 token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 conversation_id uuid NOT NULL UNIQUE,
 visitor_id text NOT NULL,
 origin text NOT NULL,
 config_revision bigint NOT NULL CHECK (config_revision > 0),
 consent_version text NOT NULL CHECK (char_length(consent_version) BETWEEN 1 AND 80),
 created_at timestamptz NOT NULL,
 expires_at timestamptz NOT NULL CHECK (expires_at = created_at + interval '30 minutes'),
 CONSTRAINT widget_sessions_allowed_origin_fk FOREIGN KEY (account_id, agent_id, origin) REFERENCES widget_allowed_origins(account_id, agent_id, origin) ON DELETE CASCADE,
 FOREIGN KEY (account_id, agent_id, conversation_id, visitor_id) REFERENCES conversations(account_id, agent_id, id, visitor_id) ON DELETE CASCADE
);
CREATE INDEX widget_sessions_expiry_idx ON widget_sessions (expires_at);
CREATE INDEX widget_sessions_origin_idx ON widget_sessions (account_id, agent_id, origin);

CREATE FUNCTION revoke_changed_widget_sessions() RETURNS trigger
 LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
 IF TG_TABLE_NAME = 'accounts' THEN
  EXECUTE format('DELETE FROM %I.widget_sessions WHERE account_id=$1', TG_TABLE_SCHEMA) USING OLD.id;
 ELSE
  EXECUTE format('DELETE FROM %I.widget_sessions WHERE account_id=$1 AND agent_id=$2', TG_TABLE_SCHEMA)
  USING OLD.account_id, OLD.id;
 END IF;
 RETURN NEW;
END;
$$;
REVOKE ALL ON FUNCTION revoke_changed_widget_sessions() FROM PUBLIC;

CREATE TRIGGER agents_revoke_widget_sessions
 AFTER UPDATE OF status, published_config_revision ON agents
 FOR EACH ROW WHEN (OLD.status = 'published' AND
  (NEW.status <> 'published' OR NEW.published_config_revision <> OLD.published_config_revision))
 EXECUTE FUNCTION revoke_changed_widget_sessions();

CREATE TRIGGER accounts_revoke_widget_sessions
 AFTER UPDATE OF company_name ON accounts
 FOR EACH ROW WHEN (NEW.company_name IS DISTINCT FROM OLD.company_name)
 EXECUTE FUNCTION revoke_changed_widget_sessions();

CREATE FUNCTION purge_expired_widget_sessions() RETURNS bigint
 LANGUAGE sql SECURITY DEFINER
 BEGIN ATOMIC
  WITH expired AS (
   DELETE FROM widget_sessions WHERE token_hash IN (
    SELECT token_hash FROM widget_sessions WHERE expires_at <= statement_timestamp()
    ORDER BY expires_at LIMIT 1000 FOR UPDATE SKIP LOCKED
   ) RETURNING 1
  ) SELECT count(*) FROM expired;
 END;
ALTER FUNCTION purge_expired_widget_sessions() SET search_path TO pg_catalog, pg_temp;
REVOKE ALL ON FUNCTION purge_expired_widget_sessions() FROM PUBLIC;

CREATE FUNCTION lock_active_widget_session(session_hash bytea, conversation uuid) RETURNS boolean
 LANGUAGE sql SECURITY DEFINER
 BEGIN ATOMIC
  SELECT COALESCE((
   SELECT expires_at > clock_timestamp()
   FROM widget_sessions
   WHERE token_hash = session_hash AND conversation_id = conversation
   FOR SHARE
  ), false);
 END;
ALTER FUNCTION lock_active_widget_session(bytea,uuid) SET search_path TO pg_catalog, pg_temp;
REVOKE ALL ON FUNCTION lock_active_widget_session(bytea,uuid) FROM PUBLIC;

COMMIT;
