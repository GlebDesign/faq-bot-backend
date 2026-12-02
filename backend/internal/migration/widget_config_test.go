package migration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/jackc/pgx/v5"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

func TestWidgetConfigSnapshotBackfill(t *testing.T) {
	dsn, pool := database(t)
	files, err := filepath.Glob("../../migrations/0000[01][0-9]_*.sql")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, path := range files {
		if filepath.Base(path)[:6] == "000011" {
			continue
		}
		copyMigrations(t, dir, filepath.Base(path))
	}
	if err := Apply(t.Context(), dsn, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`INSERT INTO accounts(id) VALUES($1)`, chatID(920)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'widget-unpublished','Agent')`, chatID(921), chatID(920)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`INSERT INTO agents(id,account_id,public_id,name,knowledge_revision,active_knowledge_revision,published_config_revision,status) VALUES($1,$2,'widget-published','Published',1,1,1,'published')`, chatID(922), chatID(920)); err != nil {
		t.Fatal(err)
	}
	copyMigrations(t, dir, "000011_widget_config_revisions.up.sql", "000011_widget_config_revisions.down.sql")
	if err := Apply(t.Context(), dsn, dir); err != nil {
		t.Fatal(err)
	}
	var published, draft []byte
	if err := pool.QueryRow(`SELECT published,draft FROM widget_configs WHERE account_id=$1 AND agent_id=$2`, chatID(920), chatID(922)).Scan(&published, &draft); err != nil {
		t.Fatal(err)
	}
	var publishedConfig, draftConfig models.WidgetConfig
	if err := json.Unmarshal(published, &publishedConfig); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(draft, &draftConfig); err != nil {
		t.Fatal(err)
	}
	if publishedConfig != service.DefaultWidgetConfig() || draftConfig != service.DefaultWidgetConfig() {
		t.Fatal("published agent did not receive valid default snapshots")
	}
	if err := pool.QueryRow(`SELECT published FROM widget_configs WHERE account_id=$1 AND agent_id=$2`, chatID(920), chatID(921)).Scan(&published); err != nil {
		t.Fatal(err)
	}
	if string(published) != "{}" {
		t.Fatalf("unpublished snapshot should remain empty: %s", published)
	}
}

func TestWidgetConfigRestrictedRoleGrants(t *testing.T) {
	role := os.Getenv("TEST_WIDGET_CONFIG_ROLE")
	if role == "" {
		t.Skip("set TEST_WIDGET_CONFIG_ROLE to a pre-created NOLOGIN role with membership for the test connection")
	}
	if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(role) {
		t.Fatal("TEST_WIDGET_CONFIG_ROLE is not a valid role name")
	}
	dsn, pool := database(t)
	if err := Apply(context.Background(), dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	var roleSuper, roleInherit bool
	if err := pool.QueryRow(`SELECT rolsuper,rolinherit FROM pg_roles WHERE rolname=$1`, role).Scan(&roleSuper, &roleInherit); err != nil {
		t.Fatal(db.WrapError("inspect widget config role", err))
	}
	if roleSuper || roleInherit {
		t.Fatal("widget config test role must be NOLOGIN NOSUPERUSER NOINHERIT")
	}
	if _, err := pool.Exec(`INSERT INTO accounts(id) VALUES($1)`, chatID(910)); err != nil {
		t.Fatal(db.WrapError("create widget config test account", err))
	}
	_, err := pool.Exec(`GRANT USAGE ON SCHEMA ` + pgx.Identifier{currentSchema(t, pool)}.Sanitize() + ` TO ` + pgx.Identifier{role}.Sanitize() + `;
		GRANT SELECT (account_id,agent_id,draft), UPDATE (draft) ON widget_configs TO ` + pgx.Identifier{role}.Sanitize() + `;
		GRANT INSERT ON agents TO ` + pgx.Identifier{role}.Sanitize())
	if err != nil {
		t.Fatal(db.WrapError("grant minimum widget config privileges", err))
	}
	var canReadDraft, canUpdateDraft, canReadPublished, canInsertConfig, canDeleteConfig bool
	if err := pool.QueryRow(`SELECT has_column_privilege($1,'widget_configs','draft','SELECT'),
		has_column_privilege($1,'widget_configs','draft','UPDATE'),
		has_column_privilege($1,'widget_configs','published','SELECT'),
		has_table_privilege($1,'widget_configs','INSERT'), has_table_privilege($1,'widget_configs','DELETE')`, role).Scan(&canReadDraft, &canUpdateDraft, &canReadPublished, &canInsertConfig, &canDeleteConfig); err != nil {
		t.Fatal(db.WrapError("check widget config grants", err))
	}
	if !canReadDraft || !canUpdateDraft || canReadPublished || canInsertConfig || canDeleteConfig {
		t.Fatalf("unexpected widget config grants: draft select=%t update=%t published select=%t insert=%t delete=%t", canReadDraft, canUpdateDraft, canReadPublished, canInsertConfig, canDeleteConfig)
	}
	tx, err := pool.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(db.WrapError("begin widget config role test", err))
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), `SET LOCAL ROLE `+pgx.Identifier{role}.Sanitize()); err != nil {
		t.Fatal(db.WrapError("set widget config role", err))
	}
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'widget-role-agent','Agent')`, chatID(911), chatID(910)); err != nil {
		t.Fatal(db.WrapError("insert agent as restricted role", err))
	}
	var draft string
	if err := tx.QueryRowContext(t.Context(), `SELECT draft->>'name' FROM widget_configs WHERE account_id=$1 AND agent_id=$2`, chatID(910), chatID(911)).Scan(&draft); err != nil || draft != "Помощник" {
		t.Fatalf("trigger default unavailable under API role: %s %v", draft, err)
	}
	if _, err := tx.ExecContext(t.Context(), `UPDATE widget_configs SET draft=jsonb_set(draft,'{name}','"Updated"') WHERE account_id=$1 AND agent_id=$2`, chatID(910), chatID(911)); err != nil {
		t.Fatal(db.WrapError("update draft as restricted role", err))
	}
	if _, err := tx.ExecContext(t.Context(), `SAVEPOINT before_publish_denial`); err != nil {
		t.Fatal(db.WrapError("savepoint before published denial", err))
	}
	_, err = tx.ExecContext(t.Context(), `SELECT published FROM widget_configs WHERE account_id=$1 AND agent_id=$2`, chatID(910), chatID(911))
	sqlState(t, err, "42501")
	if _, err := tx.ExecContext(t.Context(), `ROLLBACK TO SAVEPOINT before_publish_denial`); err != nil {
		t.Fatal(db.WrapError("clear published denial", err))
	}
	_, err = tx.ExecContext(t.Context(), `INSERT INTO widget_configs(account_id,agent_id,draft,published) VALUES($1,$2,'{}','{}')`, chatID(910), chatID(911))
	sqlState(t, err, "42501")
	if err := tx.Rollback(); err != nil {
		t.Fatal(db.WrapError("rollback widget config role test", err))
	}
}

func currentSchema(t *testing.T, pool *sql.DB) string {
	t.Helper()
	var schema string
	if err := pool.QueryRow("SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(fmt.Errorf("read current schema: %w", err))
	}
	return schema
}
