BEGIN;

ALTER TABLE quota_packages ADD COLUMN available_until timestamptz;
CREATE INDEX quota_usage_events_account_idx ON quota_usage_events (account_id);

CREATE TABLE package_requests (
 id uuid PRIMARY KEY,
 account_id uuid NOT NULL REFERENCES accounts(id),
 requested_by uuid NOT NULL REFERENCES users(id),
 package_id uuid NOT NULL REFERENCES quota_packages(id),
 request_count integer NOT NULL CHECK (request_count > 0),
 key_hash bytea NOT NULL CHECK (octet_length(key_hash) = 32),
 created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
 status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'cancelled')),
 reason text,
 UNIQUE (account_id, requested_by, key_hash)
);
CREATE INDEX package_requests_account_created_idx ON package_requests (account_id, created_at DESC, id DESC);

CREATE FUNCTION lock_package_request_member(target_account uuid, actor uuid)
 RETURNS boolean LANGUAGE SQL SECURITY DEFINER
 BEGIN ATOMIC
  SELECT EXISTS (
   SELECT 1 FROM account_members
   WHERE account_id = target_account AND user_id = actor AND role IN ('owner','admin')
   FOR SHARE
  );
 END;
ALTER FUNCTION lock_package_request_member(uuid,uuid) SET search_path TO pg_catalog,pg_temp;
REVOKE ALL ON FUNCTION lock_package_request_member(uuid,uuid) FROM PUBLIC;

CREATE FUNCTION cancel_package_request(target_account uuid, request uuid)
 RETURNS timestamptz LANGUAGE SQL SECURITY DEFINER
 BEGIN ATOMIC
  UPDATE package_requests
  SET status = 'cancelled'
  WHERE account_id = target_account AND id = request AND status = 'pending'
  RETURNING statement_timestamp();
 END;
ALTER FUNCTION cancel_package_request(uuid,uuid) SET search_path TO pg_catalog,pg_temp;
REVOKE ALL ON FUNCTION cancel_package_request(uuid,uuid) FROM PUBLIC;

COMMIT;
