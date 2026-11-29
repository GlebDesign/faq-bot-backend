package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"regexp"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

var (
	ErrInvalidPackage       = errors.New("invalid package request")
	ErrPackageNotFound      = errors.New("package resource not found")
	ErrPackageStateConflict = errors.New("package request state conflict")
)

type PackageStore interface {
	Catalog(context.Context, int, string) ([]models.Package, error)
	List(context.Context, string, int, string, time.Time) ([]models.PackageRequest, error)
	Get(context.Context, *sql.Tx, string, string) (models.PackageRequest, error)
	Create(context.Context, *sql.Tx, string, string, string, string, []byte) (models.PackageRequest, bool, error)
	Cancel(context.Context, *sql.Tx, string, string, string) (models.PackageRequest, *time.Time, error)
	Decide(context.Context, *sql.Tx, string, string, string, string, []byte, models.PackageDecision) (models.PackageRequest, string, time.Time, bool, error)
}

type PackageQuota interface {
	Balance(context.Context, string) (models.QuotaBalance, error)
}

type Packages struct {
	pool      *sql.DB
	store     PackageStore
	quota     PackageQuota
	audit     AuditWriter
	cursorKey []byte
}

func NewPackages(pool *sql.DB, store PackageStore, quota PackageQuota, audit AuditWriter, cursorKey []byte) *Packages {
	return &Packages{pool: pool, store: store, quota: quota, audit: audit, cursorKey: append([]byte(nil), cursorKey...)}
}

func (p *Packages) Catalog(ctx context.Context, s Scope, limit int, cursor string) ([]models.Package, *string, error) {
	if err := s.authorizeMember(); err != nil {
		return nil, nil, err
	}
	pos, err := p.position(s.accountID, packageCatalogCursor, limit, cursor)
	if err != nil {
		return nil, nil, err
	}
	items, err := p.store.Catalog(ctx, limit+1, pos.ID)
	if err != nil || len(items) <= limit {
		return items, nil, err
	}
	pos.ID = items[limit-1].ID
	next, err := encodeSignedCursor(p.cursorKey, packageCatalogCursor, pos)
	return items[:limit], next, err
}

func (p *Packages) Balance(ctx context.Context, s Scope) (models.QuotaBalance, error) {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return models.QuotaBalance{}, err
	}
	return p.quota.Balance(ctx, s.accountID)
}

func (p *Packages) List(ctx context.Context, s Scope, limit int, cursor string) ([]models.PackageRequest, *string, error) {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return nil, nil, err
	}
	pos, err := p.position(s.accountID, packageRequestCursor, limit, cursor)
	if err != nil {
		return nil, nil, err
	}
	items, err := p.store.List(ctx, s.accountID, limit+1, pos.ID, pos.CreatedAt)
	if err != nil || len(items) <= limit {
		return items, nil, err
	}
	last := items[limit-1]
	pos.ID, pos.CreatedAt = last.ID, last.CreatedAt.UTC()
	next, err := encodeSignedCursor(p.cursorKey, packageRequestCursor, pos)
	return items[:limit], next, err
}

const (
	packageCatalogCursor = "packages-v1"
	packageRequestCursor = "package-requests-v1"
)

type packageCursor struct {
	AccountID string    `json:"account"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

func (p *Packages) position(accountID, domain string, limit int, cursor string) (packageCursor, error) {
	if limit < 1 || limit > 100 || len(cursor) > 512 {
		return packageCursor{}, ErrInvalidPackage
	}
	if cursor == "" {
		return packageCursor{AccountID: accountID}, nil
	}
	var pos packageCursor
	if !decodeSignedCursor(p.cursorKey, domain, cursor, &pos) || pos.AccountID != accountID ||
		!auditUUID.MatchString(pos.ID) || (domain == packageRequestCursor && pos.CreatedAt.IsZero()) {
		return packageCursor{}, ErrInvalidPackage
	}
	return pos, nil
}

func (p *Packages) Get(ctx context.Context, s Scope, id string) (models.PackageRequest, error) {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return models.PackageRequest{}, err
	}
	if !auditUUID.MatchString(id) {
		return models.PackageRequest{}, ErrPackageNotFound
	}
	return p.store.Get(ctx, nil, s.accountID, id)
}

func (p *Packages) Create(ctx context.Context, s Scope, packageID, key, requestID string) (models.PackageRequest, error) {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return models.PackageRequest{}, err
	}
	if !validIdempotencyKey(key) || !auditUUID.MatchString(packageID) {
		return models.PackageRequest{}, ErrInvalidPackage
	}
	hash := sha256.Sum256([]byte(key))
	var out models.PackageRequest
	err := db.WithTx(ctx, p.pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return db.WrapError("set package request isolation", err)
		}
		item, created, err := p.store.Create(ctx, tx, s.accountID, s.actorID, newUUID(), packageID, hash[:])
		out = item
		if err != nil || !created {
			return err
		}
		return p.writeAudit(ctx, tx, s, item, "package.requested", "pending", requestID, item.CreatedAt)
	})
	return out, err
}

func (p *Packages) Cancel(ctx context.Context, s Scope, id, requestID string) (models.PackageRequest, error) {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return models.PackageRequest{}, err
	}
	if !auditUUID.MatchString(id) {
		return models.PackageRequest{}, ErrPackageNotFound
	}
	var out models.PackageRequest
	err := db.WithTx(ctx, p.pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return db.WrapError("set package cancellation isolation", err)
		}
		item, cancelledAt, err := p.store.Cancel(ctx, tx, s.accountID, s.actorID, id)
		out = item
		if err != nil || cancelledAt == nil {
			return err
		}
		return p.writeAudit(ctx, tx, s, item, "package.request_cancelled", "success", requestID, *cancelledAt)
	})
	return out, err
}

var packageOrderID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)

func validPackageDecision(in models.PackageDecision) bool {
	switch in.Status {
	case "rejected":
		return oneOf(in.Reason, "order_unconfirmed", "invalid_request", "duplicate_request") &&
			in.BasisKind == "" && in.BasisReference == "" && in.ServiceCode == ""
	case "approved":
		if in.Reason != "" {
			return false
		}
		switch in.BasisKind {
		case "external_order":
			return packageOrderID.MatchString(in.BasisReference) && in.ServiceCode == ""
		case "manual_grant":
			return auditUUID.MatchString(in.BasisReference) && oneOf(in.ServiceCode, "demo", "support", "correction")
		}
	}
	return false
}

func (p *Packages) Decide(ctx context.Context, s Scope, id, key, requestID string, in models.PackageDecision) (models.PackageRequest, bool, error) {
	if err := s.authorizeMember(); err != nil {
		return models.PackageRequest{}, false, err
	}
	if !auditUUID.MatchString(id) {
		id = ""
	}
	var keyHash []byte
	if validIdempotencyKey(key) && validPackageDecision(in) {
		hash := sha256.Sum256([]byte(key))
		keyHash = hash[:]
	} else {
		in = models.PackageDecision{}
	}
	var out models.PackageRequest
	var replayed bool
	err := db.WithTx(ctx, p.pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return db.WrapError("set package decision isolation", err)
		}
		item, accountID, decidedAt, replay, err := p.store.Decide(ctx, tx, id, s.actorID, s.accountID, newUUID(), keyHash, in)
		out, replayed = item, replay
		if err != nil || replay {
			return err
		}
		action, outcome := "package.request_rejected", "denied"
		if item.Status == "approved" {
			action, outcome = "package.request_approved", "success"
		}
		metadata := map[string]any{"package_id": item.PackageID, "old_status": "pending", "new_status": item.Status}
		if accountID != s.accountID {
			metadata["actor_account_id"] = s.accountID
		}
		return p.audit.WriteInTx(ctx, tx, models.AuditActor{Type: "platform_admin", ID: s.actorID}, models.AuditEvent{
			OperationID: item.ID, Scope: "tenant", AccountID: accountID, Action: action,
			EntityType: "package", EntityID: item.ID, Outcome: outcome, OccurredAt: decidedAt.UTC(),
			RequestID: requestID, SourceService: "go-api", Metadata: metadata,
		})
	})
	return out, replayed, err
}

func (p *Packages) writeAudit(ctx context.Context, tx *sql.Tx, s Scope, item models.PackageRequest, action, outcome, requestID string, occurredAt time.Time) error {
	return p.audit.WriteInTx(ctx, tx, models.AuditActor{Type: "user", ID: s.actorID}, models.AuditEvent{
		OperationID: item.ID, Scope: "tenant", AccountID: s.accountID, Action: action,
		EntityType: "package", EntityID: item.ID, Outcome: outcome,
		OccurredAt: occurredAt, RequestID: requestID, SourceService: "go-api",
		Metadata: map[string]any{"package_id": item.PackageID, "new_status": item.Status},
	})
}
