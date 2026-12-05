package repository

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type Audit struct{}

func NewAudit() *Audit { return &Audit{} }

func (a *Audit) InsertAudit(ctx context.Context, tx *sql.Tx, event models.AuditRecord) error {
	if tx == nil {
		return service.ErrInvalidAudit
	}
	args := []any{
		event.ID, event.EventKey, event.SchemaVersion, event.Scope, nullableAudit(event.AccountID),
		event.Actor.Type, nullableAudit(event.Actor.ID), event.Action, event.EntityType, nullableAudit(event.EntityID),
		event.Outcome, event.OccurredAt, event.RecordedAt, nullableAudit(event.RequestID), nullableAudit(event.TraceID), event.SourceService, string(event.Metadata),
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO audit_events
		(id,event_key,schema_version,scope,account_id,actor_type,actor_id,action,entity_type,entity_id,
		outcome,occurred_at,recorded_at,request_id,trace_id,source_service,metadata)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17::jsonb)
		ON CONFLICT (event_key) DO NOTHING`, args...)
	if err != nil {
		return db.WrapError("insert audit event", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return db.WrapError("count inserted audit events", err)
	}
	if n == 1 {
		return nil
	}
	var matches bool
	err = tx.QueryRowContext(ctx, `SELECT schema_version=$2 AND scope=$3
		AND account_id IS NOT DISTINCT FROM $4::uuid AND actor_type=$5
		AND actor_id IS NOT DISTINCT FROM $6::text AND action=$7 AND entity_type=$8
		AND entity_id IS NOT DISTINCT FROM $9::text AND outcome=$10
		AND request_id IS NOT DISTINCT FROM $11::text AND trace_id IS NOT DISTINCT FROM $12::text
		AND source_service=$13 AND metadata=$14::jsonb
		FROM audit_events WHERE event_key=$1`,
		event.EventKey, event.SchemaVersion, event.Scope, nullableAudit(event.AccountID), event.Actor.Type,
		nullableAudit(event.Actor.ID), event.Action, event.EntityType, nullableAudit(event.EntityID), event.Outcome,
		nullableAudit(event.RequestID), nullableAudit(event.TraceID), event.SourceService, string(event.Metadata)).Scan(&matches)
	if err != nil {
		return db.WrapError("compare repeated audit event", err)
	}
	if !matches {
		return service.ErrAuditConflict
	}
	return nil
}

func nullableAudit(value string) any {
	if value == "" {
		return nil
	}
	return value
}

type AuditReader struct {
	pool *sql.DB
}

func NewAuditReader(pool *sql.DB) *AuditReader { return &AuditReader{pool: pool} }

const auditEventProjection = `SELECT id, account_id, actor_id, action, entity_type, entity_id,
	CASE WHEN action <> 'widget.settings_updated' OR metadata->>'request_id_source' = 'server_operation'
		THEN request_id END, recorded_at
	FROM audit_events WHERE account_id = $1`

func (a *AuditReader) List(ctx context.Context, accountID string, limit int, afterID string, afterTime time.Time, filters models.AuditFilters) ([]models.AuditEntry, error) {
	query := auditEventProjection
	args := []any{accountID, limit}
	addArg := func(value any) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args))
	}
	if filters.From != nil {
		query += " AND recorded_at >= " + addArg(*filters.From)
	}
	if filters.To != nil {
		query += " AND recorded_at < " + addArg(*filters.To)
	}
	for _, filter := range []struct {
		column string
		value  string
	}{
		{"actor_id", filters.ActorID},
		{"action", filters.Action},
		{"outcome", filters.Outcome},
		{"entity_id", filters.EntityID},
	} {
		if filter.value != "" {
			query += " AND " + filter.column + " = " + addArg(filter.value)
		}
	}
	if afterID != "" {
		query += " AND (recorded_at, id) < (" + addArg(afterTime) + "::timestamptz, " + addArg(afterID) + "::uuid)"
	}
	query += ` ORDER BY recorded_at DESC, id DESC LIMIT $2`
	rows, err := a.pool.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, db.WrapError("list audit events", err)
	}
	defer func() { _ = rows.Close() }()

	var entries []models.AuditEntry
	for rows.Next() {
		entry, err := scanAuditEntry(rows)
		if err != nil {
			return nil, db.WrapError("scan audit event", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, db.WrapError("iterate audit events", err)
	}
	return entries, nil
}

func (a *AuditReader) Get(ctx context.Context, accountID, id string) (models.AuditEntry, error) {
	entry, err := scanAuditEntry(a.pool.QueryRowContext(ctx, auditEventProjection+` AND id = $2`, accountID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return models.AuditEntry{}, service.ErrAuditEventNotFound
	}
	if err != nil {
		return models.AuditEntry{}, db.WrapError("get audit event", err)
	}
	return entry, nil
}

func scanAuditEntry(row interface{ Scan(...any) error }) (models.AuditEntry, error) {
	var entry models.AuditEntry
	err := row.Scan(&entry.ID, &entry.AccountID, &entry.ActorID, &entry.Action, &entry.ResourceType,
		&entry.ResourceID, &entry.RequestID, &entry.RecordedAt)
	return entry, err
}
