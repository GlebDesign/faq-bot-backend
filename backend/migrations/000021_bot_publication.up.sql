BEGIN;

ALTER TABLE agent_operations
 DROP CONSTRAINT agent_operations_widget_operation_check,
 DROP CONSTRAINT agent_operations_widget_resource_check,
 ADD CONSTRAINT agent_operations_widget_operation_check CHECK (operation IN ('create','update','delete','widget_settings','publish')),
 ADD CONSTRAINT agent_operations_widget_resource_check CHECK (
  (operation='create' AND resource='') OR
  (operation IN ('update','delete','widget_settings','publish') AND resource ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')
 );

DROP TRIGGER agents_revoke_widget_sessions ON agents;
CREATE TRIGGER agents_revoke_widget_sessions
 AFTER UPDATE OF status, published_config_revision, public_sources_enabled ON agents
 FOR EACH ROW WHEN (OLD.status = 'published' AND
  (NEW.status <> 'published' OR NEW.published_config_revision <> OLD.published_config_revision OR
   NEW.public_sources_enabled <> OLD.public_sources_enabled))
 EXECUTE FUNCTION revoke_changed_widget_sessions();

COMMIT;
