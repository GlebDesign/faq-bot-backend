package repository

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/messaging"
)

var (
	ErrScope    = errors.New("result scope does not match job")
	ErrConflict = errors.New("conflicting result")
	ErrStale    = errors.New("stale result")
)

func RecordResult(ctx context.Context, tx *sql.Tx, msg messaging.Message) (bool, error) {
	event := ""
	for _, kind := range []string{"document.index", "document.delete", "document.reindex", "coverage.run"} {
		if (msg.Status == "completed" || msg.Status == "failed") && msg.EventType == kind+"."+msg.Status {
			event = kind
			break
		}
	}
	if event == "" || msg.SchemaVersion != 1 {
		return false, ErrScope
	}
	var locked string
	err := tx.QueryRowContext(ctx, `SELECT a.id FROM agents a JOIN jobs j
		ON (a.account_id,a.id)=(j.account_id,j.agent_id)
		WHERE j.id=$1 AND j.account_id=$2 AND j.agent_id=$3 AND a.deleted_at IS NULL
		FOR UPDATE OF a`, msg.JobID, msg.AccountID, msg.AgentID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrScope
	}
	if err != nil {
		return false, db.WrapError("lock result agent", err)
	}
	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM jobs
		WHERE id = $1 AND operation_id = $2 AND account_id = $3 AND agent_id = $4
		AND event_type = $5 AND document_id IS NOT DISTINCT FROM NULLIF($6,'')::uuid
		AND document_version IS NOT DISTINCT FROM NULLIF($7::bigint,0)
		AND coverage_run_id IS NOT DISTINCT FROM NULLIF($8,'')::uuid
		AND knowledge_revision = $9 AND attempt = $10 AND schema_version = $11
		AND request_id = $12 AND trace_id = $13 FOR UPDATE`,
		msg.JobID, msg.OperationID, msg.AccountID, msg.AgentID, event,
		msg.DocumentID, msg.DocumentVersion, msg.CoverageRunID, msg.KnowledgeRevision,
		msg.Attempt, msg.SchemaVersion, msg.RequestID, msg.TraceID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrScope
	}
	if err != nil {
		return false, db.WrapError("read result job", err)
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return false, err
	}
	hash := sha256.Sum256(data)
	var previous []byte
	err = tx.QueryRowContext(ctx, `SELECT payload_hash FROM job_inbox WHERE job_id=$1 AND attempt=$2`,
		msg.JobID, msg.Attempt).Scan(&previous)
	if err == nil {
		if !bytes.Equal(previous, hash[:]) {
			return false, ErrConflict
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, db.WrapError("read result receipt", err)
	}
	if status != "pending" && status != "queued" && status != "processing" {
		return false, ErrStale
	}
	var current string
	if event == "coverage.run" {
		err = tx.QueryRowContext(ctx, `SELECT status FROM coverage_runs
			WHERE current_job_id=$1 FOR UPDATE`, msg.JobID).Scan(&current)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT v.status FROM document_versions v
			JOIN documents d ON (d.account_id,d.agent_id,d.id) =
			(v.account_id,v.agent_id,v.document_id)
			WHERE v.current_job_id=$1
			AND ((d.tombstoned_at IS NULL AND $2 <> 'document.delete'
			      AND (d.current_version IS NULL OR v.version >= d.current_version)
			      AND NOT EXISTS (SELECT 1 FROM document_versions newer
			          WHERE (newer.account_id,newer.agent_id,newer.document_id)=
			                (v.account_id,v.agent_id,v.document_id) AND newer.version > v.version))
			     OR (d.tombstoned_at IS NOT NULL AND $2 = 'document.delete'))
			FOR UPDATE OF d,v`, msg.JobID, event).Scan(&current)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrStale
	}
	if err != nil {
		return false, db.WrapError("lock current job", err)
	}
	switch event {
	case "coverage.run":
		if current != "running" && current != "pending" {
			return false, ErrStale
		}
	case "document.delete":
		if current != "deleting" {
			return false, ErrStale
		}
	default:
		if current != "processing" && current != "pending" {
			return false, ErrStale
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO job_inbox(job_id,attempt,payload_hash) VALUES($1,$2,$3)`,
		msg.JobID, msg.Attempt, hash[:])
	if err != nil {
		return false, db.WrapError("record result receipt", err)
	}
	return true, nil
}
