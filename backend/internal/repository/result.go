package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/messaging"
)

func (r *DocumentUploads) ApplyResult(ctx context.Context, tx *sql.Tx, msg messaging.Message) (bool, error) {
	inserted, err := RecordResult(ctx, tx, msg)
	if err != nil {
		return false, err
	}
	event := msg.EventType[:len(msg.EventType)-len(msg.Status)-1]
	indexed := msg.Status == "completed" && (event == "document.index" || event == "document.reindex")
	if !inserted {
		if indexed {
			return false, activateIndexedRevision(ctx, tx, msg.AccountID, msg.AgentID)
		}
		return false, nil
	}
	if indexed {
		if err := checkIndexedChunks(ctx, tx, msg); err != nil {
			return false, err
		}
	}
	var code string
	if len(msg.ErrorCode) > 0 {
		if err := json.Unmarshal(msg.ErrorCode, &code); err != nil {
			return false, ErrScope
		}
	}
	if event == "coverage.run" {
		var results any
		if msg.Status == "completed" {
			data, err := json.Marshal(msg.Results)
			if err != nil {
				return false, err
			}
			results = string(data)
		}
		res, err := tx.ExecContext(ctx, `UPDATE coverage_runs SET status=$2,results=$3::jsonb
   WHERE current_job_id=$1 AND status IN ('pending','running')`, msg.JobID, msg.Status, results)
		if err := checkResultUpdate(res, err); err != nil {
			return false, err
		}
	} else {
		status := "ready"
		var docCode any
		switch {
		case event == "document.delete" && msg.Status == "completed":
			status = "deleted"
		case msg.Status == "failed":
			status = "failed"
			docCode = code
		}
		res, err := tx.ExecContext(ctx, `UPDATE document_versions SET status=$2,error_code=$3
   WHERE current_job_id=$1 AND status IN ('pending','processing','deleting')`, msg.JobID, status, docCode)
		if err := checkResultUpdate(res, err); err != nil {
			return false, err
		}
		if status == "ready" {
			res, err := tx.ExecContext(ctx, `UPDATE documents d SET current_version=$2
    WHERE d.id=$1 AND d.account_id=$3 AND d.agent_id=$4 AND d.tombstoned_at IS NULL
    AND (d.current_version IS NULL OR d.current_version <= $2)`,
				msg.DocumentID, msg.DocumentVersion, msg.AccountID, msg.AgentID)
			if err := checkResultUpdate(res, err); err != nil {
				return false, err
			}
		}
	}
	var jobCode any
	if msg.Status == "failed" {
		jobCode = "processing_failed"
		if event == "document.delete" {
			jobCode = "delete_failed"
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status=$2,error_code=$3
  WHERE id=$1 AND attempt=$4 AND status IN ('pending','queued','processing')`,
		msg.JobID, msg.Status, jobCode, msg.Attempt)
	if err := checkResultUpdate(res, err); err != nil {
		return false, err
	}
	if indexed || msg.Status == "completed" && event == "document.delete" {
		if err := activateIndexedRevision(ctx, tx, msg.AccountID, msg.AgentID); err != nil {
			return false, err
		}
	}
	return true, nil
}

func checkResultUpdate(res sql.Result, err error) error {
	if err != nil {
		return db.WrapError("apply result", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return db.WrapError("check result update", err)
	}
	if n != 1 {
		return errors.New("result update lost")
	}
	return nil
}
