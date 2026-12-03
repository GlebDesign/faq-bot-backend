package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

var (
	ErrInvalidSupport       = errors.New("invalid support request")
	ErrSupportNotFound      = errors.New("support resource not found")
	ErrSupportStateConflict = errors.New("support ticket state conflict")
)

type SupportStore interface {
	List(context.Context, string, int, string, time.Time) ([]models.SupportTicket, error)
	Get(context.Context, string, string) (models.SupportTicket, error)
	Create(context.Context, *sql.Tx, string, string, string, string, []byte, models.SupportTicketCreate) (models.SupportMutation, error)
	ChangeStatus(context.Context, *sql.Tx, string, string, string, string, []byte, string) (models.SupportMutation, error)
}

type Support struct {
	pool      *sql.DB
	store     SupportStore
	audit     AuditWriter
	cursorKey []byte
}

func NewSupport(pool *sql.DB, store SupportStore, audit AuditWriter, cursorKey []byte) *Support {
	return &Support{pool: pool, store: store, audit: audit, cursorKey: append([]byte(nil), cursorKey...)}
}

const supportCursorDomain = "support-tickets-v1"

type supportCursor struct {
	AccountID string    `json:"account"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Support) List(ctx context.Context, scope Scope, limit int, cursor string) ([]models.SupportTicket, *string, error) {
	if err := scope.authorizeMember(); err != nil {
		return nil, nil, err
	}
	if limit < 1 || limit > 100 || len(cursor) > 512 || strings.ContainsAny(cursor, "\r\n") {
		return nil, nil, ErrInvalidSupport
	}
	pos := supportCursor{AccountID: scope.accountID}
	if cursor != "" && (!decodeSignedCursor(s.cursorKey, supportCursorDomain, cursor, &pos) ||
		pos.AccountID != scope.accountID || !auditUUID.MatchString(pos.ID) || pos.CreatedAt.IsZero()) {
		return nil, nil, ErrInvalidSupport
	}
	items, err := s.store.List(ctx, scope.accountID, limit+1, pos.ID, pos.CreatedAt)
	if err != nil || len(items) <= limit {
		return items, nil, err
	}
	last := items[limit-1]
	pos.ID, pos.CreatedAt = last.ID, last.CreatedAt.UTC()
	next, err := encodeSignedCursor(s.cursorKey, supportCursorDomain, pos)
	return items[:limit], next, err
}

func (s *Support) Get(ctx context.Context, scope Scope, id string) (models.SupportTicket, error) {
	if err := scope.authorizeMember(); err != nil {
		return models.SupportTicket{}, err
	}
	if !auditUUID.MatchString(id) {
		return models.SupportTicket{}, ErrSupportNotFound
	}
	return s.store.Get(ctx, scope.accountID, id)
}

func (s *Support) Create(ctx context.Context, scope Scope, key, requestID string, in models.SupportTicketCreate) (models.SupportTicket, error) {
	if err := scope.authorizeMember(); err != nil {
		return models.SupportTicket{}, err
	}
	if !validIdempotencyKey(key) || !oneOf(in.Category, "technical", "integration", "partner", "client_hosted", "other") ||
		in.Description == "" || !utf8.ValidString(in.Description) || strings.ContainsRune(in.Description, 0) || utf8.RuneCountInString(in.Description) > 5000 {
		return models.SupportTicket{}, ErrInvalidSupport
	}
	hash := sha256.Sum256([]byte(key))
	operation := newUUID()
	var out models.SupportTicket
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return db.WrapError("set support mutation isolation", err)
		}
		result, err := s.store.Create(ctx, tx, scope.accountID, scope.actorID, newUUID(), operation, hash[:], in)
		out = result.Ticket
		if err != nil || result.Replayed {
			return err
		}
		return s.writeAudit(ctx, tx, scope.actorID, "user", "support.ticket_created", operation, requestID, result)
	})
	return out, err
}

func (s *Support) ChangeStatus(ctx context.Context, scope Scope, id, key, requestID, status string) (models.SupportTicket, error) {
	if err := scope.authorizeMember(); err != nil {
		return models.SupportTicket{}, err
	}
	if !auditUUID.MatchString(id) {
		id = ""
	}
	var keyHash []byte
	if validIdempotencyKey(key) {
		hash := sha256.Sum256([]byte(key))
		keyHash = hash[:]
	}
	operation := newUUID()
	var out models.SupportTicket
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return db.WrapError("set support mutation isolation", err)
		}
		result, err := s.store.ChangeStatus(ctx, tx, scope.accountID, scope.actorID, id, operation, keyHash, status)
		out = result.Ticket
		if err != nil || result.Replayed {
			return err
		}
		return s.writeAudit(ctx, tx, scope.actorID, "platform_admin", "support.ticket_status_changed", operation, requestID, result)
	})
	return out, err
}

func (s *Support) writeAudit(ctx context.Context, tx *sql.Tx, actorID, actorType, action, operation, requestID string, result models.SupportMutation) error {
	ticket := result.Ticket
	metadata := map[string]any{"new_status": ticket.Status}
	if result.OldStatus != "" {
		metadata["old_status"] = result.OldStatus
	}
	return s.audit.WriteInTx(ctx, tx, models.AuditActor{Type: actorType, ID: actorID}, models.AuditEvent{
		OperationID: operation, Scope: "tenant", AccountID: result.AccountID, Action: action,
		EntityType: "support", EntityID: ticket.ID, Outcome: "success",
		OccurredAt: ticket.History[len(ticket.History)-1].ChangedAt.UTC(),
		RequestID:  requestID, SourceService: "go-api", Metadata: metadata,
	})
}
