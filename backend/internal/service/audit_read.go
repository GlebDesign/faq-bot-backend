package service

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

var (
	ErrInvalidAuditRead   = errors.New("invalid audit read request")
	ErrAuditEventNotFound = errors.New("audit event not found")
)

const auditReadCursorDomain = "audit-events-v1"

type auditReadCursor struct {
	AccountID  string    `json:"account"`
	ID         string    `json:"id"`
	RecordedAt time.Time `json:"recorded_at"`
}

type AuditReadStore interface {
	List(context.Context, string, int, string, time.Time) ([]models.AuditEntry, error)
	Get(context.Context, string, string) (models.AuditEntry, error)
}

type AuditRead struct {
	pool      *sql.DB
	store     AuditReadStore
	audit     AuditWriter
	cursorKey []byte
}

func NewAuditRead(pool *sql.DB, store AuditReadStore, audit AuditWriter, cursorKey []byte) *AuditRead {
	return &AuditRead{pool: pool, store: store, audit: audit, cursorKey: append([]byte(nil), cursorKey...)}
}

func (a *AuditRead) List(ctx context.Context, scope Scope, limit int, cursor string) ([]models.AuditEntry, *string, error) {
	if err := a.authorize(ctx, scope); err != nil {
		return nil, nil, err
	}
	if limit < 1 || limit > 100 || len(cursor) > 512 || strings.ContainsAny(cursor, "\r\n") {
		return nil, nil, ErrInvalidAuditRead
	}
	var pos auditReadCursor
	if cursor != "" && (!decodeSignedCursor(a.cursorKey, auditReadCursorDomain, cursor, &pos) ||
		pos.AccountID != scope.AccountID() || !auditUUID.MatchString(pos.ID) || pos.RecordedAt.IsZero()) {
		return nil, nil, ErrInvalidAuditRead
	}

	entries, err := a.store.List(ctx, scope.AccountID(), limit+1, pos.ID, pos.RecordedAt)
	if err != nil || len(entries) <= limit {
		return entries, nil, err
	}
	last := entries[limit-1]
	next, err := encodeSignedCursor(a.cursorKey, auditReadCursorDomain, auditReadCursor{
		AccountID: scope.AccountID(), ID: last.ID, RecordedAt: last.RecordedAt.UTC(),
	})
	return entries[:limit], next, err
}

func (a *AuditRead) Get(ctx context.Context, scope Scope, id string, hasQuery bool) (models.AuditEntry, error) {
	if err := a.authorize(ctx, scope); err != nil {
		return models.AuditEntry{}, err
	}
	if hasQuery {
		return models.AuditEntry{}, ErrInvalidAuditRead
	}
	if !auditUUID.MatchString(id) {
		return models.AuditEntry{}, ErrAuditEventNotFound
	}
	return a.store.Get(ctx, scope.AccountID(), id)
}

func (a *AuditRead) authorize(ctx context.Context, scope Scope) error {
	if err := scope.authorizeMember(); err != nil {
		return err
	}
	if scope.CanReadAudit() {
		return nil
	}
	err := db.WithTx(ctx, a.pool, func(ctx context.Context, tx *sql.Tx) error {
		return a.audit.WriteInTx(ctx, tx, models.AuditActor{Type: "user", ID: scope.ActorID()}, models.AuditEvent{
			OperationID: newUUID(), Scope: "tenant", AccountID: scope.AccountID(), Action: "audit.access_denied",
			EntityType: "audit", Outcome: "denied", OccurredAt: time.Now().UTC(), SourceService: "go-api",
			Metadata: map[string]any{"denial_code": "forbidden"},
		})
	})
	if err != nil {
		return err
	}
	return ErrForbidden
}
