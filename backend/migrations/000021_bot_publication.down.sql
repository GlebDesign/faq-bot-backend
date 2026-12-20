BEGIN;

LOCK TABLE agent_operations IN ACCESS EXCLUSIVE MODE;

DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM agent_operations WHERE operation='publish') THEN
  RAISE EXCEPTION 'publication operations must be migrated before downgrade';
 END IF;
END $$;

DROP TRIGGER agents_revoke_widget_sessions ON agents;
CREATE TRIGGER agents_revoke_widget_sessions
 AFTER UPDATE OF status, published_config_revision ON agents
 FOR EACH ROW WHEN (OLD.status = 'published' AND
  (NEW.status <> 'published' OR NEW.published_config_revision <> OLD.published_config_revision))
 EXECUTE FUNCTION revoke_changed_widget_sessions();

ALTER TABLE agent_operations
 DROP CONSTRAINT agent_operations_widget_operation_check,
 DROP CONSTRAINT agent_operations_widget_resource_check,
 ADD CONSTRAINT agent_operations_widget_operation_check CHECK (operation IN ('create','update','delete','widget_settings')),
 ADD CONSTRAINT agent_operations_widget_resource_check CHECK (
  (operation='create' AND resource='') OR
  (operation IN ('update','delete','widget_settings') AND resource ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')
 );

COMMIT;
