package repository

import (
	"context"
	"database/sql"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type Platform struct{ Pool *sql.DB }

func (p Platform) Permissions(ctx context.Context, actor string) (models.PlatformPermissions, error) {
	var roles models.PlatformPermissions
	err := p.Pool.QueryRowContext(ctx, "SELECT * FROM platform_permissions($1)", actor).Scan(&roles.Packages, &roles.Support)
	return roles, db.WrapError("read platform permissions", err)
}

func (p Platform) Inbox(ctx context.Context, actor string, q models.PlatformQuery) ([]models.PlatformItem, error) {
	items := []models.PlatformItem{}
	err := db.WithTx(ctx, p.Pool, func(ctx context.Context, tx *sql.Tx) error {
		var roles models.PlatformPermissions
		if err := tx.QueryRowContext(ctx, "SELECT * FROM platform_permissions($1)", actor).Scan(&roles.Packages, &roles.Support); err != nil {
			return db.WrapError("check platform role", err)
		}
		if q.Support && !roles.Support || !q.Support && !roles.Packages {
			return service.ErrForbidden
		}
		query := `SELECT id,account_id,status,created_at,package_id,request_count,reason FROM package_requests`
		if q.Support {
			query = `SELECT id,account_id,status,created_at,category,agent_id,description FROM support_tickets t
 CROSS JOIN LATERAL (SELECT status FROM support_ticket_history WHERE ticket_id=t.id ORDER BY position DESC LIMIT 1) latest`
		}
		query += ` WHERE ($1='' OR status=$1) AND ($2='' OR id=NULLIF($2,'')::uuid)
 AND ($3='' OR (created_at,id)<($4,NULLIF($3,'')::uuid)) ORDER BY created_at DESC,id DESC LIMIT $5`
		rows, err := tx.QueryContext(ctx, query, q.Status, q.ID, q.AfterID, q.AfterTime, q.Limit+1)
		if err != nil {
			return db.WrapError("read platform queue", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var item models.PlatformItem
			dest := []any{&item.ID, &item.AccountID, &item.Status, &item.CreatedAt}
			if q.Support {
				dest = append(dest, &item.Category, &item.AgentID, &item.Description)
			} else {
				dest = append(dest, &item.PackageID, &item.Requests, &item.Reason)
			}
			if err := rows.Scan(dest...); err != nil {
				return db.WrapError("scan platform queue", err)
			}
			items = append(items, item)
		}
		return db.WrapError("iterate platform queue", rows.Err())
	})
	return items, err
}
