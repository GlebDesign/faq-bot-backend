package repository

import (
	"bytes"
	"context"
	"database/sql"
	"errors"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/service"
)

type DocumentUploads struct{ pool *sql.DB }

func NewDocumentUploads(pool *sql.DB) *DocumentUploads {
	return &DocumentUploads{pool: pool}
}

func (r *DocumentUploads) LockAgent(ctx context.Context, tx *sql.Tx, account, agent string) (int64, error) {
	var revision int64
	err := tx.QueryRowContext(ctx, `SELECT knowledge_revision FROM agents WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL FOR UPDATE`, account, agent).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, service.ErrAgentNotFound
	}
	return revision, db.WrapError("lock document agent", err)
}

func (r *DocumentUploads) ReserveDocument(ctx context.Context, tx *sql.Tx, in service.DocumentOperation) (service.DocumentOperation, error) {
	_, err := tx.ExecContext(ctx, `INSERT INTO document_operations(id,account_id,actor_id,agent_id,operation,resource,key_hash,payload_hash)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(account_id,actor_id,agent_id,operation,resource,key_hash) DO NOTHING`,
		in.ID, in.AccountID, in.ActorID, in.AgentID, in.Operation, in.Resource, in.KeyHash, in.PayloadHash)
	if err != nil {
		return in, db.WrapError("reserve document operation", err)
	}
	var hash []byte
	err = tx.QueryRowContext(ctx, `SELECT id,payload_hash,result FROM document_operations
 WHERE account_id=$1 AND actor_id=$2 AND agent_id=$3 AND operation=$4 AND resource=$5 AND key_hash=$6 FOR UPDATE`,
		in.AccountID, in.ActorID, in.AgentID, in.Operation, in.Resource, in.KeyHash).Scan(&in.ID, &hash, &in.Result)
	if err != nil {
		return in, db.WrapError("read document operation", err)
	}
	if !bytes.Equal(hash, in.PayloadHash) {
		return in, service.ErrIdempotencyConflict
	}
	return in, nil
}

func (r *DocumentUploads) CompleteDocument(ctx context.Context, tx *sql.Tx, in service.DocumentOperation) error {
	_, err := tx.ExecContext(ctx, `UPDATE document_operations SET result=$2::jsonb WHERE id=$1`, in.ID, string(in.Result))
	return db.WrapError("complete document operation", err)
}

func (r *DocumentUploads) InsertDocument(ctx context.Context, tx *sql.Tx, in service.DocumentUploadRecord, name string, revision int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE agents SET knowledge_revision=$3 WHERE account_id=$1 AND id=$2`, in.AccountID, in.AgentID, revision); err != nil {
		return db.WrapError("advance knowledge revision", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO documents(id,account_id,agent_id,name,current_version) VALUES($1,$2,$3,$4,1)`, in.DocumentID, in.AccountID, in.AgentID, name); err != nil {
		return db.WrapError("insert document", err)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key,knowledge_revision) VALUES($1,$2,$3,$4,$5,$6)`, in.AccountID, in.AgentID, in.DocumentID, in.Version, in.StorageKey, revision)
	return db.WrapError("insert document version", err)
}

func (r *DocumentUploads) InsertDocumentJob(ctx context.Context, tx *sql.Tx, doc service.Document, job, operation, request, event string, attempt int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,request_id,trace_id,knowledge_revision,attempt)
 SELECT $1,$2,1,$3,account_id,agent_id,id,$4,$5,$5,$6,$7 FROM documents WHERE id=$8 AND agent_id=$9`,
		job, operation, event, doc.Version, request, doc.KnowledgeRevision, attempt, doc.ID, doc.AgentID)
	if err != nil {
		return db.WrapError("insert document job", err)
	}
	if attempt == 1 {
		_, err = tx.ExecContext(ctx, `UPDATE document_versions SET current_job_id=$4 WHERE document_id=$1 AND agent_id=$2 AND version=$3`, doc.ID, doc.AgentID, doc.Version, job)
		if err != nil {
			return db.WrapError("link document job", err)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO job_outbox(job_id,attempt) VALUES($1,$2)`, job, attempt)
	return db.WrapError("insert document outbox", err)
}

const documentColumns = `d.id,d.agent_id,d.name,v.version,v.knowledge_revision,v.status,
 NULLIF(v.error_code,'processing_failed')`
const documentJoin = ` FROM documents d JOIN document_versions v ON
 (v.account_id,v.agent_id,v.document_id,v.version)=(d.account_id,d.agent_id,d.id,d.current_version)
 JOIN agents a ON (a.account_id,a.id)=(d.account_id,d.agent_id)
 WHERE d.account_id=$1 AND d.tombstoned_at IS NULL AND a.deleted_at IS NULL`

func scanDocument(row rowScanner) (service.Document, error) {
	var doc service.Document
	err := row.Scan(&doc.ID, &doc.AgentID, &doc.Name, &doc.Version, &doc.KnowledgeRevision, &doc.Status, &doc.ErrorCode)
	if errors.Is(err, sql.ErrNoRows) {
		return doc, service.ErrDocumentNotFound
	}
	return doc, db.WrapError("read document", err)
}

func (r *DocumentUploads) Document(ctx context.Context, account, id string) (service.Document, error) {
	return scanDocument(r.pool.QueryRowContext(ctx, `SELECT `+documentColumns+documentJoin+` AND d.id=$2`, account, id))
}

func (r *DocumentUploads) DocumentAgentID(ctx context.Context, account, id string) (string, error) {
	var agent string
	err := r.pool.QueryRowContext(ctx, `SELECT d.agent_id FROM documents d
 JOIN agents a ON (a.account_id,a.id)=(d.account_id,d.agent_id)
 WHERE d.account_id=$1 AND d.id=$2 AND d.tombstoned_at IS NULL AND a.deleted_at IS NULL`, account, id).Scan(&agent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", service.ErrDocumentNotFound
	}
	return agent, db.WrapError("read document agent", err)
}

func (r *DocumentUploads) LockDocument(ctx context.Context, tx *sql.Tx, account, id string) (service.DocumentAttempt, error) {
	var doc service.DocumentAttempt
	err := tx.QueryRowContext(ctx, `SELECT d.id,d.agent_id,v.version,COALESCE(v.knowledge_revision,0),v.status,
 COALESCE(j.id::text,''), COALESCE(j.operation_id::text,''), COALESCE(j.event_type,''), COALESCE(j.attempt,0)
 FROM documents d JOIN document_versions v ON (v.account_id,v.agent_id,v.document_id)=(d.account_id,d.agent_id,d.id)
 JOIN agents a ON (a.account_id,a.id)=(d.account_id,d.agent_id)
 LEFT JOIN jobs j ON j.id=v.current_job_id
 WHERE d.account_id=$1 AND d.id=$2 AND d.tombstoned_at IS NULL AND a.deleted_at IS NULL
 ORDER BY v.version DESC LIMIT 1 FOR UPDATE OF d,v`, account, id).
		Scan(&doc.ID, &doc.AgentID, &doc.Version, &doc.KnowledgeRevision, &doc.Status,
			&doc.JobID, &doc.OperationID, &doc.EventType, &doc.Attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return doc, service.ErrDocumentNotFound
	}
	return doc, db.WrapError("lock document", err)
}

func (r *DocumentUploads) InsertReindexVersion(ctx context.Context, tx *sql.Tx, account string, candidate service.Document) error {
	result, err := tx.ExecContext(ctx, `WITH candidate AS (
 INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key,knowledge_revision)
 SELECT v.account_id,v.agent_id,v.document_id,$4::bigint,v.storage_key,$5::bigint
 FROM document_versions v JOIN document_originals o ON o.storage_key=v.storage_key
 WHERE (v.account_id,v.agent_id,v.document_id)=($1,$2,$3) AND v.version=$4::bigint-1 AND v.status='ready'
 RETURNING account_id,agent_id
 ) UPDATE agents a SET knowledge_revision=$5 FROM candidate c WHERE (a.account_id,a.id)=(c.account_id,c.agent_id)`,
		account, candidate.AgentID, candidate.ID, candidate.Version, candidate.KnowledgeRevision)
	if err != nil {
		return db.WrapError("create reindex version", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return db.WrapError("check reindex version", err)
	}
	if count != 1 {
		return service.ErrDocumentState
	}
	return nil
}

func (r *DocumentUploads) RetryDocument(ctx context.Context, tx *sql.Tx, account, id, oldJob, job string) error {
	_, err := tx.ExecContext(ctx, `UPDATE document_versions SET status='pending',error_code=NULL,current_job_id=$4
 WHERE account_id=$1 AND document_id=$2 AND current_job_id=$3 AND status='failed'`, account, id, oldJob, job)
	return db.WrapError("reset document status", err)
}

func (r *DocumentUploads) Documents(ctx context.Context, account, agent string, limit int, pos *service.DocumentPosition) ([]service.Document, []service.DocumentPosition, error) {
	var exists bool
	if err := r.pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL)`, account, agent).Scan(&exists); err != nil {
		return nil, nil, db.WrapError("check document agent", err)
	}
	if !exists {
		return nil, nil, service.ErrAgentNotFound
	}
	query := `SELECT ` + documentColumns + `,d.created_at` + documentJoin + ` AND d.agent_id=$2`
	args := []any{account, agent, limit}
	if pos != nil {
		query += ` AND (d.created_at,d.id)<($4,$5)`
		args = append(args, pos.CreatedAt, pos.ID)
	}
	query += ` ORDER BY d.created_at DESC,d.id DESC LIMIT $3`
	rows, err := r.pool.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, db.WrapError("list documents", err)
	}
	defer func() { _ = rows.Close() }()
	docs := []service.Document{}
	positions := []service.DocumentPosition{}
	for rows.Next() {
		var d service.Document
		var p service.DocumentPosition
		if err := rows.Scan(&d.ID, &d.AgentID, &d.Name, &d.Version, &d.KnowledgeRevision, &d.Status, &d.ErrorCode, &p.CreatedAt); err != nil {
			return nil, nil, db.WrapError("read document page", err)
		}
		p.ID = d.ID
		docs = append(docs, d)
		positions = append(positions, p)
	}
	return docs, positions, db.WrapError("iterate documents", rows.Err())
}

func (r *DocumentUploads) DocumentJob(ctx context.Context, account, id string) (service.DocumentJob, error) {
	var job service.DocumentJob
	err := r.pool.QueryRowContext(ctx, `SELECT j.id,j.status,j.error_code
 FROM jobs j JOIN agents a ON (a.account_id,a.id)=(j.account_id,j.agent_id)
 WHERE j.account_id=$1 AND j.id=$2 AND a.deleted_at IS NULL`, account, id).Scan(&job.ID, &job.Status, &job.ErrorCode)
	if errors.Is(err, sql.ErrNoRows) {
		return job, service.ErrDocumentNotFound
	}
	return job, db.WrapError("read document job", err)
}
