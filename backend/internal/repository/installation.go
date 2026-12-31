package repository

import (
	"context"
	"database/sql"

	"faqbot/backend/internal/db"
)

func (a *Agents) Company(ctx context.Context, tx *sql.Tx, account string, name *string) (string, bool, error) {
	query := "SELECT COALESCE(company_name,'') FROM accounts WHERE id=$1"
	if name != nil {
		query += " FOR UPDATE"
	}
	var current string
	if err := tx.QueryRowContext(ctx, query, account).Scan(&current); err != nil {
		return "", false, db.WrapError("read company", err)
	}
	if name == nil || current == *name {
		return current, false, nil
	}
	_, err := tx.ExecContext(ctx, "UPDATE accounts SET company_name=$2 WHERE id=$1", account, *name)
	return *name, true, db.WrapError("update company", err)
}

func (a *Agents) Origins(ctx context.Context, tx *sql.Tx, account, agent, origin string, remove bool) ([]string, bool, error) {
	if _, err := a.Get(ctx, tx, account, agent, origin != ""); err != nil {
		return nil, false, err
	}
	var changed bool
	if origin != "" {
		query := "INSERT INTO widget_allowed_origins(account_id,agent_id,origin) VALUES($1,$2,$3) ON CONFLICT DO NOTHING"
		if remove {
			query = "DELETE FROM widget_allowed_origins WHERE account_id=$1 AND agent_id=$2 AND origin=$3"
		}
		res, err := tx.ExecContext(ctx, query, account, agent, origin)
		if err != nil {
			return nil, false, db.WrapError("change widget origin", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, false, db.WrapError("count changed origins", err)
		}
		changed = n != 0
	}
	rows, err := tx.QueryContext(ctx, "SELECT origin FROM widget_allowed_origins WHERE account_id=$1 AND agent_id=$2 ORDER BY origin", account, agent)
	if err != nil {
		return nil, false, db.WrapError("list widget origins", err)
	}
	defer func() { _ = rows.Close() }()
	items := []string{}
	for rows.Next() {
		var item string
		if err := rows.Scan(&item); err != nil {
			return nil, false, db.WrapError("scan widget origin", err)
		}
		items = append(items, item)
	}
	return items, changed, db.WrapError("read widget origins", rows.Err())
}
