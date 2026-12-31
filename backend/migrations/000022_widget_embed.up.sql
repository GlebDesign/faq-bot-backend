BEGIN;

ALTER TABLE widget_sessions ADD COLUMN frame_origin text;
CREATE TABLE widget_embed_tickets (
 ticket_hash bytea PRIMARY KEY CHECK (octet_length(ticket_hash)=32),
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 origin text NOT NULL,
 expires_at timestamptz NOT NULL DEFAULT (statement_timestamp()+interval '60 seconds'),
 FOREIGN KEY (account_id,agent_id,origin) REFERENCES widget_allowed_origins(account_id,agent_id,origin) ON DELETE CASCADE
);
CREATE INDEX widget_embed_expiry ON widget_embed_tickets(expires_at);
CREATE INDEX widget_embed_origin ON widget_embed_tickets(account_id,agent_id,origin);
CREATE INDEX package_requests_queue ON package_requests(created_at DESC,id DESC);
CREATE INDEX support_tickets_queue ON support_tickets(created_at DESC,id DESC);

CREATE FUNCTION platform_permissions(actor uuid)
RETURNS TABLE (manage_packages boolean, manage_support boolean)
LANGUAGE sql SECURITY DEFINER
BEGIN ATOMIC
 SELECT EXISTS(SELECT 1 FROM platform_package_managers WHERE user_id=actor FOR SHARE),
        EXISTS(SELECT 1 FROM platform_support_operators WHERE user_id=actor FOR SHARE);
END;
ALTER FUNCTION platform_permissions(uuid) SET search_path TO pg_catalog,pg_temp;
REVOKE ALL ON FUNCTION platform_permissions(uuid) FROM PUBLIC;

COMMIT;
