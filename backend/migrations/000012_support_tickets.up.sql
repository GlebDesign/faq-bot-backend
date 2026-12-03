BEGIN;

CREATE TABLE platform_support_operators (
 user_id uuid PRIMARY KEY REFERENCES users(id),
 granted_at timestamptz NOT NULL DEFAULT statement_timestamp()
);

CREATE TABLE support_tickets (
 id uuid PRIMARY KEY,
 account_id uuid NOT NULL REFERENCES accounts(id),
 category text NOT NULL CHECK (category IN ('technical','integration','partner','client_hosted','other')),
 agent_id uuid,
 description text NOT NULL CHECK (char_length(description) BETWEEN 1 AND 5000),
 created_at timestamptz NOT NULL,
 FOREIGN KEY (account_id, agent_id) REFERENCES agents(account_id, id)
);

CREATE INDEX support_tickets_account_page_idx ON support_tickets (account_id, created_at DESC, id DESC);

CREATE TABLE support_ticket_history (
 ticket_id uuid NOT NULL REFERENCES support_tickets(id),
 position bigint NOT NULL CHECK (position > 0),
 operation_id uuid NOT NULL UNIQUE,
 actor_id uuid NOT NULL REFERENCES users(id),
 actor_account_id uuid NOT NULL REFERENCES accounts(id),
 key_hash bytea NOT NULL CHECK (octet_length(key_hash) = 32),
 status text NOT NULL CHECK (status IN ('open','in_progress','resolved','closed')),
 changed_at timestamptz NOT NULL,
 PRIMARY KEY (ticket_id, position),
 CHECK ((position = 1) = (status = 'open'))
);

CREATE UNIQUE INDEX support_ticket_create_replay_idx
 ON support_ticket_history (actor_account_id, actor_id, key_hash) WHERE position = 1;
CREATE UNIQUE INDEX support_ticket_patch_replay_idx
 ON support_ticket_history (actor_account_id, actor_id, ticket_id, key_hash) WHERE position > 1;

CREATE FUNCTION create_support_ticket(
 source_account uuid, actor uuid, mutation_key bytea, new_ticket uuid, operation uuid,
 ticket_category text, target_agent text, ticket_description text
) RETURNS TABLE (result text, result_ticket uuid, result_account uuid, result_position bigint, prior_status text)
 LANGUAGE plpgsql SECURITY DEFINER AS $function$
DECLARE
 prior support_tickets%ROWTYPE;
 linked_agent uuid;
 changed timestamptz;
BEGIN
 PERFORM 1 FROM account_members AS m WHERE m.account_id = source_account AND m.user_id = actor FOR SHARE;
 IF NOT FOUND THEN
  RETURN QUERY SELECT 'forbidden'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
  RETURN;
 END IF;

 PERFORM pg_advisory_xact_lock(hashtextextended(
  'support-create:' || source_account::text || ':' || actor::text || ':' || encode(mutation_key, 'hex'), 0));
 SELECT t.* INTO prior FROM support_ticket_history AS h JOIN support_tickets AS t ON t.id = h.ticket_id
 WHERE h.actor_account_id = source_account AND h.actor_id = actor AND h.key_hash = mutation_key AND h.position = 1;
 IF FOUND THEN
  IF prior.category IS DISTINCT FROM ticket_category OR prior.agent_id::text IS DISTINCT FROM target_agent
   OR prior.description IS DISTINCT FROM ticket_description THEN
   RETURN QUERY SELECT 'key_conflict'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
   RETURN;
  END IF;
  RETURN QUERY SELECT 'replayed'::text, prior.id, prior.account_id, 1::bigint, NULL::text;
  RETURN;
 END IF;

 IF target_agent IS NOT NULL THEN
  IF target_agent ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN
   SELECT a.id INTO linked_agent FROM agents AS a
   WHERE a.id = target_agent::uuid AND a.account_id = source_account AND a.deleted_at IS NULL FOR SHARE;
  END IF;
  IF linked_agent IS NULL THEN
   RETURN QUERY SELECT 'not_found'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
   RETURN;
  END IF;
 END IF;

 changed := clock_timestamp();
 INSERT INTO support_tickets (id, account_id, category, agent_id, description, created_at)
 VALUES (new_ticket, source_account, ticket_category, linked_agent, ticket_description, changed);
 INSERT INTO support_ticket_history (ticket_id, position, operation_id, actor_id, actor_account_id, key_hash, status, changed_at)
 VALUES (new_ticket, 1, operation, actor, source_account, mutation_key, 'open', changed);
 RETURN QUERY SELECT 'applied'::text, new_ticket, source_account, 1::bigint, NULL::text;
END;
$function$;

CREATE FUNCTION change_support_ticket_status(
 source_account uuid, actor uuid, mutation_key bytea, target_ticket uuid, operation uuid, target_status text
) RETURNS TABLE (result text, result_ticket uuid, result_account uuid, result_position bigint, prior_status text)
 LANGUAGE plpgsql SECURITY DEFINER AS $function$
DECLARE
 target_account uuid;
 prior support_ticket_history%ROWTYPE;
BEGIN
 PERFORM 1 FROM platform_support_operators AS o WHERE o.user_id = actor FOR SHARE;
 IF NOT FOUND THEN
  RETURN QUERY SELECT 'forbidden'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
  RETURN;
 END IF;

 PERFORM 1 FROM account_members AS m WHERE m.account_id = source_account AND m.user_id = actor FOR SHARE;
 IF NOT FOUND THEN
  RETURN QUERY SELECT 'forbidden'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
  RETURN;
 END IF;

 IF mutation_key IS NULL OR target_status IS NULL OR target_status NOT IN ('open','in_progress','resolved','closed') THEN
  RETURN QUERY SELECT 'invalid'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
  RETURN;
 END IF;
 IF target_ticket IS NULL THEN
  RETURN QUERY SELECT 'not_found'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
  RETURN;
 END IF;

 PERFORM pg_advisory_xact_lock(hashtextextended(
  'support-patch:' || source_account::text || ':' || actor::text || ':' || target_ticket::text || ':' || encode(mutation_key, 'hex'), 0));
 SELECT t.account_id INTO target_account FROM support_tickets AS t WHERE t.id = target_ticket FOR UPDATE;
 IF NOT FOUND THEN
  RETURN QUERY SELECT 'not_found'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
  RETURN;
 END IF;

 SELECT h.* INTO prior FROM support_ticket_history AS h
 WHERE h.ticket_id = target_ticket AND h.actor_account_id = source_account AND h.actor_id = actor
 AND h.key_hash = mutation_key AND h.position > 1;
 IF FOUND THEN
  IF prior.status IS DISTINCT FROM target_status THEN
   RETURN QUERY SELECT 'key_conflict'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
   RETURN;
  END IF;
  RETURN QUERY SELECT 'replayed'::text, target_ticket, target_account, prior.position, NULL::text;
  RETURN;
 END IF;

 SELECT h.* INTO STRICT prior FROM support_ticket_history AS h
 WHERE h.ticket_id = target_ticket ORDER BY h.position DESC LIMIT 1;
 IF NOT ((prior.status = 'open' AND target_status = 'in_progress')
  OR (prior.status = 'in_progress' AND target_status = 'resolved')
  OR (prior.status = 'resolved' AND target_status IN ('closed','in_progress'))) THEN
  RETURN QUERY SELECT 'state_conflict'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::text;
  RETURN;
 END IF;

 INSERT INTO support_ticket_history (ticket_id, position, operation_id, actor_id, actor_account_id, key_hash, status, changed_at)
 VALUES (target_ticket, prior.position + 1, operation, actor, source_account, mutation_key, target_status, clock_timestamp());
 RETURN QUERY SELECT 'applied'::text, target_ticket, target_account, prior.position + 1, prior.status;
END;
$function$;

DO $migration$
BEGIN
 EXECUTE format(
  'ALTER FUNCTION create_support_ticket(uuid,uuid,bytea,uuid,uuid,text,text,text) SET search_path TO pg_catalog,%I,pg_temp',
  current_schema()
 );
 EXECUTE format(
  'ALTER FUNCTION change_support_ticket_status(uuid,uuid,bytea,uuid,uuid,text) SET search_path TO pg_catalog,%I,pg_temp',
  current_schema()
 );
END;
$migration$;

REVOKE ALL ON platform_support_operators, support_tickets, support_ticket_history FROM PUBLIC;
REVOKE ALL ON FUNCTION create_support_ticket(uuid,uuid,bytea,uuid,uuid,text,text,text) FROM PUBLIC;
REVOKE ALL ON FUNCTION change_support_ticket_status(uuid,uuid,bytea,uuid,uuid,text) FROM PUBLIC;

COMMIT;
