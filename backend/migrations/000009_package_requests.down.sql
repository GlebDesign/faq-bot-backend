BEGIN;
DROP FUNCTION lock_package_request_member(uuid,uuid);
DROP FUNCTION cancel_package_request(uuid,uuid);
DROP TABLE package_requests;
DROP INDEX quota_usage_events_account_idx;
ALTER TABLE quota_packages DROP COLUMN available_until;
COMMIT;
