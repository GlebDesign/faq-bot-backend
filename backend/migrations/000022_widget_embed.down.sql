BEGIN;
DROP FUNCTION platform_permissions(uuid);
DROP INDEX support_tickets_queue;
DROP INDEX package_requests_queue;
DROP TABLE widget_embed_tickets;
DELETE FROM widget_sessions WHERE frame_origin IS NOT NULL;
ALTER TABLE widget_sessions DROP COLUMN frame_origin;
COMMIT;
