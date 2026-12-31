package service

import (
	"context"

	"faqbot/backend/internal/models"
)

type PlatformStore interface {
	Permissions(context.Context, string) (models.PlatformPermissions, error)
	Inbox(context.Context, string, models.PlatformQuery) ([]models.PlatformItem, error)
}

type Platform struct {
	Store     PlatformStore
	CursorKey []byte
}

func (p Platform) Permissions(ctx context.Context, s Scope) (models.PlatformPermissions, error) {
	if err := s.authorizeMember(); err != nil {
		return models.PlatformPermissions{}, err
	}
	return p.Store.Permissions(ctx, s.actorID)
}

func (p Platform) Inbox(ctx context.Context, s Scope, q models.PlatformQuery, cursor string) (models.PlatformPage, error) {
	var page models.PlatformPage
	if err := s.authorizeMember(); err != nil {
		return page, err
	}
	domain := "platform-packages:"
	valid := oneOf(q.Status, "", "approved", "rejected", "cancelled", "pending")
	if q.Support {
		domain = "platform-support:"
		valid = oneOf(q.Status, "", "open", "in_progress", "resolved", "closed")
	}
	if !valid || q.ID != "" && !auditUUID.MatchString(q.ID) {
		return page, ErrInvalidAgent
	}
	domain += q.Status + ":" + q.ID
	pos, ok := decodeAccountCursor(p.CursorKey, domain, s.actorID, q.Limit, cursor)
	if !ok {
		return page, ErrInvalidAgent
	}
	q.AfterID, q.AfterTime = pos.ID, pos.CreatedAt
	items, err := p.Store.Inbox(ctx, s.actorID, q)
	if err != nil {
		return page, err
	}
	if len(items) > q.Limit {
		items = items[:q.Limit]
		last := items[q.Limit-1]
		pos.ID, pos.CreatedAt = last.ID, last.CreatedAt.UTC()
		page.Next, err = encodeSignedCursor(p.CursorKey, domain, pos)
	}
	page.Items = items
	return page, err
}
