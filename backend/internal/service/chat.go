package service

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

var (
	ErrInvalidChat       = errors.New("invalid chat request")
	ErrChatAIUnavailable = errors.New("chat generation unavailable")
	ErrChatNotFound      = errors.New("chat resource not found")
)

type ChatStore interface {
	CreateConversation(context.Context, *sql.Tx, string, string, string, string, string) (models.Conversation, error)
	AcceptMessage(context.Context, *sql.Tx, models.AIRequestInput, bool) (models.AIRequest, error)
	GenerationContext(context.Context, string, string, string, string, string) (models.AIRequest, *models.ChatGenerationContext, error)
	AcceptWidgetMessage(context.Context, *sql.Tx, models.VerifiedWidgetSession, models.AIRequestInput, bool) (models.AIRequest, error)
	WidgetGenerationContext(context.Context, *sql.Tx, models.VerifiedWidgetSession, string) (models.AIRequest, *models.ChatGenerationContext, error)
	ListWidgetMessages(context.Context, *sql.Tx, models.VerifiedWidgetSession, int, *models.ChatPosition) ([]models.Message, error)
	ListConversations(context.Context, string, string, string, int, *models.ChatPosition) ([]models.Conversation, error)
	ListMessages(context.Context, string, string, string, int, *models.ChatPosition) ([]models.Message, error)
}

type Chat struct {
	pool      *sql.DB
	store     ChatStore
	cursorKey []byte
	runtime   *ChatRuntime
}

type ChatRuntime struct {
	Generation *Generation
	Timeout    time.Duration
	Generate   func(context.Context, string, string, string, string, models.ChatGenerationContext) (*models.GeneratedAnswer, error)
}

func NewChat(pool *sql.DB, store ChatStore, cursorKey []byte, runtime ...ChatRuntime) *Chat {
	c := &Chat{pool: pool, store: store, cursorKey: append([]byte(nil), cursorKey...)}
	if len(runtime) > 0 {
		c.runtime = &runtime[0]
	}
	return c
}

func (c *Chat) generationEnabled() bool {
	return c.runtime != nil && c.runtime.Generation != nil && c.runtime.Generate != nil
}

func (c *Chat) GenerateMessage(ctx context.Context, s Scope, agentID, conversationID string, request models.AIRequest) (models.AIRequest, bool, error) {
	if !c.generationEnabled() {
		return request, false, nil
	}
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return models.AIRequest{}, true, err
	}
	request, input, err := c.store.GenerationContext(ctx, s.accountID, s.actorID, agentID, conversationID, request.ID)
	if err != nil || input == nil {
		return request, true, err
	}
	return c.executeGeneration(ctx, s.accountID, agentID, conversationID, request, *input)
}

func (c *Chat) executeGeneration(ctx context.Context, accountID, agentID, conversationID string, request models.AIRequest, input models.ChatGenerationContext) (models.AIRequest, bool, error) {
	result, err := c.runtime.Generation.Execute(ctx, accountID, request.ID, c.runtime.Timeout, func(ctx context.Context) (*models.GeneratedAnswer, error) {
		return c.runtime.Generate(ctx, request.ID, accountID, agentID, conversationID, input)
	})
	if result.ID != "" {
		request = result
	}
	return request, true, err
}

func (c *Chat) CreateConversation(ctx context.Context, s Scope, agent, key string) (models.Conversation, error) {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return models.Conversation{}, err
	}
	if !auditUUID.MatchString(agent) {
		return models.Conversation{}, ErrChatNotFound
	}
	if !validIdempotencyKey(key) {
		return models.Conversation{}, ErrInvalidChat
	}
	var out models.Conversation
	err := c.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = c.store.CreateConversation(ctx, tx, s.accountID, s.actorID, agent, newUUID(), key)
		return err
	})
	if err != nil {
		return models.Conversation{}, err
	}
	return out, nil
}

func (c *Chat) AcceptMessage(ctx context.Context, s Scope, agent, key, conversation, message string) (models.AIRequest, error) {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return models.AIRequest{}, err
	}
	if !auditUUID.MatchString(agent) || !auditUUID.MatchString(conversation) {
		return models.AIRequest{}, ErrChatNotFound
	}
	if !validIdempotencyKey(key) || !validChatMessage(message) {
		return models.AIRequest{}, ErrInvalidChat
	}
	in := models.AIRequestInput{
		ID: newUUID(), AccountID: s.accountID, AgentID: agent, MemberID: s.actorID, Operation: "test_message",
		IdempotencyKey: key, ConversationID: conversation, MessageID: newUUID(), Message: message,
	}
	var out models.AIRequest
	err := c.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = c.store.AcceptMessage(ctx, tx, in, c.generationEnabled())
		return err
	})
	if err != nil {
		return models.AIRequest{}, err
	}
	return out, nil
}

func validChatMessage(message string) bool {
	const maxRunes = 4000
	return utf8.ValidString(message) && !strings.ContainsRune(message, 0) &&
		strings.TrimSpace(message) != "" && utf8.RuneCountInString(message) <= maxRunes
}

func (c *Chat) write(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	return db.WithTx(ctx, c.pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return db.WrapError("set chat isolation", err)
		}
		return fn(ctx, tx)
	})
}

func (c *Chat) ListConversations(ctx context.Context, s Scope, agent string, limit int, cursor string) ([]models.Conversation, *string, error) {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return nil, nil, err
	}
	page := chatCursor{Account: s.accountID, Member: s.actorID, Resource: "conversations", Parent: agent}
	pos, err := c.position(page, limit, cursor)
	if err != nil {
		return nil, nil, err
	}
	items, err := c.store.ListConversations(ctx, s.accountID, s.actorID, agent, limit+1, pos)
	if err != nil || len(items) <= limit {
		return items, nil, err
	}
	last := items[limit-1]
	page.Position = models.ChatPosition{ID: last.ID, CreatedAt: last.CreatedAt}
	next, err := c.encodeCursor(page)
	return items[:limit], next, err
}

func (c *Chat) ListMessages(ctx context.Context, s Scope, conversation string, limit int, cursor string) ([]models.Message, *string, error) {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return nil, nil, err
	}
	page := chatCursor{Account: s.accountID, Member: s.actorID, Resource: "messages", Parent: conversation}
	pos, err := c.position(page, limit, cursor)
	if err != nil {
		return nil, nil, err
	}
	items, err := c.store.ListMessages(ctx, s.accountID, s.actorID, conversation, limit+1, pos)
	return c.messagePage(page, limit, items, err)
}

func (c *Chat) messagePage(page chatCursor, limit int, items []models.Message, err error) ([]models.Message, *string, error) {
	if err != nil || len(items) <= limit {
		return items, nil, err
	}
	last := items[limit-1]
	page.Position = models.ChatPosition{ID: last.ID, CreatedAt: last.CreatedAt}
	next, err := c.encodeCursor(page)
	return items[:limit], next, err
}

type chatCursor struct {
	Account  string              `json:"account"`
	Member   string              `json:"member"`
	Resource string              `json:"resource"`
	Parent   string              `json:"parent"`
	Position models.ChatPosition `json:"position"`
}

func (c *Chat) position(page chatCursor, limit int, cursor string) (*models.ChatPosition, error) {
	if !auditUUID.MatchString(page.Parent) {
		return nil, ErrChatNotFound
	}
	if limit < 1 || limit > 100 || len(cursor) > 512 {
		return nil, ErrInvalidChat
	}
	if cursor == "" {
		return nil, nil
	}
	var saved chatCursor
	if !decodeSignedCursor(c.cursorKey, "chat-history-v1", cursor, &saved) || saved.Account != page.Account || saved.Member != page.Member || saved.Resource != page.Resource ||
		saved.Parent != page.Parent || !auditUUID.MatchString(saved.Position.ID) || saved.Position.CreatedAt.IsZero() {
		return nil, ErrInvalidChat
	}
	return &saved.Position, nil
}

func (c *Chat) encodeCursor(page chatCursor) (*string, error) {
	return encodeSignedCursor(c.cursorKey, "chat-history-v1", page)
}
