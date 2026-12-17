BEGIN;

LOCK TABLE document_originals IN ACCESS EXCLUSIVE MODE;

DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM document_originals) THEN
  RAISE EXCEPTION 'document originals must be migrated before downgrade';
 END IF;
END $$;

DROP INDEX document_versions_storage_key_idx;
DROP TABLE document_originals;

COMMIT;
