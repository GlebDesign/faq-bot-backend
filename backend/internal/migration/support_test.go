package migration

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/jackc/pgx/v5"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

const supportCreateSignature = "create_support_ticket(uuid,uuid,bytea,uuid,uuid,text,text,text)"
const supportPatchSignature = "change_support_ticket_status(uuid,uuid,bytea,uuid,uuid,text)"

func TestSupportMigrationUpDown(t *testing.T) {
	dsn, pool := database(t)
	dir := t.TempDir()
	files, err := filepath.Glob("../../migrations/0000[01][0-9]_*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		base := filepath.Base(path)
		if base[:6] < "000012" {
			copyMigrations(t, dir, base)
		}
	}
	if err := Apply(t.Context(), dsn, dir); err != nil {
		t.Fatal(err)
	}
	schemaVersion(t, pool, 11)
	owner, err := repository.NewAuth(pool).Bootstrap(t.Context(), "support-migration")
	if err != nil {
		t.Fatal(err)
	}
	copyMigrations(t, dir, "000012_support_tickets.up.sql", "000012_support_tickets.down.sql")
	if err := Apply(t.Context(), dsn, dir); err != nil {
		t.Fatal(err)
	}
	schemaVersion(t, pool, 12)

	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := postgres.WithConnection(t.Context(), conn, &postgres.Config{StatementTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(errors.Join(db.WrapError("initialize support migration", err), conn.Close()))
	}
	runner, err := migrate.NewWithDatabaseInstance((&url.URL{Scheme: "file", Path: dir}).String(), "postgres", driver)
	if err != nil {
		t.Fatal(errors.Join(db.WrapError("create support migration runner", err), driver.Close()))
	}
	defer func() {
		a, b := runner.Close()
		if err := errors.Join(a, b); err != nil {
			t.Error(db.WrapError("close support migration runner", err))
		}
	}()
	if err := runner.Steps(-1); err != nil {
		t.Fatal(db.WrapError("downgrade support migration", err))
	}
	schemaVersion(t, pool, 11)
	var removed bool
	if err := pool.QueryRowContext(t.Context(), `
		SELECT to_regclass('support_tickets') IS NULL AND to_regclass('support_ticket_history') IS NULL
		AND to_regclass('platform_support_operators') IS NULL
		AND to_regprocedure($1) IS NULL AND to_regprocedure($2) IS NULL`,
		supportCreateSignature, supportPatchSignature).Scan(&removed); err != nil || !removed {
		t.Fatalf("support objects survive down: %v", db.WrapError("inspect downgraded schema", err))
	}
	if err := runner.Up(); err != nil {
		t.Fatal(db.WrapError("reapply support migration", err))
	}
	schemaVersion(t, pool, 12)
	identity, err := repository.NewAuth(pool).Bootstrap(t.Context(), "support-migration")
	if err != nil || identity != owner {
		t.Fatalf("migration changed existing membership: %v", err)
	}

	quotaExec(t, pool, "INSERT INTO platform_support_operators(user_id) VALUES ($1)", owner.UserID)
	down, err := os.ReadFile(filepath.Join(dir, "000012_support_tickets.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	execConn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = execConn.Close() }()
	assertRefused := func() {
		t.Helper()
		_, err := execConn.ExecContext(t.Context(), string(down))
		sqlState(t, err, "P0001")
		if _, err := execConn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
			t.Fatal(db.WrapError("clear refused support downgrade", err))
		}
	}
	assertRefused()
	quotaExec(t, pool, "DELETE FROM platform_support_operators WHERE user_id=$1", owner.UserID)
	quotaExec(t, pool, `SELECT create_support_ticket($1,$2,sha256('support'),$3,$4,'other',NULL,'Saved')`,
		owner.AccountID, owner.UserID, chatID(980), chatID(981))
	assertRefused()
	store := repository.NewSupport(pool)
	if item, err := store.Get(t.Context(), owner.AccountID, chatID(980)); err != nil || item.Status != "open" {
		t.Fatalf("refused downgrade changed ticket: %v", err)
	}
}

func TestSupportRestrictedSQLRole(t *testing.T) {
	role := os.Getenv("TEST_SUPPORT_ROLE")
	if role == "" {
		t.Skip("set TEST_SUPPORT_ROLE to a pre-created NOLOGIN role with no initial grants")
	}
	dsn, pool := database(t)
	if err := Apply(t.Context(), dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	owner, err := repository.NewAuth(pool).Bootstrap(t.Context(), "support-role-owner")
	if err != nil {
		t.Fatal(err)
	}
	operator, err := repository.NewAuth(pool).Bootstrap(t.Context(), "support-role-operator")
	if err != nil {
		t.Fatal(err)
	}
	roleSQL := pgx.Identifier{role}.Sanitize()
	quotaExec(t, pool, "GRANT USAGE ON SCHEMA "+pgx.Identifier{currentSchema(t, pool)}.Sanitize()+" TO "+roleSQL)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("role", role)
	u.RawQuery = q.Encode()
	limited, err := db.Open(t.Context(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := limited.Close(); err != nil {
			t.Error(db.WrapError("close restricted support pool", err))
		}
	})
	const createSQL = "SELECT result FROM create_support_ticket($1,$2,sha256('support'),$3,$4,'other',NULL,'Saved')"
	const patchSQL = "SELECT result FROM change_support_ticket_status($1,$2,sha256('support'),$3,$4,'in_progress')"
	id := chatID(982)
	result := ""
	err = limited.QueryRowContext(t.Context(), createSQL, owner.AccountID, owner.UserID, id, chatID(983)).Scan(&result)
	sqlState(t, err, "42501")
	err = limited.QueryRowContext(t.Context(), patchSQL, operator.AccountID, operator.UserID, id, chatID(984)).Scan(&result)
	sqlState(t, err, "42501")

	for _, grant := range []string{
		"GRANT SELECT ON account_members",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON sessions",
		"GRANT SELECT, INSERT ON audit_events",
		"GRANT SELECT ON support_tickets",
		"GRANT EXECUTE ON FUNCTION platform_permissions(uuid)",
		"GRANT SELECT (ticket_id, position, status, changed_at) ON support_ticket_history",
		"GRANT EXECUTE ON FUNCTION " + supportCreateSignature + ", " + supportPatchSignature,
	} {
		quotaExec(t, pool, grant+" TO "+roleSQL)
	}
	if err := limited.QueryRowContext(t.Context(), createSQL, owner.AccountID, owner.UserID, id, chatID(983)).Scan(&result); err != nil || result != "applied" {
		t.Fatalf("restricted creation: %s %v", result, db.WrapError("call restricted support creation", err))
	}
	if err := limited.QueryRowContext(t.Context(), patchSQL, operator.AccountID, operator.UserID, id, chatID(984)).Scan(&result); err != nil || result != "forbidden" {
		t.Fatalf("operator without support grant: %s %v", result, db.WrapError("call restricted support transition", err))
	}
	quotaExec(t, pool, "INSERT INTO platform_support_operators(user_id) VALUES ($1)", operator.UserID)
	platform := repository.Platform{Pool: limited}
	if items, err := platform.Inbox(t.Context(), operator.UserID, models.PlatformQuery{Support: true, Limit: 5}); err != nil || len(items) != 1 {
		t.Fatal("read restricted queue", err)
	}
	store := repository.NewSupport(limited)
	err = db.WithTx(t.Context(), limited, func(ctx context.Context, tx *sql.Tx) error {
		out, err := store.ChangeStatus(ctx, tx, operator.AccountID, operator.UserID, id, chatID(984),
			make([]byte, 32), "in_progress")
		if err != nil {
			return err
		}
		if out.Ticket.Status != "in_progress" || out.AccountID != owner.AccountID || out.OldStatus != "open" || out.Replayed {
			return errors.New("restricted transition returned unexpected result")
		}
		_, err = pool.ExecContext(t.Context(), "SELECT 1 FROM platform_support_operators WHERE user_id = $1 FOR UPDATE NOWAIT", operator.UserID)
		sqlState(t, err, "55P03")
		_, err = pool.ExecContext(t.Context(), "SELECT 1 FROM account_members WHERE user_id = $1 AND account_id = $2 FOR UPDATE NOWAIT",
			operator.UserID, operator.AccountID)
		sqlState(t, err, "55P03")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if item, err := store.Get(t.Context(), owner.AccountID, id); err != nil || len(item.History) != 2 || item.Status != "in_progress" {
		t.Fatalf("restricted read failed: %v", err)
	}
	if list, err := store.List(t.Context(), owner.AccountID, 2, "", time.Time{}); err != nil || len(list) != 1 {
		t.Fatalf("restricted page failed: %v", err)
	}
	for _, query := range []string{
		"SELECT user_id FROM platform_support_operators",
		"DELETE FROM platform_support_operators",
		"SELECT key_hash FROM support_ticket_history",
		"UPDATE support_ticket_history SET status='closed'",
		"DELETE FROM support_ticket_history",
		"INSERT INTO support_ticket_history (ticket_id) VALUES (NULL)",
		"UPDATE support_tickets SET description='tampered'",
		"INSERT INTO support_tickets (id) VALUES (NULL)",
		"TRUNCATE support_tickets",
	} {
		_, err := limited.ExecContext(t.Context(), query)
		sqlState(t, err, "42501")
	}
	authStore := repository.NewAuth(limited)
	auth := service.New(authStore, nil)
	now := time.Now().UTC()
	ownerToken, operatorToken := rand.Text(), rand.Text()
	for token, identity := range map[string]models.Identity{ownerToken: owner, operatorToken: operator} {
		hash := sha256.Sum256([]byte(token))
		if err := authStore.CreateSession(t.Context(), hash[:], "csrf", &identity, now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	ownerScope, _, err := auth.Scope(t.Context(), ownerToken)
	if err != nil {
		t.Fatal(err)
	}
	scope, _, err := auth.Scope(t.Context(), operatorToken)
	if err != nil {
		t.Fatal(err)
	}
	support := service.NewSupport(limited, store, service.NewAudit(repository.NewAudit()), nil)
	created, err := support.Create(t.Context(), ownerScope, "create", "request",
		models.SupportTicketCreate{Category: "other", Description: "Created under API role"})
	if err != nil || created.Status != "open" || len(created.History) != 1 || created.ID == id {
		t.Fatalf("restricted service creation: %q, %v", created.Status, err)
	}
	var createAudited int
	err = pool.QueryRowContext(t.Context(), `
		SELECT count(*) FROM audit_events WHERE entity_id=$1 AND action='support.ticket_created'
		  AND account_id=$2 AND metadata = '{"new_status":"open"}'`, created.ID, owner.AccountID).Scan(&createAudited)
	if err != nil || createAudited != 1 {
		t.Fatalf("restricted creation left audit=%d: %v", createAudited, db.WrapError("check support creation audit", err))
	}

	ticket, err := support.ChangeStatus(t.Context(), scope, id, "resolve", "request", "resolved")
	if err != nil || ticket.Status != "resolved" || len(ticket.History) != 3 {
		t.Fatalf("restricted service transition: %q, %v", ticket.Status, err)
	}

	quotaExec(t, pool, "DELETE FROM platform_support_operators WHERE user_id=$1", operator.UserID)
	if _, err := support.ChangeStatus(t.Context(), scope, id, "resolve", "request", "resolved"); !errors.Is(err, service.ErrForbidden) {
		t.Fatalf("revoked operator can replay: %v", err)
	}
	quotaExec(t, pool, "INSERT INTO platform_support_operators(user_id) VALUES ($1)", operator.UserID)
	quotaExec(t, pool, "DELETE FROM account_members WHERE user_id=$1 AND account_id=$2", operator.UserID, operator.AccountID)
	for _, change := range []struct{ ticketID, key, status string }{
		{id, "resolve", "resolved"},
		{id, "close", "closed"},
		{chatID(999), "missing", "in_progress"},
	} {
		if _, err := support.ChangeStatus(t.Context(), scope, change.ticketID, change.key, "request", change.status); !errors.Is(err, service.ErrForbidden) {
			t.Fatalf("stale membership allowed %s: %v", change.key, err)
		}
	}
	var audited, history int
	err = pool.QueryRowContext(t.Context(), `
		SELECT (SELECT count(*) FROM audit_events WHERE entity_id=$1::uuid::text AND action='support.ticket_status_changed'
			AND account_id=$2 AND metadata = '{"old_status":"in_progress","new_status":"resolved"}'),
		       (SELECT count(*) FROM support_ticket_history WHERE ticket_id=$1)`, id, owner.AccountID).Scan(&audited, &history)
	if err != nil || audited != 1 || history != 3 {
		t.Fatalf("restricted transition or revocation left audit=%d/history=%d: %v", audited, history, db.WrapError("check support writes", err))
	}
}
