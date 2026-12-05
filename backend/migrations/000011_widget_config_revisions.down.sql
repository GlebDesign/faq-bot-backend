BEGIN;
DELETE FROM agent_operations WHERE operation = 'widget_settings';
DROP TRIGGER agents_initialize_widget_config ON agents;
DROP FUNCTION initialize_widget_config();
DROP TABLE widget_configs;
ALTER TABLE agent_operations
 DROP CONSTRAINT agent_operations_widget_operation_check,
 DROP CONSTRAINT agent_operations_widget_resource_check,
 ADD CONSTRAINT agent_operations_operation_check CHECK (operation IN ('create','update','delete')),
 ADD CONSTRAINT agent_operations_resource_check CHECK (
  (operation='create' AND resource='') OR
  (operation IN ('update','delete') AND resource ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')
 );
COMMIT;
