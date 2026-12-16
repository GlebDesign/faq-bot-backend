BEGIN;
DROP INDEX documents_page_idx;
DROP TABLE document_operations;
ALTER TABLE jobs DROP COLUMN error_code;
UPDATE document_versions SET error_code='processing_failed' WHERE error_code IN ('parse_failed','embedding_failed','unsupported_media_type');
ALTER TABLE document_versions DROP CONSTRAINT document_versions_error_code_check;
ALTER TABLE document_versions ADD CONSTRAINT document_versions_error_code_check CHECK (error_code IN ('processing_failed','delete_failed'));
ALTER TABLE documents DROP COLUMN name;
COMMIT;
