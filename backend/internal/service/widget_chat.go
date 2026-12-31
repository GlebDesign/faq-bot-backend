package service

import (
	"context"
	"database/sql"
	"errors"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

func (c *Chat) SendWidgetMessage(ctx context.Context, session models.VerifiedWidgetSession, key, conversation, message string) (models.AIRequest, error) {
	if conversation != session.ConversationID {
		return models.AIRequest{}, ErrChatNotFound
	}
	if !validIdempotencyKey(key) || !validChatMessage(message) {
		return models.AIRequest{}, ErrInvalidChat
	}
	allowCreate := c.generationEnabled()
	in := models.AIRequestInput{
		ID: newUUID(), AccountID: session.AccountID, AgentID: session.AgentID, VisitorID: session.VisitorID, Operation: "widget_message",
		IdempotencyKey: key, ConversationID: session.ConversationID, MessageID: newUUID(), Message: message,
	}
	var request models.AIRequest
	var input *models.ChatGenerationContext
	err := db.WithReadCommitted(ctx, c.pool, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		request, err = c.store.AcceptWidgetMessage(ctx, tx, session, in, allowCreate)
		if err != nil || !allowCreate || request.State != "accepted" {
			return err
		}
		request, input, err = c.store.WidgetGenerationContext(ctx, tx, session, request.ID)
		return err
	})
	if !allowCreate && errors.Is(err, ErrChatNotFound) {
		return request, ErrChatAIUnavailable
	}
	if err != nil || input == nil {
		return request, err
	}
	return c.executeGeneration(ctx, session.AccountID, session.AgentID, session.ConversationID, request, *input)
}

func (c *Chat) ListWidgetMessages(ctx context.Context, session models.VerifiedWidgetSession, limit int, cursor string) ([]models.Message, *string, error) {
	page := chatCursor{Account: session.AccountID, Member: session.VisitorID, Resource: "widget-messages", Parent: session.ConversationID}
	pos, err := c.position(page, limit, cursor)
	if err != nil {
		return nil, nil, err
	}
	var items []models.Message
	err = db.WithReadCommitted(ctx, c.pool, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		items, err = c.store.ListWidgetMessages(ctx, tx, session, limit+1, pos)
		return err
	})
	return c.messagePage(page, limit, items, err)
}
