BEGIN;

CREATE TABLE platform_package_managers (
 user_id uuid PRIMARY KEY REFERENCES users(id),
 granted_at timestamptz NOT NULL DEFAULT statement_timestamp()
);

ALTER TABLE package_requests ADD CONSTRAINT package_requests_snapshot_key
 UNIQUE (id, account_id, package_id, request_count);
ALTER TABLE package_requests ADD CONSTRAINT package_requests_result_key
 UNIQUE (id, status);
ALTER TABLE package_requests ADD CONSTRAINT package_requests_reason_key
 UNIQUE (id, reason);

ALTER TABLE quota_allocations ADD COLUMN package_request_id uuid UNIQUE;
ALTER TABLE quota_allocations ADD CONSTRAINT quota_allocations_package_request_kind
 CHECK (package_request_id IS NULL OR kind = 'purchased');
ALTER TABLE quota_allocations ADD CONSTRAINT quota_allocations_package_request_snapshot
 FOREIGN KEY (package_request_id, account_id, package_id, request_count)
 REFERENCES package_requests(id, account_id, package_id, request_count);
ALTER TABLE quota_allocations ADD CONSTRAINT quota_allocations_package_request_key UNIQUE (package_request_id, id);

CREATE TABLE package_request_decisions (
 request_id uuid PRIMARY KEY,
 actor_id uuid NOT NULL REFERENCES users(id),
 actor_account_id uuid NOT NULL REFERENCES accounts(id),
 key_hash bytea NOT NULL CHECK (octet_length(key_hash) = 32),
 decided_at timestamptz NOT NULL,
 status text NOT NULL CHECK (status IN ('approved','rejected')),
 reason text,
 basis_kind text,
 basis_reference text,
 service_code text,
 allocation_id uuid,
 UNIQUE (actor_id, key_hash),
 UNIQUE (request_id, allocation_id),
 FOREIGN KEY (request_id, status) REFERENCES package_requests(id, status),
 FOREIGN KEY (request_id, reason) REFERENCES package_requests(id, reason),
 FOREIGN KEY (request_id, allocation_id) REFERENCES quota_allocations(package_request_id, id),
 CHECK ((
  (status = 'rejected' AND reason IN ('order_unconfirmed','invalid_request','duplicate_request')
   AND basis_kind IS NULL AND basis_reference IS NULL AND service_code IS NULL AND allocation_id IS NULL)
  OR
  (status = 'approved' AND reason IS NULL AND allocation_id IS NOT NULL AND (
   (basis_kind = 'external_order' AND basis_reference ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$' AND service_code IS NULL)
   OR
   (basis_kind = 'manual_grant' AND basis_reference ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
    AND service_code IN ('demo','support','correction'))
  ))
 ) IS TRUE)
);

ALTER TABLE quota_allocations ADD CONSTRAINT quota_allocations_package_decision
 FOREIGN KEY (package_request_id, id) REFERENCES package_request_decisions(request_id, allocation_id)
 DEFERRABLE INITIALLY DEFERRED;

CREATE FUNCTION decide_package_request(
 target_request uuid, actor uuid, source_account uuid, decision_key bytea, decision_status text, decision_reason text,
 decision_basis_kind text, decision_basis_reference text, decision_service_code text, new_allocation uuid
) RETURNS TABLE (result text, target_account uuid, decision_time timestamptz)
 LANGUAGE plpgsql SECURITY DEFINER AS $function$
DECLARE
 prior package_request_decisions%ROWTYPE;
 request_row package_requests%ROWTYPE;
 recorded_at timestamptz;
BEGIN
 PERFORM 1 FROM platform_package_managers AS m WHERE m.user_id = actor FOR SHARE;
 IF NOT FOUND THEN
  RETURN QUERY SELECT 'forbidden'::text, NULL::uuid, NULL::timestamptz;
  RETURN;
 END IF;

 IF decision_status IS NULL OR decision_key IS NULL THEN
  RETURN QUERY SELECT 'invalid'::text, NULL::uuid, NULL::timestamptz;
  RETURN;
 END IF;
 IF target_request IS NULL THEN
  RETURN QUERY SELECT 'not_found'::text, NULL::uuid, NULL::timestamptz;
  RETURN;
 END IF;

 PERFORM pg_advisory_xact_lock(hashtextextended('package-decision:' || actor::text || ':' || encode(decision_key, 'hex'), 0));
 SELECT d.* INTO prior FROM package_request_decisions AS d WHERE d.actor_id = actor AND d.key_hash = decision_key;
 IF FOUND THEN
  IF prior.request_id IS DISTINCT FROM target_request OR prior.status IS DISTINCT FROM decision_status
   OR prior.reason IS DISTINCT FROM decision_reason OR prior.basis_kind IS DISTINCT FROM decision_basis_kind
   OR prior.basis_reference IS DISTINCT FROM decision_basis_reference OR prior.service_code IS DISTINCT FROM decision_service_code THEN
   RETURN QUERY SELECT 'key_conflict'::text, NULL::uuid, NULL::timestamptz;
   RETURN;
  END IF;
  RETURN QUERY SELECT 'replayed'::text, r.account_id, prior.decided_at FROM package_requests AS r WHERE r.id = target_request;
  RETURN;
 END IF;

 SELECT r.* INTO request_row FROM package_requests AS r WHERE r.id = target_request FOR UPDATE;
 IF NOT FOUND THEN
  RETURN QUERY SELECT 'not_found'::text, NULL::uuid, NULL::timestamptz;
  RETURN;
 END IF;
 IF request_row.status <> 'pending' THEN
  RETURN QUERY SELECT 'state_conflict'::text, NULL::uuid, NULL::timestamptz;
  RETURN;
 END IF;

 IF decision_status = 'approved' THEN
  PERFORM pg_advisory_xact_lock(hashtextextended('quota:' || request_row.account_id::text, 0));
 END IF;
 recorded_at := clock_timestamp();
 UPDATE package_requests AS r SET status = decision_status, reason = decision_reason WHERE r.id = target_request;
 IF decision_status = 'approved' THEN
  INSERT INTO quota_allocations (id, account_id, kind, package_id, request_count, granted_at, package_request_id)
  VALUES (new_allocation, request_row.account_id, 'purchased', request_row.package_id, request_row.request_count, recorded_at, target_request);
 ELSE
  new_allocation := NULL;
 END IF;
 INSERT INTO package_request_decisions
 (request_id, actor_id, actor_account_id, key_hash, decided_at, status, reason, basis_kind, basis_reference, service_code, allocation_id)
 VALUES
 (target_request, actor, source_account, decision_key, recorded_at, decision_status, decision_reason,
  decision_basis_kind, decision_basis_reference, decision_service_code, new_allocation);

 RETURN QUERY SELECT 'applied'::text, request_row.account_id, recorded_at;
END;
$function$;

DO $migration$
BEGIN
 EXECUTE format(
  'ALTER FUNCTION decide_package_request(uuid,uuid,uuid,bytea,text,text,text,text,text,uuid) SET search_path TO pg_catalog,%I,pg_temp',
  current_schema()
 );
END;
$migration$;
REVOKE ALL ON FUNCTION decide_package_request(uuid,uuid,uuid,bytea,text,text,text,text,text,uuid) FROM PUBLIC;

COMMIT;
