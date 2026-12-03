BEGIN;

LOCK TABLE platform_support_operators, support_tickets, support_ticket_history IN ACCESS EXCLUSIVE MODE;

DO $migration$
BEGIN
 IF EXISTS (SELECT 1 FROM support_tickets) OR EXISTS (SELECT 1 FROM platform_support_operators) THEN
  RAISE EXCEPTION 'support tickets or operator grants exist';
 END IF;
END;
$migration$;

DROP FUNCTION change_support_ticket_status(uuid,uuid,bytea,uuid,uuid,text);
DROP FUNCTION create_support_ticket(uuid,uuid,bytea,uuid,uuid,text,text,text);
DROP TABLE support_ticket_history;
DROP TABLE support_tickets;
DROP TABLE platform_support_operators;

COMMIT;
