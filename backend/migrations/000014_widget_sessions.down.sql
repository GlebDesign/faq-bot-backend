BEGIN;

DROP TRIGGER accounts_revoke_widget_sessions ON accounts;
DROP TRIGGER agents_revoke_widget_sessions ON agents;
DROP FUNCTION revoke_changed_widget_sessions();
DROP FUNCTION lock_active_widget_session(bytea,uuid);
DROP FUNCTION purge_expired_widget_sessions();
DROP TABLE widget_sessions;
DROP TABLE widget_allowed_origins;
ALTER TABLE accounts DROP COLUMN company_name;

COMMIT;
