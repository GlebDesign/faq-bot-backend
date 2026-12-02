package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type WidgetConfigs struct{ pool *sql.DB }

func NewWidgetConfigs(pool *sql.DB) *WidgetConfigs { return &WidgetConfigs{pool: pool} }

func (w *WidgetConfigs) Read(ctx context.Context, accountID, agentID string) (models.WidgetSettings, error) {
	var out models.WidgetSettings
	var raw []byte
	err := w.pool.QueryRowContext(ctx, `SELECT a.config_revision,a.published_config_revision,c.draft FROM agents a JOIN widget_configs c ON c.account_id=a.account_id AND c.agent_id=a.id WHERE a.account_id=$1 AND a.id=$2 AND a.deleted_at IS NULL`, accountID, agentID).Scan(&out.ConfigRevision, &out.PublishedConfigRevision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, service.ErrAgentNotFound
	}
	if err != nil {
		return out, db.WrapError("read widget config", err)
	}
	if err := json.Unmarshal(raw, &out.Draft); err != nil {
		return out, db.WrapError("decode stored widget config", err)
	}
	return out, nil
}

func (w *WidgetConfigs) Apply(ctx context.Context, tx *sql.Tx, accountID, agentID string, revision int64, config models.WidgetConfig) (models.WidgetSettings, error) {
	var out models.WidgetSettings
	var current int64
	err := tx.QueryRowContext(ctx, `SELECT config_revision FROM agents WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL FOR UPDATE`, accountID, agentID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return out, service.ErrAgentNotFound
	}
	if err != nil {
		return out, db.WrapError("lock widget config agent", err)
	}
	if current != revision {
		return out, service.ErrRevisionConflict
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return out, db.WrapError("encode widget config", err)
	}
	changed, err := tx.ExecContext(ctx, `UPDATE widget_configs SET draft=$3::jsonb WHERE account_id=$1 AND agent_id=$2 AND draft IS DISTINCT FROM $3::jsonb`, accountID, agentID, encoded)
	if err != nil {
		return out, db.WrapError("update widget config", err)
	}
	count, err := changed.RowsAffected()
	if err != nil {
		return out, db.WrapError("count widget config changes", err)
	}
	if count > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE agents SET config_revision=config_revision+1 WHERE account_id=$1 AND id=$2 AND config_revision=$3`, accountID, agentID, current); err != nil {
			return out, db.WrapError("increment widget config revision", err)
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT a.config_revision,a.published_config_revision,c.draft FROM agents a JOIN widget_configs c ON c.account_id=a.account_id AND c.agent_id=a.id WHERE a.account_id=$1 AND a.id=$2`, accountID, agentID).Scan(&out.ConfigRevision, &out.PublishedConfigRevision, &encoded); err != nil {
		return out, db.WrapError("read updated widget config", err)
	}
	if err := json.Unmarshal(encoded, &out.Draft); err != nil {
		return out, db.WrapError("decode updated widget config", err)
	}
	return out, nil
}
