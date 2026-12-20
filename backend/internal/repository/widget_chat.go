package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

func lockWidgetChat(ctx context.Context, tx *sql.Tx, account, agent, conversation, visitor string, hash []byte) (int64, error) {
	var revision, publishedConfig int64
	err := tx.QueryRowContext(ctx, `SELECT a.active_knowledge_revision,a.published_config_revision
		FROM agents a JOIN accounts ac ON ac.id=a.account_id
		WHERE a.account_id=$1 AND a.id=$2 AND a.status='published' AND a.deleted_at IS NULL
		  AND ac.company_name IS NOT NULL FOR SHARE OF a`, account, agent).Scan(&revision, &publishedConfig)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, service.ErrUnauthorized
	}
	if err != nil {
		return 0, db.WrapError("lock widget publication", err)
	}
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((
		SELECT lock_active_widget_session(s.token_hash,s.conversation_id)
		FROM widget_sessions s WHERE s.account_id=$1 AND s.agent_id=$2 AND s.conversation_id=$3 AND s.visitor_id=$4
		  AND s.config_revision=$5 AND ($6::bytea IS NULL OR s.token_hash=$6)
	), false)`, account, agent, conversation, visitor, publishedConfig, hash).Scan(&active)
	if err != nil {
		return 0, db.WrapError("lock scoped widget session", err)
	}
	if !active {
		return 0, service.ErrUnauthorized
	}
	return revision, nil
}

func (r *Chat) AcceptWidgetMessage(ctx context.Context, tx *sql.Tx, session models.VerifiedWidgetSession, in models.AIRequestInput, allowCreate bool) (models.AIRequest, error) {
	revision, err := lockWidgetChat(ctx, tx, in.AccountID, in.AgentID, in.ConversationID, in.VisitorID, session.TokenHash[:])
	if err != nil {
		return models.AIRequest{}, err
	}
	return acceptScopedMessage(ctx, tx, in, allowCreate && revision > 0)
}

func (r *Chat) WidgetGenerationContext(ctx context.Context, tx *sql.Tx, session models.VerifiedWidgetSession, requestID string) (models.AIRequest, *models.ChatGenerationContext, error) {
	account, agent, conversation := session.AccountID, session.AgentID, session.ConversationID
	revision, err := lockWidgetChat(ctx, tx, account, agent, conversation, session.VisitorID, session.TokenHash[:])
	if err != nil {
		return models.AIRequest{}, nil, err
	}
	var request models.AIRequest
	out := models.ChatGenerationContext{KnowledgeRevision: revision}
	var createdAt time.Time
	var pending, reserved bool
	var result []byte
	err = tx.QueryRowContext(ctx, `SELECT r.id,r.message_id,r.state,r.result,m.question,m.created_at,
		m.status IN ('accepted','generating'),
		EXISTS (SELECT 1 FROM quota_reservations q WHERE q.account_id=r.account_id AND q.ai_request_id=r.id)
	FROM ai_requests r JOIN messages m
	  ON (m.account_id,m.agent_id,m.conversation_id,m.id)=(r.account_id,r.agent_id,r.conversation_id,r.message_id)
	WHERE r.account_id=$1 AND r.agent_id=$2 AND r.conversation_id=$3 AND r.visitor_id=$4
	  AND r.id=$5 AND r.operation='widget_message'`, account, agent, conversation, session.VisitorID, requestID).
		Scan(&request.ID, &request.MessageID, &request.State, &result, &out.Question, &createdAt, &pending, &reserved)
	if errors.Is(err, sql.ErrNoRows) {
		return models.AIRequest{}, nil, service.ErrChatNotFound
	}
	if err != nil {
		return models.AIRequest{}, nil, db.WrapError("read widget generation scope", err)
	}
	request.Result = result
	if request.State != "accepted" || reserved || revision < 1 {
		return request, nil, nil
	}
	if !pending {
		return models.AIRequest{}, nil, service.ErrChatNotFound
	}
	err = loadGenerationHistory(ctx, tx, account, agent, conversation, createdAt, request.MessageID, &out)
	return request, &out, err
}

func (r *Chat) ListWidgetMessages(ctx context.Context, tx *sql.Tx, session models.VerifiedWidgetSession, limit int, pos *models.ChatPosition) ([]models.Message, error) {
	account, agent, conversation := session.AccountID, session.AgentID, session.ConversationID
	if _, err := lockWidgetChat(ctx, tx, account, agent, conversation, session.VisitorID, session.TokenHash[:]); err != nil {
		return nil, err
	}
	query := `SELECT id,conversation_id,status,question,answer,created_at FROM messages
		WHERE account_id=$1 AND agent_id=$2 AND conversation_id=$3`
	args := []any{account, agent, conversation, limit}
	if pos != nil {
		query += ` AND (created_at,id)<($5,$6)`
		args = append(args, pos.CreatedAt, pos.ID)
	}
	query += ` ORDER BY created_at DESC,id DESC LIMIT $4`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, db.WrapError("list widget messages", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]models.Message, 0)
	for rows.Next() {
		var m models.Message
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.Status, &m.Question, &m.Answer, &m.CreatedAt); err != nil {
			return nil, db.WrapError("read widget message", err)
		}
		items = append(items, m)
	}
	return items, db.WrapError("iterate widget messages", rows.Err())
}
