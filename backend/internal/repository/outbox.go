package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/messaging"
)

var ErrClaimLost = errors.New("outbox claim lost")

type OutboxClaim struct {
	Message    messaging.Message
	Generation int64
}

func ClaimOutbox(ctx context.Context, pool *sql.DB, lease time.Duration) (*OutboxClaim, error) {
	if lease <= 0 {
		return nil, errors.New("invalid outbox lease")
	}
	var claim *OutboxClaim
	err := db.WithTx(ctx, pool, func(ctx context.Context, tx *sql.Tx) error {
		var id string
		var attempt int64
		var generation int64
		err := tx.QueryRowContext(ctx, `WITH picked AS (
   SELECT job_id, attempt FROM job_outbox
   WHERE published_at IS NULL AND (lease_until IS NULL OR lease_until <= clock_timestamp())
   ORDER BY created_at, job_id, attempt LIMIT 1 FOR UPDATE SKIP LOCKED
  ) UPDATE job_outbox o SET lease_until = clock_timestamp() + $1 * interval '1 second',
   claim_generation = o.claim_generation + 1
   FROM picked p WHERE (o.job_id,o.attempt)=(p.job_id,p.attempt)
   RETURNING o.job_id,o.attempt,o.claim_generation`, lease.Seconds()).Scan(&id, &attempt, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return db.WrapError("claim outbox", err)
		}
		var body []byte
		if err := tx.QueryRowContext(ctx, `SELECT message FROM job_outbox_messages WHERE job_id=$1 AND attempt=$2`, id, attempt).Scan(&body); err != nil {
			return db.WrapError("read outbox message", err)
		}
		var msg messaging.Message
		if err := json.Unmarshal(body, &msg); err != nil {
			return err
		}
		claim = &OutboxClaim{Message: msg, Generation: generation}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claim, nil
}

func MarkOutbox(ctx context.Context, pool *sql.DB, claim *OutboxClaim) error {
	return db.WithTx(ctx, pool, func(ctx context.Context, tx *sql.Tx) error {
		var agent string
		if err := tx.QueryRowContext(ctx, `SELECT a.id FROM agents a JOIN jobs j
			ON (a.account_id,a.id)=(j.account_id,j.agent_id)
			WHERE j.id=$1 FOR UPDATE OF a`, claim.Message.JobID).Scan(&agent); err != nil {
			return db.WrapError("lock outbox agent", err)
		}
		res, err := tx.ExecContext(ctx, `UPDATE job_outbox SET published_at=clock_timestamp(), lease_until=NULL
   WHERE job_id=$1 AND attempt=$2 AND claim_generation=$3 AND published_at IS NULL
   AND lease_until > clock_timestamp()`, claim.Message.JobID, claim.Message.Attempt, claim.Generation)
		if err != nil {
			return db.WrapError("mark outbox", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return db.WrapError("check outbox mark", err)
		}
		if n != 1 {
			return ErrClaimLost
		}
		queued, err := tx.ExecContext(ctx, `UPDATE jobs SET status='queued' WHERE id=$1 AND attempt=$2 AND status='pending'`,
			claim.Message.JobID, claim.Message.Attempt)
		if err != nil {
			return db.WrapError("queue job", err)
		}
		n, err = queued.RowsAffected()
		if err != nil {
			return db.WrapError("check queued job", err)
		}
		if n == 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE document_versions v SET status='processing'
			FROM documents d,jobs j WHERE j.id=$1 AND v.current_job_id=j.id
			AND (d.account_id,d.agent_id,d.id)=(v.account_id,v.agent_id,v.document_id)
			AND d.tombstoned_at IS NULL AND v.status='pending'
			AND (d.current_version IS NULL OR v.version >= d.current_version)
			AND NOT EXISTS (SELECT 1 FROM document_versions newer
			    WHERE (newer.account_id,newer.agent_id,newer.document_id)=
			          (v.account_id,v.agent_id,v.document_id) AND newer.version > v.version)
			AND j.event_type IN ('document.index','document.reindex')`, claim.Message.JobID)
		if err != nil {
			return db.WrapError("start document processing", err)
		}
		_, err = tx.ExecContext(ctx, `UPDATE coverage_runs SET status='running'
			WHERE current_job_id=$1 AND status='pending'`, claim.Message.JobID)
		return db.WrapError("start coverage", err)
	})
}

func DelayOutbox(ctx context.Context, pool *sql.DB, claim *OutboxClaim, delay time.Duration) error {
	if delay <= 0 {
		return errors.New("invalid outbox delay")
	}
	res, err := pool.ExecContext(ctx, `UPDATE job_outbox SET lease_until=clock_timestamp() + $4 * interval '1 second'
  WHERE job_id=$1 AND attempt=$2 AND claim_generation=$3 AND published_at IS NULL
  AND lease_until > clock_timestamp()`, claim.Message.JobID, claim.Message.Attempt, claim.Generation, delay.Seconds())
	if err != nil {
		return db.WrapError("delay outbox", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return db.WrapError("check outbox delay", err)
	}
	if n != 1 {
		return ErrClaimLost
	}
	return nil
}
