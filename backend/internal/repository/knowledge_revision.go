package repository

import (
	"context"
	"database/sql"
	"errors"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/messaging"
)

var ErrIndexChunksMissing = errors.New("document index chunks are not registered")

func checkIndexedChunks(ctx context.Context, tx *sql.Tx, msg messaging.Message) error {
	var backedByPostgres bool
	var count int64
	err := tx.QueryRowContext(ctx, `
 SELECT o.storage_key IS NOT NULL, (SELECT count(*) FROM jsonb_object_keys(i.chunks))
 FROM document_versions v
 LEFT JOIN document_originals o ON o.storage_key=v.storage_key
 LEFT JOIN document_index_chunks i ON i.job_id=v.current_job_id
 WHERE v.current_job_id=$1`, msg.JobID).Scan(&backedByPostgres, &count)
	if err != nil {
		return db.WrapError("check indexed document chunks", err)
	}
	if backedByPostgres && count == 0 {
		return ErrIndexChunksMissing
	}
	if count > 0 && (msg.ChunksIndexed == nil || *msg.ChunksIndexed != count) {
		return ErrConflict
	}
	return nil
}

func activateIndexedRevision(ctx context.Context, tx *sql.Tx, account, agent string) error {
	_, err := tx.ExecContext(ctx, `
 WITH revisions AS (
   SELECT v.knowledge_revision AS revision,
          (v.status='ready' AND j.status='completed' AND i.job_id IS NOT NULL) IS TRUE AS ready,
          NOT EXISTS (
            SELECT 1 FROM document_versions newer
            WHERE (newer.account_id,newer.agent_id,newer.document_id)=(v.account_id,v.agent_id,v.document_id)
              AND newer.version>v.version
          ) AS latest
   FROM agents a
   JOIN document_versions v ON (v.account_id,v.agent_id)=(a.account_id,a.id)
   JOIN documents d ON (d.account_id,d.agent_id,d.id)=(v.account_id,v.agent_id,v.document_id)
   LEFT JOIN jobs j ON j.id=v.current_job_id AND j.event_type IN ('document.index','document.reindex')
   LEFT JOIN document_index_chunks i ON i.job_id=j.id
   LEFT JOIN document_originals o ON o.storage_key=v.storage_key
   WHERE a.account_id=$1 AND a.id=$2 AND d.tombstoned_at IS NULL
     AND v.knowledge_revision>a.active_knowledge_revision AND v.knowledge_revision<=a.knowledge_revision
     AND (i.job_id IS NOT NULL OR (o.storage_key IS NOT NULL AND v.status<>'ready'))
 ), barrier AS (
   SELECT min(revision) AS revision FROM revisions WHERE latest AND NOT ready
 ), candidate AS (
   SELECT max(r.revision) AS revision FROM revisions r CROSS JOIN barrier b
   WHERE r.ready AND (b.revision IS NULL OR r.revision<b.revision)
 )
 UPDATE agents a SET active_knowledge_revision=c.revision FROM candidate c
 WHERE a.account_id=$1 AND a.id=$2 AND a.active_knowledge_revision<c.revision`, account, agent)
	return db.WrapError("activate indexed knowledge revision", err)
}
