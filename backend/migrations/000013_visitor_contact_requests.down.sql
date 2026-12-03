BEGIN;
LOCK TABLE visitor_contact_requests IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
 IF EXISTS (SELECT 1 FROM visitor_contact_requests) THEN
  RAISE EXCEPTION 'Cannot remove visitor contact requests while requests exist';
 END IF;
END;
$$;
DROP FUNCTION purge_expired_visitor_contacts();
DROP TABLE visitor_contact_status_replays, visitor_contact_create_replays, visitor_contact_requests;
COMMIT;
