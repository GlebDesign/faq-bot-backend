package repository

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"errors"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type VisitorContacts struct{ pool *sql.DB }

func NewVisitorContacts(pool *sql.DB) *VisitorContacts { return &VisitorContacts{pool: pool} }

const visitorContactFields = `
	id, agent_id, conversation_id, message_id, consent_version, status, created_at,
	COALESCE(CASE WHEN contact_expires_at > statement_timestamp() THEN contact END, '')`

func scanVisitorContact(row interface{ Scan(...any) error }) (models.VisitorContact, error) {
	var item models.VisitorContact
	err := row.Scan(&item.ID, &item.AgentID, &item.ConversationID, &item.MessageID,
		&item.ConsentVersion, &item.Status, &item.CreatedAt, &item.Contact)
	return item, err
}

func (r *VisitorContacts) List(ctx context.Context, account string, limit int, id string, createdAt time.Time) ([]models.VisitorContact, error) {
	var after any
	if id != "" {
		after = id
	}
	rows, err := r.pool.QueryContext(ctx, `SELECT `+visitorContactFields+`
		FROM visitor_contact_requests WHERE account_id=$1
		AND ($2::uuid IS NULL OR (created_at,id) < ($3,$2))
		ORDER BY created_at DESC, id DESC LIMIT $4`, account, after, createdAt, limit)
	if err != nil {
		return nil, db.WrapError("list visitor contact requests", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]models.VisitorContact, 0)
	for rows.Next() {
		item, err := scanVisitorContact(rows)
		if err != nil {
			return nil, db.WrapError("scan visitor contact request", err)
		}
		items = append(items, item)
	}
	return items, db.WrapError("read visitor contact requests", rows.Err())
}

func (r *VisitorContacts) Get(ctx context.Context, account, id string) (models.VisitorContact, error) {
	return getVisitorContact(ctx, r.pool, account, id)
}

func getVisitorContact(ctx context.Context, reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, account, id string) (models.VisitorContact, error) {
	item, err := scanVisitorContact(reader.QueryRowContext(ctx, `SELECT `+visitorContactFields+`
		FROM visitor_contact_requests WHERE account_id=$1 AND id=$2`, account, id))
	if errors.Is(err, sql.ErrNoRows) {
		return models.VisitorContact{}, service.ErrVisitorContactNotFound
	}
	return item, db.WrapError("read visitor contact request", err)
}

func (r *VisitorContacts) Create(ctx context.Context, tx *sql.Tx, session models.VerifiedWidgetSession, id string, keyHash, payloadMAC []byte, in models.VisitorContactCreate) (string, error) {
	var owned bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM conversations c JOIN messages m
		  ON (m.account_id, m.agent_id, m.conversation_id) = (c.account_id, c.agent_id, c.id)
		WHERE c.account_id=$1 AND c.agent_id=$2 AND c.visitor_id=$3 AND c.id=$4 AND m.id=$5
	)`, session.AccountID, session.AgentID, session.VisitorID, session.ConversationID, in.MessageID).Scan(&owned)
	if err != nil {
		return "", db.WrapError("verify visitor contact source", err)
	}
	if !owned {
		return "", service.ErrVisitorContactNotFound
	}
	lockScope := "visitor-contact-create:" + session.AccountID + ":" + session.AgentID + ":" + session.VisitorID
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockScope); err != nil {
		return "", db.WrapError("lock visitor contact session", err)
	}
	if session.TokenHash != ([32]byte{}) {
		var active bool
		err := tx.QueryRowContext(ctx, "SELECT lock_active_widget_session($1,$2)", session.TokenHash[:], session.ConversationID).Scan(&active)
		if err != nil {
			return "", db.WrapError("recheck widget session", err)
		}
		if !active {
			return "", service.ErrUnauthorized
		}
	}
	var replayID string
	var priorMAC []byte
	err = tx.QueryRowContext(ctx, `SELECT request_id, payload_mac FROM visitor_contact_create_replays
		WHERE account_id=$1 AND agent_id=$2 AND visitor_id=$3 AND key_hash=$4`,
		session.AccountID, session.AgentID, session.VisitorID, keyHash).Scan(&replayID, &priorMAC)
	switch {
	case err == nil:
		if !hmac.Equal(priorMAC, payloadMAC) {
			return "", service.ErrIdempotencyConflict
		}
		return replayID, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", db.WrapError("read visitor contact replay", err)
	}

	var duplicate bool
	err = tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM visitor_contact_requests WHERE message_id=$1)", in.MessageID).Scan(&duplicate)
	if err != nil {
		return "", db.WrapError("check existing visitor contact request", err)
	}
	if duplicate {
		return "", service.ErrVisitorContactConflict
	}
	if in.ConsentVersion != session.ConsentVersion {
		return "", service.ErrContactConsentRequired
	}

	var limited bool
	err = tx.QueryRowContext(ctx, `SELECT count(*) >= 5 FROM (
		SELECT 1 FROM visitor_contact_requests WHERE account_id=$1 AND agent_id=$2 AND visitor_id=$3
		AND created_at > statement_timestamp() - interval '10 minutes' LIMIT 5
	) recent`, session.AccountID, session.AgentID, session.VisitorID).Scan(&limited)
	if err != nil {
		return "", db.WrapError("check visitor contact session limit", err)
	}
	if limited {
		return "", service.ErrVisitorContactLimit
	}

	_, err = tx.ExecContext(ctx, `INSERT INTO visitor_contact_requests
		(id, account_id, agent_id, visitor_id, conversation_id, message_id, contact, consent_version, created_at, contact_expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,statement_timestamp(),statement_timestamp() + interval '720 hours')`,
		id, session.AccountID, session.AgentID, session.VisitorID, session.ConversationID, in.MessageID, in.Contact, in.ConsentVersion)
	if err != nil {
		return "", db.WrapError("insert visitor contact request", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO visitor_contact_create_replays
		(account_id, agent_id, visitor_id, key_hash, payload_mac, request_id) VALUES ($1,$2,$3,$4,$5,$6)`,
		session.AccountID, session.AgentID, session.VisitorID, keyHash, payloadMAC, id)
	return id, db.WrapError("record visitor contact creation replay", err)
}

func (r *VisitorContacts) ChangeStatus(ctx context.Context, tx *sql.Tx, account, actor, id string, keyHash []byte, status string) (models.VisitorContactMutation, error) {
	var result models.VisitorContactMutation
	var current string
	err := tx.QueryRowContext(ctx, `SELECT status FROM visitor_contact_requests
		WHERE account_id=$1 AND id=$2 FOR NO KEY UPDATE`, account, id).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return result, service.ErrVisitorContactNotFound
	}
	if err != nil {
		return result, db.WrapError("lock visitor contact request", err)
	}
	var allowed bool
	if err := tx.QueryRowContext(ctx, "SELECT lock_package_request_member($1,$2)", account, actor).Scan(&allowed); err != nil {
		return result, db.WrapError("lock visitor contact actor membership", err)
	}
	if !allowed {
		return result, service.ErrForbidden
	}
	if len(keyHash) != 32 || (status != "in_progress" && status != "closed") {
		return result, service.ErrInvalidVisitorContact
	}
	var prior string
	err = tx.QueryRowContext(ctx, `SELECT status FROM visitor_contact_status_replays
		WHERE account_id=$1 AND actor_id=$2 AND request_id=$3 AND key_hash=$4`, account, actor, id, keyHash).Scan(&prior)
	switch {
	case err == nil:
		if prior != status {
			return result, service.ErrIdempotencyConflict
		}
		result.Request, err = getVisitorContact(ctx, tx, account, id)
		result.Request.Status = prior
		return result, err
	case !errors.Is(err, sql.ErrNoRows):
		return result, db.WrapError("read visitor contact status replay", err)
	}

	if current == "closed" || (current == "in_progress" && status != "closed") {
		return result, service.ErrVisitorContactConflict
	}
	err = tx.QueryRowContext(ctx, `UPDATE visitor_contact_requests SET status=$3
		WHERE account_id=$1 AND id=$2 RETURNING statement_timestamp()`, account, id, status).Scan(&result.ChangedAt)
	if err != nil {
		return result, db.WrapError("update visitor contact status", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO visitor_contact_status_replays
		(account_id, actor_id, request_id, key_hash, status) VALUES ($1,$2,$3,$4,$5)`, account, actor, id, keyHash, status)
	if err != nil {
		return result, db.WrapError("record visitor contact status replay", err)
	}
	result.OldStatus = current
	result.Request, err = getVisitorContact(ctx, tx, account, id)
	return result, err
}

func (r *VisitorContacts) PurgeExpired(ctx context.Context) (int64, error) {
	var count int64
	err := r.pool.QueryRowContext(ctx, "SELECT purge_expired_visitor_contacts()").Scan(&count)
	return count, db.WrapError("purge expired visitor contacts", err)
}
