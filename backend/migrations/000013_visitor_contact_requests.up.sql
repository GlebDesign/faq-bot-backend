BEGIN;

CREATE TABLE visitor_contact_requests (
 id uuid PRIMARY KEY,
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 visitor_id text NOT NULL,
 conversation_id uuid NOT NULL,
 message_id uuid NOT NULL UNIQUE,
 contact text CHECK (char_length(contact) BETWEEN 1 AND 254),
 consent_version text NOT NULL CHECK (char_length(consent_version) BETWEEN 1 AND 80),
 status text NOT NULL DEFAULT 'new' CHECK (status IN ('new','in_progress','closed')),
 created_at timestamptz NOT NULL,
 contact_expires_at timestamptz NOT NULL CHECK (contact_expires_at = created_at + interval '720 hours'),
 UNIQUE (account_id, id),
 UNIQUE (account_id, agent_id, visitor_id, id),
 FOREIGN KEY (account_id, agent_id, conversation_id, visitor_id)
  REFERENCES conversations(account_id, agent_id, id, visitor_id),
 FOREIGN KEY (account_id, agent_id, conversation_id, message_id)
  REFERENCES messages(account_id, agent_id, conversation_id, id)
);

CREATE INDEX visitor_contact_requests_account_page_idx
 ON visitor_contact_requests (account_id, created_at DESC, id DESC);
CREATE INDEX visitor_contact_requests_session_window_idx
 ON visitor_contact_requests (account_id, agent_id, visitor_id, created_at DESC);
CREATE INDEX visitor_contact_requests_expiry_idx
 ON visitor_contact_requests (contact_expires_at, id) WHERE contact IS NOT NULL;

CREATE TABLE visitor_contact_create_replays (
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 visitor_id text NOT NULL,
 key_hash bytea NOT NULL CHECK (octet_length(key_hash) = 32),
 payload_mac bytea NOT NULL CHECK (octet_length(payload_mac) = 32),
 request_id uuid NOT NULL UNIQUE,
 PRIMARY KEY (account_id, agent_id, visitor_id, key_hash),
 FOREIGN KEY (account_id, agent_id, visitor_id, request_id)
  REFERENCES visitor_contact_requests(account_id, agent_id, visitor_id, id)
);

CREATE TABLE visitor_contact_status_replays (
 account_id uuid NOT NULL,
 actor_id uuid NOT NULL REFERENCES users(id),
 request_id uuid NOT NULL,
 key_hash bytea NOT NULL CHECK (octet_length(key_hash) = 32),
 status text NOT NULL CHECK (status IN ('in_progress','closed')),
 PRIMARY KEY (account_id, actor_id, request_id, key_hash),
 UNIQUE (request_id, status),
 FOREIGN KEY (account_id, request_id)
  REFERENCES visitor_contact_requests(account_id, id)
);

CREATE FUNCTION purge_expired_visitor_contacts() RETURNS bigint
 LANGUAGE sql SECURITY DEFINER
 BEGIN ATOMIC
  WITH expired AS (
   UPDATE visitor_contact_requests SET contact = NULL
   WHERE contact IS NOT NULL AND contact_expires_at <= statement_timestamp()
   RETURNING 1
  )
  SELECT count(*) FROM expired;
 END;
ALTER FUNCTION purge_expired_visitor_contacts() SET search_path TO pg_catalog,pg_temp;

REVOKE ALL ON visitor_contact_requests, visitor_contact_create_replays, visitor_contact_status_replays FROM PUBLIC;
REVOKE ALL ON FUNCTION purge_expired_visitor_contacts() FROM PUBLIC;

COMMIT;
