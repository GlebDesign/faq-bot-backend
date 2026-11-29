package repository

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type Packages struct{ pool *sql.DB }

func NewPackages(pool *sql.DB) *Packages { return &Packages{pool: pool} }

const packageAvailableSQL = "(available_until IS NULL OR available_until > statement_timestamp())"
const packageRequestColumns = `id, package_id, request_count, status,
	CASE WHEN status = 'rejected' AND reason IN ('order_unconfirmed','invalid_request','duplicate_request') THEN reason END, created_at`

func (p *Packages) Catalog(ctx context.Context, limit int, after string) ([]models.Package, error) {
	query := `SELECT id, name, request_count FROM quota_packages WHERE ` + packageAvailableSQL
	args := []any{limit}
	if after != "" {
		query += " AND id > $2"
		args = append(args, after)
	}
	rows, err := p.pool.QueryContext(ctx, query+" ORDER BY id LIMIT $1", args...)
	if err != nil {
		return nil, db.WrapError("read package catalog", err)
	}
	defer func() { _ = rows.Close() }()
	items := []models.Package{}
	for rows.Next() {
		var item models.Package
		if err := rows.Scan(&item.ID, &item.Name, &item.Requests); err != nil {
			return nil, db.WrapError("read catalog package", err)
		}
		items = append(items, item)
	}
	return items, db.WrapError("read catalog rows", rows.Err())
}

func (p *Packages) List(ctx context.Context, accountID string, limit int, afterID string, afterTime time.Time) ([]models.PackageRequest, error) {
	query := "SELECT " + packageRequestColumns + " FROM package_requests WHERE account_id=$1"
	args := []any{accountID, limit}
	if afterID != "" {
		query += " AND (created_at, id) < ($3, $4)"
		args = append(args, afterTime, afterID)
	}
	rows, err := p.pool.QueryContext(ctx, query+" ORDER BY created_at DESC, id DESC LIMIT $2", args...)
	if err != nil {
		return nil, db.WrapError("list package requests", err)
	}
	defer func() { _ = rows.Close() }()
	items := []models.PackageRequest{}
	for rows.Next() {
		item, err := scanPackageRequest(rows)
		if err != nil {
			return nil, db.WrapError("read listed package request", err)
		}
		items = append(items, item)
	}
	return items, db.WrapError("read package request rows", rows.Err())
}

func scanPackageRequest(row interface{ Scan(...any) error }) (models.PackageRequest, error) {
	var out models.PackageRequest
	err := row.Scan(&out.ID, &out.PackageID, &out.Requests, &out.Status, &out.Reason, &out.CreatedAt)
	return out, err
}

func (p *Packages) Get(ctx context.Context, tx *sql.Tx, accountID, id string) (models.PackageRequest, error) {
	query := "SELECT " + packageRequestColumns + " FROM package_requests WHERE account_id=$1 AND id=$2"
	if tx != nil {
		return getPackageRequest(tx.QueryRowContext(ctx, query, accountID, id))
	}
	return getPackageRequest(p.pool.QueryRowContext(ctx, query, accountID, id))
}

func getPackageRequest(row *sql.Row) (models.PackageRequest, error) {
	out, err := scanPackageRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return out, service.ErrPackageNotFound
	}
	return out, db.WrapError("read package request", err)
}

func (p *Packages) Create(ctx context.Context, tx *sql.Tx, accountID, actorID, id, packageID string, keyHash []byte) (models.PackageRequest, bool, error) {
	key := "package-request:" + accountID + ":" + actorID + ":" + hex.EncodeToString(keyHash)
	if err := lockPackageMutation(ctx, tx, key, accountID, actorID); err != nil {
		return models.PackageRequest{}, false, err
	}
	out, err := scanPackageRequest(tx.QueryRowContext(ctx, `
		SELECT id, package_id, request_count, 'pending', NULL::text, created_at FROM package_requests
		WHERE account_id=$1 AND requested_by=$2 AND key_hash=$3`, accountID, actorID, keyHash))
	if err == nil {
		if out.PackageID != packageID {
			return models.PackageRequest{}, false, service.ErrIdempotencyConflict
		}
		return out, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, false, db.WrapError("read package request replay", err)
	}
	out, err = scanPackageRequest(tx.QueryRowContext(ctx, `
		INSERT INTO package_requests (id, account_id, requested_by, package_id, request_count, key_hash)
		SELECT $1, $2, $3, id, request_count, $5 FROM quota_packages WHERE id=$4 AND `+packageAvailableSQL+`
		RETURNING `+packageRequestColumns, id, accountID, actorID, packageID, keyHash))
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, service.ErrPackageNotFound
	}
	return out, err == nil, db.WrapError("insert package request", err)
}

func (p *Packages) Cancel(ctx context.Context, tx *sql.Tx, accountID, actorID, id string) (models.PackageRequest, *time.Time, error) {
	if err := lockPackageMutation(ctx, tx, "package-cancellation:"+accountID+":"+id, accountID, actorID); err != nil {
		return models.PackageRequest{}, nil, err
	}
	var cancelledAt *time.Time
	if err := tx.QueryRowContext(ctx, "SELECT cancel_package_request($1,$2)", accountID, id).Scan(&cancelledAt); err != nil {
		return models.PackageRequest{}, nil, db.WrapError("cancel package request", err)
	}
	out, err := p.Get(ctx, tx, accountID, id)
	if err != nil {
		return out, nil, err
	}
	if out.Status != "cancelled" {
		return out, nil, service.ErrPackageStateConflict
	}
	return out, cancelledAt, nil
}

func (p *Packages) Decide(ctx context.Context, tx *sql.Tx, id, actorID, sourceAccountID, allocationID string, keyHash []byte, in models.PackageDecision) (models.PackageRequest, string, time.Time, bool, error) {
	var result string
	var accountID sql.NullString
	var decidedAt sql.NullTime
	err := tx.QueryRowContext(ctx, `
		SELECT result, target_account, decision_time
		FROM decide_package_request(NULLIF($1,'')::uuid,$2,$3,$4,NULLIF($5,''),NULLIF($6,''),
		                            NULLIF($7,''),NULLIF($8,''),NULLIF($9,''),$10)`,
		id, actorID, sourceAccountID, keyHash, in.Status, in.Reason, in.BasisKind, in.BasisReference,
		in.ServiceCode, allocationID).Scan(&result, &accountID, &decidedAt)
	if err != nil {
		return models.PackageRequest{}, "", time.Time{}, false, db.WrapError("decide package request", err)
	}
	switch result {
	case "forbidden":
		err = service.ErrForbidden
	case "invalid":
		err = service.ErrInvalidPackage
	case "not_found":
		err = service.ErrPackageNotFound
	case "key_conflict":
		err = service.ErrIdempotencyConflict
	case "state_conflict":
		err = service.ErrPackageStateConflict
	case "applied", "replayed":
		out, err := p.Get(ctx, tx, accountID.String, id)
		return out, accountID.String, decidedAt.Time, result == "replayed", err
	default:
		err = errors.New("unexpected package decision result")
	}
	return models.PackageRequest{}, "", time.Time{}, false, err
}

func lockPackageMutation(ctx context.Context, tx *sql.Tx, key, accountID, actorID string) error {
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", key); err != nil {
		return db.WrapError("lock package mutation", err)
	}
	var allowed bool
	if err := tx.QueryRowContext(ctx, "SELECT lock_package_request_member($1,$2)", accountID, actorID).Scan(&allowed); err != nil {
		return db.WrapError("lock package request membership", err)
	}
	if !allowed {
		return service.ErrForbidden
	}
	return nil
}
