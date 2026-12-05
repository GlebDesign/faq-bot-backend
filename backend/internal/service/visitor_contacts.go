package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

var (
	ErrInvalidVisitorContact  = errors.New("invalid visitor contact request")
	ErrVisitorContactNotFound = errors.New("visitor contact resource not found")
	ErrVisitorContactConflict = errors.New("visitor contact request conflict")
	ErrContactConsentRequired = errors.New("active visitor contact consent required")
	ErrVisitorContactLimit    = errors.New("visitor contact limit reached")
)

type VisitorContactStore interface {
	List(context.Context, string, int, string, time.Time) ([]models.VisitorContact, error)
	Get(context.Context, string, string) (models.VisitorContact, error)
	Create(context.Context, *sql.Tx, models.VerifiedWidgetSession, string, []byte, []byte, models.VisitorContactCreate) (string, error)
	ChangeStatus(context.Context, *sql.Tx, string, string, string, []byte, string) (models.VisitorContactMutation, error)
}

type VisitorContacts struct {
	pool       *sql.DB
	store      VisitorContactStore
	audit      AuditWriter
	signingKey []byte
}

func NewVisitorContacts(pool *sql.DB, store VisitorContactStore, audit AuditWriter, signingKey []byte) *VisitorContacts {
	return &VisitorContacts{pool: pool, store: store, audit: audit, signingKey: append([]byte(nil), signingKey...)}
}

const visitorContactCursorDomain = "visitor-contact-requests-v1"

type visitorContactCursor struct {
	AccountID string    `json:"account"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *VisitorContacts) List(ctx context.Context, scope Scope, limit int, cursor string) ([]models.VisitorContact, *string, error) {
	if err := scope.authorizeMember(); err != nil {
		return nil, nil, err
	}
	if limit < 1 || limit > 100 || len(cursor) > 512 || strings.ContainsAny(cursor, "\r\n") {
		return nil, nil, ErrInvalidVisitorContact
	}
	pos := visitorContactCursor{AccountID: scope.accountID}
	if cursor != "" && (!decodeSignedCursor(s.signingKey, visitorContactCursorDomain, cursor, &pos) ||
		pos.AccountID != scope.accountID || !auditUUID.MatchString(pos.ID) || pos.CreatedAt.IsZero()) {
		return nil, nil, ErrInvalidVisitorContact
	}
	items, err := s.store.List(ctx, scope.accountID, limit+1, pos.ID, pos.CreatedAt)
	if err != nil || len(items) <= limit {
		return items, nil, err
	}
	last := items[limit-1]
	pos.ID, pos.CreatedAt = last.ID, last.CreatedAt.UTC()
	next, err := encodeSignedCursor(s.signingKey, visitorContactCursorDomain, pos)
	return items[:limit], next, err
}

func (s *VisitorContacts) Get(ctx context.Context, scope Scope, id string) (models.VisitorContact, error) {
	if err := scope.authorizeMember(); err != nil {
		return models.VisitorContact{}, err
	}
	if !auditUUID.MatchString(id) {
		return models.VisitorContact{}, ErrVisitorContactNotFound
	}
	return s.store.Get(ctx, scope.accountID, id)
}

func (s *VisitorContacts) Create(ctx context.Context, session models.VerifiedWidgetSession, conversationID, key string, in models.VisitorContactCreate) (string, error) {
	if !auditUUID.MatchString(session.AccountID) || !auditUUID.MatchString(session.AgentID) ||
		!auditUUID.MatchString(session.ConversationID) || strings.TrimSpace(session.VisitorID) == "" ||
		strings.ContainsRune(session.VisitorID, 0) || !utf8.ValidString(session.VisitorID) ||
		!validContactConsentVersion(session.ConsentVersion) {
		return "", ErrUnauthorized
	}
	if conversationID != session.ConversationID || !auditUUID.MatchString(in.MessageID) {
		return "", ErrVisitorContactNotFound
	}
	if !validIdempotencyKey(key) || !in.Consent || len(in.Contact) > 254 ||
		!visitorEmail.MatchString(in.Contact) || !validContactConsentVersion(in.ConsentVersion) {
		return "", ErrInvalidVisitorContact
	}
	if len(s.signingKey) < 32 {
		return "", errors.New("visitor contact signing key unavailable")
	}
	payload, err := json.Marshal(in)
	if err != nil {
		return "", fmt.Errorf("encode visitor contact payload: %w", err)
	}
	scope := session.AccountID + ":" + session.AgentID + ":" + session.VisitorID
	mac := hmac.New(sha256.New, s.signingKey)
	_, _ = mac.Write([]byte("visitor-contact-create-v1\x00" + scope + "\x00" + key + "\x00"))
	_, _ = mac.Write(payload)
	keyHash := sha256.Sum256([]byte(key))
	var id string
	err = db.WithTx(ctx, s.pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return db.WrapError("set visitor contact transaction isolation", err)
		}
		id, err = s.store.Create(ctx, tx, session, newUUID(), keyHash[:], mac.Sum(nil), in)
		return err
	})
	return id, err
}

var visitorEmail = regexp.MustCompile(`^[A-Za-z0-9_+%-]+(\.[A-Za-z0-9_+%-]+)*@[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)+$`)

func validContactConsentVersion(version string) bool {
	return version != "" && utf8.ValidString(version) && !strings.ContainsRune(version, 0) && utf8.RuneCountInString(version) <= 80
}

func (s *VisitorContacts) ChangeStatus(ctx context.Context, scope Scope, id, key, status string) (models.VisitorContact, error) {
	if err := scope.authorizeMember(); err != nil {
		return models.VisitorContact{}, err
	}
	if !auditUUID.MatchString(id) {
		return models.VisitorContact{}, ErrVisitorContactNotFound
	}
	var keyHash []byte
	if validIdempotencyKey(key) {
		hash := sha256.Sum256([]byte(key))
		keyHash = hash[:]
	}
	var out models.VisitorContact
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return db.WrapError("set visitor contact transaction isolation", err)
		}
		result, err := s.store.ChangeStatus(ctx, tx, scope.accountID, scope.actorID, id, keyHash, status)
		out = result.Request
		if err != nil || result.OldStatus == "" {
			return err
		}
		operation := newUUID()
		return s.audit.WriteInTx(ctx, tx, models.AuditActor{Type: "user", ID: scope.actorID}, models.AuditEvent{
			OperationID: operation, Scope: "tenant", AccountID: scope.accountID, Action: "contact_request.status_changed",
			EntityType: "contact_request", EntityID: id, Outcome: "success",
			OccurredAt: result.ChangedAt.UTC(), RequestID: operation, SourceService: "go-api",
			Metadata: map[string]any{"old_status": result.OldStatus, "new_status": status},
		})
	})
	return out, err
}
