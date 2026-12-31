package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type WidgetSessions struct{ pool *sql.DB }

func NewWidgetSessions(pool *sql.DB) *WidgetSessions { return &WidgetSessions{pool: pool} }

func (w *WidgetSessions) Published(ctx context.Context, tx *sql.Tx, publicID, origin string) (models.PublishedWidget, error) {
	var out models.PublishedWidget
	err := tx.QueryRowContext(ctx, `SELECT a.account_id, a.id, COALESCE(ac.company_name, ''),
			a.published_config_revision, c.published, EXISTS (
				SELECT 1 FROM widget_allowed_origins o
				WHERE (o.account_id,o.agent_id,o.origin)=(a.account_id,a.id,$2)
			)
		FROM agents a
		JOIN accounts ac ON ac.id=a.account_id
		JOIN widget_configs c ON (c.account_id,c.agent_id)=(a.account_id,a.id)
		WHERE a.public_id=$1 AND a.status='published' AND a.deleted_at IS NULL
			AND a.published_config_revision>0
		FOR SHARE OF a, c, ac`, publicID, origin).
		Scan(&out.AccountID, &out.AgentID, &out.CompanyName, &out.ConfigRevision, &out.Config, &out.OriginAllowed)
	if errors.Is(err, sql.ErrNoRows) {
		return out, service.ErrAgentNotFound
	}
	return out, db.WrapError("read published widget", err)
}

func (w *WidgetSessions) Insert(ctx context.Context, tx *sql.Tx, session models.VerifiedWidgetSession, origin string, revision int64, hash [32]byte) (time.Time, error) {
	var expiresAt time.Time
	err := tx.QueryRowContext(ctx, `WITH allowed AS (
			SELECT 1 FROM widget_allowed_origins
			WHERE (account_id,agent_id,origin)=($2,$3,$6)
		), conversation AS (
			INSERT INTO conversations (id,account_id,agent_id,visitor_id)
			SELECT $4,$2,$3,$5 FROM allowed RETURNING id
		)
		INSERT INTO widget_sessions (token_hash,account_id,agent_id,conversation_id,visitor_id,
			origin,config_revision,consent_version,created_at,expires_at,frame_origin)
		SELECT $1,$2,$3,id,$5,$6,$7,$8,statement_timestamp(),statement_timestamp()+interval '30 minutes',NULLIF($9,'')
		FROM conversation RETURNING expires_at`, hash[:], session.AccountID, session.AgentID, session.ConversationID,
		session.VisitorID, origin, revision, session.ConsentVersion, session.Origin).Scan(&expiresAt)
	var pgErr *pgconn.PgError
	if errors.Is(err, sql.ErrNoRows) || (errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "widget_sessions_allowed_origin_fk") {
		return expiresAt, service.ErrForbidden
	}
	return expiresAt, db.WrapError("insert widget session and conversation", err)
}

func (w *WidgetSessions) Verify(ctx context.Context, hash [32]byte) (models.VerifiedWidgetSession, error) {
	var out models.VerifiedWidgetSession
	err := w.pool.QueryRowContext(ctx, `SELECT s.account_id,s.agent_id,s.visitor_id,s.conversation_id,s.consent_version,COALESCE(s.frame_origin,s.origin)
		FROM widget_sessions s
		JOIN agents a ON (a.account_id,a.id)=(s.account_id,s.agent_id)
		JOIN accounts ac ON ac.id=s.account_id
		WHERE s.token_hash=$1 AND s.expires_at>statement_timestamp()
			AND a.status='published' AND a.deleted_at IS NULL AND a.published_config_revision=s.config_revision
			AND ac.company_name IS NOT NULL`, hash[:]).
		Scan(&out.AccountID, &out.AgentID, &out.VisitorID, &out.ConversationID, &out.ConsentVersion, &out.Origin)
	if errors.Is(err, sql.ErrNoRows) {
		return out, service.ErrUnauthorized
	}
	return out, db.WrapError("verify widget session", err)
}

func (w *WidgetSessions) AllowsOrigin(ctx context.Context, origin string) (bool, error) {
	var allowed bool
	err := w.pool.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM widget_allowed_origins o
		JOIN agents a ON (a.account_id,a.id)=(o.account_id,o.agent_id)
		JOIN accounts ac ON ac.id=a.account_id
		WHERE o.origin=$1 AND a.status='published' AND a.deleted_at IS NULL AND ac.company_name IS NOT NULL
	)`, origin).Scan(&allowed)
	return allowed, db.WrapError("check widget origin", err)
}

func (w *WidgetSessions) PurgeExpired(ctx context.Context) error {
	for {
		var tickets int64
		if err := w.pool.QueryRowContext(ctx, `WITH expired AS (
 DELETE FROM widget_embed_tickets WHERE ticket_hash IN (
 SELECT ticket_hash FROM widget_embed_tickets WHERE expires_at<=statement_timestamp()
 ORDER BY expires_at LIMIT 1000 FOR UPDATE SKIP LOCKED) RETURNING 1)
 SELECT count(*) FROM expired`).Scan(&tickets); err != nil {
			return db.WrapError("expire embed tickets", err)
		}
		var count int64
		if err := w.pool.QueryRowContext(ctx, "SELECT purge_expired_widget_sessions()").Scan(&count); err != nil {
			return db.WrapError("purge expired widget sessions", err)
		}
		if count < 1000 && tickets < 1000 {
			return nil
		}
	}
}

func (w *WidgetSessions) IssueTicket(ctx context.Context, tx *sql.Tx, p models.PublishedWidget, origin string, hash [32]byte) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO widget_embed_tickets(ticket_hash,account_id,agent_id,origin)
 SELECT $1,account_id,agent_id,origin FROM widget_allowed_origins WHERE account_id=$2 AND agent_id=$3 AND origin=$4 FOR KEY SHARE`, hash[:], p.AccountID, p.AgentID, origin)
	return ticketResult(result, err)
}

func (w *WidgetSessions) ConsumeTicket(ctx context.Context, tx *sql.Tx, p models.PublishedWidget, origin string, hash [32]byte) error {
	result, err := tx.ExecContext(ctx, `DELETE FROM widget_embed_tickets WHERE ticket_hash=$1 AND account_id=$2 AND agent_id=$3 AND origin=$4 AND expires_at>statement_timestamp()`, hash[:], p.AccountID, p.AgentID, origin)
	return ticketResult(result, err)
}

func ticketResult(result sql.Result, err error) error {
	if err != nil {
		return db.WrapError("change embed ticket", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return db.WrapError("count embed tickets", err)
	}
	if n != 1 {
		return service.ErrForbidden
	}
	return nil
}
