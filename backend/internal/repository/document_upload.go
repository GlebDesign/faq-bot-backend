package repository

import (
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

func (r *DocumentUploads) SaveUpload(ctx context.Context, in service.DocumentUploadRecord) error {
	written := false
	err := db.WithTx(ctx, r.pool, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO documents(id,account_id,agent_id)
			SELECT $3,account_id,id FROM agents WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL
			FOR UPDATE`, in.AccountID, in.AgentID, in.DocumentID)
		if err != nil {
			return db.WrapError("insert upload document", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return db.WrapError("count upload documents", err)
		}
		if n != 1 {
			return service.ErrAgentNotFound
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key)
			SELECT account_id,agent_id,id,$4,$5 FROM documents WHERE account_id=$1 AND agent_id=$2 AND id=$3`,
			in.AccountID, in.AgentID, in.DocumentID, in.Version, in.StorageKey)
		if err != nil {
			return db.WrapError("insert upload version", err)
		}
		written = true
		return nil
	})
	if err != nil && written {
		return errors.Join(service.ErrUploadUncertain, err)
	}
	return err
}
