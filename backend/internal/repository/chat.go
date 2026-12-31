package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type Chat struct{ pool *sql.DB }

func NewChat(pool *sql.DB) *Chat { return &Chat{pool: pool} }

func (r *Chat) CreateConversation(ctx context.Context, tx *sql.Tx, accountID, memberID, agentID, id, key string) (models.Conversation, error) {
	if _, err := lockChatWrite(ctx, tx, accountID, memberID, agentID, ""); err != nil {
		return models.Conversation{}, err
	}
	hash := sha256.Sum256([]byte(key))
	if _, err := tx.ExecContext(ctx, `INSERT INTO conversations (id,account_id,agent_id,member_id,create_key_hash)
  VALUES ($1,$2,$3,$4,$5)
  ON CONFLICT (account_id,agent_id,member_id,create_key_hash) WHERE create_key_hash IS NOT NULL DO NOTHING`,
		id, accountID, agentID, memberID, hash[:]); err != nil {
		return models.Conversation{}, db.WrapError("insert conversation", err)
	}
	var out models.Conversation
	err := tx.QueryRowContext(ctx, `SELECT id,agent_id,created_at FROM conversations
  WHERE account_id=$1 AND agent_id=$2 AND member_id=$3 AND create_key_hash=$4`, accountID, agentID, memberID, hash[:]).
		Scan(&out.ID, &out.AgentID, &out.CreatedAt)
	return out, db.WrapError("read conversation", err)
}

func (r *Chat) AcceptMessage(ctx context.Context, tx *sql.Tx, in models.AIRequestInput, requireReady bool) (models.AIRequest, error) {
	ready, err := lockChatWrite(ctx, tx, in.AccountID, in.MemberID, in.AgentID, in.ConversationID)
	if err != nil {
		return models.AIRequest{}, err
	}
	return acceptScopedMessage(ctx, tx, in, !requireReady || ready)
}

func acceptScopedMessage(ctx context.Context, tx *sql.Tx, in models.AIRequestInput, ready bool) (models.AIRequest, error) {
	hash, err := aiRequestHash(in)
	if err != nil {
		return models.AIRequest{}, err
	}
	var out models.AIRequest
	if ready {
		out, err = createOrReadAIRequest(ctx, tx, in, hash, true)
	} else {
		out, err = readAIRequest(ctx, tx, in, hash)
		if errors.Is(err, sql.ErrNoRows) {
			return models.AIRequest{}, service.ErrChatNotFound
		}
	}
	if errors.Is(err, ErrAIRequestConflict) {
		return models.AIRequest{}, errors.Join(service.ErrIdempotencyConflict, err)
	}
	return out, err
}

func (r *Chat) GenerationContext(ctx context.Context, accountID, memberID, agentID, conversationID, requestID string) (models.AIRequest, *models.ChatGenerationContext, error) {
	var request models.AIRequest
	var out models.ChatGenerationContext
	var createdAt time.Time
	var ready, messagePending, reserved bool
	var result []byte
	err := r.pool.QueryRowContext(ctx, `SELECT r.id,r.message_id,r.state,r.result,a.active_knowledge_revision,m.question,m.created_at,
    a.status='published' AND a.active_knowledge_revision>0,m.status IN ('accepted','generating'),
    EXISTS (SELECT 1 FROM quota_reservations q WHERE q.account_id=r.account_id AND q.ai_request_id=r.id)
  FROM agents a
  JOIN conversations c ON c.account_id=a.account_id AND c.agent_id=a.id
  JOIN account_members am ON am.account_id=c.account_id AND am.user_id=c.member_id
  JOIN ai_requests r ON r.account_id=c.account_id AND r.agent_id=c.agent_id AND r.conversation_id=c.id AND r.member_id=c.member_id
  JOIN messages m ON m.account_id=r.account_id AND m.agent_id=r.agent_id AND m.conversation_id=r.conversation_id AND m.id=r.message_id
  WHERE a.account_id=$1 AND a.id=$3 AND a.deleted_at IS NULL
    AND c.id=$4 AND c.member_id=$2 AND am.user_id=$2 AND r.id=$5 AND r.operation='test_message'`,
		accountID, memberID, agentID, conversationID, requestID).
		Scan(&request.ID, &request.MessageID, &request.State, &result, &out.KnowledgeRevision, &out.Question, &createdAt, &ready, &messagePending, &reserved)
	if errors.Is(err, sql.ErrNoRows) {
		return models.AIRequest{}, nil, service.ErrChatNotFound
	}
	if err != nil {
		return models.AIRequest{}, nil, db.WrapError("read generation scope", err)
	}
	request.Result = result
	if request.State != "accepted" || reserved {
		return request, nil, nil
	}
	if !messagePending {
		return models.AIRequest{}, nil, service.ErrChatNotFound
	}
	if !ready {
		return request, nil, nil
	}
	err = loadGenerationHistory(ctx, r.pool, accountID, agentID, conversationID, createdAt, request.MessageID, &out)
	return request, &out, err
}

type chatQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadGenerationHistory(ctx context.Context, queryer chatQueryer, accountID, agentID, conversationID string, createdAt time.Time, messageID string, out *models.ChatGenerationContext) error {
	rows, err := queryer.QueryContext(ctx, `SELECT question,answer FROM messages
  WHERE account_id=$1 AND agent_id=$2 AND conversation_id=$3 AND status IN ('completed','no_answer') AND answer IS NOT NULL
    AND (created_at,id)<($4,$5)
  ORDER BY created_at DESC,id DESC LIMIT 5`, accountID, agentID, conversationID, createdAt, messageID)
	if err != nil {
		return db.WrapError("read generation history", err)
	}
	defer func() { _ = rows.Close() }()
	var previous []models.ChatHistoryMessage
	for rows.Next() {
		var question, answer string
		if err := rows.Scan(&question, &answer); err != nil {
			return db.WrapError("read generation history row", err)
		}
		previous = append(previous, models.ChatHistoryMessage{Role: "user", Text: question}, models.ChatHistoryMessage{Role: "assistant", Text: answer})
	}
	if err := rows.Err(); err != nil {
		return db.WrapError("iterate generation history", err)
	}
	out.History = make([]models.ChatHistoryMessage, 0, len(previous))
	for i := len(previous) - 1; i >= 0; i -= 2 {
		out.History = append(out.History, previous[i-1], previous[i])
	}
	return nil
}

func lockChatWrite(ctx context.Context, tx *sql.Tx, accountID, memberID, agentID, conversationID string) (bool, error) {
	var ready bool
	err := tx.QueryRowContext(ctx, `SELECT status='published' AND active_knowledge_revision>0 FROM agents
  WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL FOR SHARE`, accountID, agentID).Scan(&ready)
	if errors.Is(err, sql.ErrNoRows) {
		return false, service.ErrChatNotFound
	}
	if err != nil {
		return false, db.WrapError("check chat agent", err)
	}
	var allowed bool
	err = tx.QueryRowContext(ctx, `SELECT lock_chat_write($1,$2,$3,$4)`,
		accountID, memberID, agentID, nullableString(conversationID)).Scan(&allowed)
	if err != nil {
		return false, db.WrapError("lock chat membership and conversation", err)
	}
	if !allowed {
		return false, service.ErrChatNotFound
	}
	return ready, nil
}

func (r *Chat) ListConversations(ctx context.Context, accountID, memberID, agentID string, limit int, pos *models.ChatPosition) ([]models.Conversation, error) {
	query := `SELECT page.id,a.id,page.created_at
  FROM agents a JOIN account_members m ON m.account_id=a.account_id AND m.user_id=$2
  LEFT JOIN LATERAL (
   SELECT c.id,c.created_at FROM conversations c
   WHERE c.account_id=a.account_id AND c.agent_id=a.id AND c.member_id=m.user_id`
	args := []any{accountID, memberID, agentID, limit}
	if pos != nil {
		query += ` AND (c.created_at,c.id)<($5,$6)`
		args = append(args, pos.CreatedAt, pos.ID)
	}
	query += ` ORDER BY c.created_at DESC,c.id DESC LIMIT $4
  ) page ON true
  WHERE a.account_id=$1 AND a.id=$3 AND a.deleted_at IS NULL
  ORDER BY page.created_at DESC,page.id DESC`
	rows, err := r.pool.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, db.WrapError("list conversations", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]models.Conversation, 0)
	found := false
	for rows.Next() {
		found = true
		var item models.Conversation
		var id sql.NullString
		var createdAt sql.NullTime
		if err := rows.Scan(&id, &item.AgentID, &createdAt); err != nil {
			return nil, db.WrapError("read conversation page", err)
		}
		if id.Valid {
			item.ID, item.CreatedAt = id.String, createdAt.Time
			out = append(out, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, db.WrapError("iterate conversations", err)
	}
	if !found {
		return nil, service.ErrChatNotFound
	}
	return out, nil
}

func (r *Chat) ListMessages(ctx context.Context, accountID, memberID, conversationID string, limit int, pos *models.ChatPosition) ([]models.Message, error) {
	query := `SELECT page.id,c.id,page.status,page.question,page.answer,page.created_at
  FROM conversations c
  JOIN agents a ON a.account_id=c.account_id AND a.id=c.agent_id AND a.deleted_at IS NULL
  JOIN account_members m ON m.account_id=c.account_id AND m.user_id=c.member_id
  LEFT JOIN LATERAL (
   SELECT msg.id,msg.status,msg.question,msg.answer,msg.created_at FROM messages msg
   WHERE msg.account_id=c.account_id AND msg.agent_id=c.agent_id AND msg.conversation_id=c.id`
	args := []any{accountID, memberID, conversationID, limit}
	if pos != nil {
		query += ` AND (msg.created_at,msg.id)<($5,$6)`
		args = append(args, pos.CreatedAt, pos.ID)
	}
	query += ` ORDER BY msg.created_at DESC,msg.id DESC LIMIT $4
  ) page ON true
  WHERE c.account_id=$1 AND c.member_id=$2 AND c.id=$3
  ORDER BY page.created_at DESC,page.id DESC`
	rows, err := r.pool.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, db.WrapError("list messages", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]models.Message, 0)
	found := false
	for rows.Next() {
		found = true
		var item models.Message
		var id, status, question sql.NullString
		var createdAt sql.NullTime
		if err := rows.Scan(&id, &item.ConversationID, &status, &question, &item.Answer, &createdAt); err != nil {
			return nil, db.WrapError("read message page", err)
		}
		if id.Valid {
			item.ID, item.Status, item.Question, item.CreatedAt = id.String, status.String, question.String, createdAt.Time
			out = append(out, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, db.WrapError("iterate messages", err)
	}
	if !found {
		return nil, service.ErrChatNotFound
	}
	return out, nil
}
