BEGIN;

LOCK TABLE platform_package_managers, package_request_decisions IN ACCESS EXCLUSIVE MODE;
DO $migration$
BEGIN
 IF EXISTS (SELECT 1 FROM package_request_decisions) THEN
  RAISE EXCEPTION 'Cannot roll back migration 10 after package decisions have been recorded';
 END IF;
 IF EXISTS (SELECT 1 FROM platform_package_managers) THEN
  RAISE EXCEPTION 'Cannot roll back migration 10 while platform package permissions are granted';
 END IF;
END;
$migration$;

DROP FUNCTION decide_package_request(uuid,uuid,uuid,bytea,text,text,text,text,text,uuid);
ALTER TABLE quota_allocations DROP CONSTRAINT quota_allocations_package_decision;
DROP TABLE package_request_decisions;
ALTER TABLE quota_allocations DROP CONSTRAINT quota_allocations_package_request_kind,
 DROP CONSTRAINT quota_allocations_package_request_snapshot, DROP CONSTRAINT quota_allocations_package_request_key,
 DROP COLUMN package_request_id;
ALTER TABLE package_requests DROP CONSTRAINT package_requests_snapshot_key,
 DROP CONSTRAINT package_requests_result_key, DROP CONSTRAINT package_requests_reason_key;
DROP TABLE platform_package_managers;

COMMIT;
