package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/service"
)

const workerDocumentJob = `
 FROM jobs j
 JOIN agents a ON (a.account_id,a.id)=(j.account_id,j.agent_id)
 JOIN document_versions v ON (v.account_id,v.agent_id,v.document_id,v.version)=(j.account_id,j.agent_id,j.document_id,j.document_version)
 JOIN documents d ON (d.account_id,d.agent_id,d.id)=(v.account_id,v.agent_id,v.document_id)
 JOIN document_originals o ON o.storage_key=v.storage_key
 WHERE j.id=$1 AND j.account_id=$2 AND j.agent_id=$3 AND j.document_id=$4 AND j.operation_id=$5
 AND j.event_type=$6 AND j.request_id=$7 AND j.trace_id=$8 AND j.document_version=$9
 AND j.knowledge_revision=$10 AND j.attempt=$11 AND j.schema_version=1
 AND j.event_type IN ('document.index','document.reindex')
 AND j.status IN ('pending','queued','processing') AND v.status IN ('pending','processing')
 AND v.current_job_id=j.id AND a.deleted_at IS NULL AND d.tombstoned_at IS NULL
 AND (d.current_version IS NULL OR v.version>=d.current_version)
 AND NOT EXISTS (SELECT 1 FROM document_versions newer
  WHERE (newer.account_id,newer.agent_id,newer.document_id)=(v.account_id,v.agent_id,v.document_id)
  AND newer.version>v.version)`

func workerJobArgs(j service.WorkerJob) []any {
	return []any{j.ID, j.AccountID, j.AgentID, j.DocumentID, j.OperationID,
		j.EventType, j.RequestID, j.TraceID, j.Version, j.Revision, j.Attempt}
}

func (r *DocumentUploads) WorkerOriginal(ctx context.Context, job service.WorkerJob) (service.WorkerOriginal, error) {
	var out service.WorkerOriginal
	err := r.pool.QueryRowContext(ctx, `SELECT d.name,o.media_type,o.content`+workerDocumentJob,
		workerJobArgs(job)...).Scan(&out.Name, &out.Media, &out.Content)
	if errors.Is(err, sql.ErrNoRows) {
		return out, service.ErrWorkerJobNotFound
	}
	return out, db.WrapError("read authorized document original", err)
}

func (r *DocumentUploads) RegisterIndexChunks(ctx context.Context, job service.WorkerJob, chunks map[string]service.IndexChunk) error {
	data, err := json.Marshal(chunks)
	if err != nil {
		return err
	}
	return db.WithTx(ctx, r.pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := r.LockAgent(ctx, tx, job.AccountID, job.AgentID); err != nil {
			if errors.Is(err, service.ErrAgentNotFound) {
				return service.ErrWorkerJobNotFound
			}
			return err
		}
		var id string
		err := tx.QueryRowContext(ctx, `SELECT j.id`+workerDocumentJob+` FOR UPDATE OF j,v,d`,
			workerJobArgs(job)...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrWorkerJobNotFound
		}
		if err != nil {
			return db.WrapError("lock document index job", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO document_index_chunks(job_id,chunks)
 VALUES($1,$2::jsonb) ON CONFLICT(job_id) DO NOTHING`, id, string(data)); err != nil {
			return db.WrapError("store document index chunks", err)
		}
		var same bool
		err = tx.QueryRowContext(ctx, `SELECT chunks=$2::jsonb FROM document_index_chunks WHERE job_id=$1`,
			id, string(data)).Scan(&same)
		if err != nil {
			return db.WrapError("compare document index chunks", err)
		}
		if !same {
			return service.ErrWorkerChunkConflict
		}
		return nil
	})
}
