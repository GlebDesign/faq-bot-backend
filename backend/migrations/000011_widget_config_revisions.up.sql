BEGIN;

DO $migration$
DECLARE constraint_name text;
BEGIN
 FOR constraint_name IN
  SELECT conname FROM pg_constraint
  WHERE conrelid = 'agent_operations'::regclass AND contype = 'c'
    AND (pg_get_constraintdef(oid) LIKE '%operation%' OR pg_get_constraintdef(oid) LIKE '%resource%')
 LOOP
  EXECUTE format('ALTER TABLE agent_operations DROP CONSTRAINT %I', constraint_name);
 END LOOP;
END;
$migration$;

ALTER TABLE agent_operations
 ADD CONSTRAINT agent_operations_widget_operation_check CHECK (operation IN ('create','update','delete','widget_settings')),
 ADD CONSTRAINT agent_operations_widget_resource_check CHECK (
  (operation='create' AND resource='') OR
  (operation IN ('update','delete','widget_settings') AND resource ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')
 );

CREATE TABLE widget_configs (
 account_id uuid NOT NULL,
 agent_id uuid NOT NULL,
 draft jsonb NOT NULL CHECK (jsonb_typeof(draft) = 'object'),
 published jsonb NOT NULL CHECK (jsonb_typeof(published) = 'object'),
 PRIMARY KEY (account_id, agent_id),
 FOREIGN KEY (account_id, agent_id) REFERENCES agents(account_id, id)
);

INSERT INTO widget_configs(account_id, agent_id, draft, published)
SELECT account_id, id,
 '{"schema_version":1,"name":"Помощник","avatar_asset_id":null,"greeting":"Чем помочь?","primary_color":"#2563EB","background_color":"#FFFFFF","message_color":"#EFF6FF","text_color":"#111827","font_family":"system","font_size":16,"radius":16,"button_shape":"circle","position":"bottom_right","offset_x":24,"offset_y":24,"icon_id":"chat","placeholder":"Введите вопрос","button_label":"Открыть чат"}'::jsonb,
 CASE WHEN published_config_revision > 0 THEN
  '{"schema_version":1,"name":"Помощник","avatar_asset_id":null,"greeting":"Чем помочь?","primary_color":"#2563EB","background_color":"#FFFFFF","message_color":"#EFF6FF","text_color":"#111827","font_family":"system","font_size":16,"radius":16,"button_shape":"circle","position":"bottom_right","offset_x":24,"offset_y":24,"icon_id":"chat","placeholder":"Введите вопрос","button_label":"Открыть чат"}'::jsonb
 ELSE '{}'::jsonb END FROM agents;

CREATE FUNCTION initialize_widget_config() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $function$
BEGIN
 EXECUTE format('INSERT INTO %I.widget_configs(account_id, agent_id, draft, published) VALUES ($1,$2,$3,$4)', TG_TABLE_SCHEMA)
 USING NEW.account_id, NEW.id,
  '{"schema_version":1,"name":"Помощник","avatar_asset_id":null,"greeting":"Чем помочь?","primary_color":"#2563EB","background_color":"#FFFFFF","message_color":"#EFF6FF","text_color":"#111827","font_family":"system","font_size":16,"radius":16,"button_shape":"circle","position":"bottom_right","offset_x":24,"offset_y":24,"icon_id":"chat","placeholder":"Введите вопрос","button_label":"Открыть чат"}'::jsonb,
  '{}'::jsonb;
 RETURN NEW;
END;
$function$;
CREATE TRIGGER agents_initialize_widget_config AFTER INSERT ON agents FOR EACH ROW EXECUTE FUNCTION initialize_widget_config();
REVOKE ALL ON FUNCTION initialize_widget_config() FROM PUBLIC;

COMMIT;
