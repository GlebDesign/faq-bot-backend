package migration

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

func TestPackageRequestsMigrationPreservesVersion8(t *testing.T) {
	dsn, pool := database(t)
	dir := t.TempDir()
	files, err := filepath.Glob("../../migrations/00000[1-8]_*.sql")
	if err != nil || len(files) != 16 {
		t.Fatalf("version 8 files: %d: %v", len(files), err)
	}
	for _, path := range files {
		copyMigrations(t, dir, filepath.Base(path))
	}
	if err := Apply(t.Context(), dsn, dir); err != nil {
		t.Fatal(err)
	}
	schemaVersion(t, pool, 8)
	identity, err := repository.NewAuth(pool).Bootstrap(t.Context(), "version-eight-tenant")
	if err != nil {
		t.Fatal(err)
	}
	id := chatID(600)
	quotaExec(t, pool, "INSERT INTO quota_packages(id,name,request_count) VALUES ($1,'Существующий пакет',99)", id)
	quotaExec(t, pool, `INSERT INTO quota_allocations (id,account_id,kind,package_id,request_count)
		VALUES ($1,$2,'purchased',$3,37)`, chatID(601), identity.AccountID, id)
	before, err := repository.NewQuota(pool).Available(t.Context(), identity.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	copyMigrations(t, dir, "000009_package_requests.up.sql", "000009_package_requests.down.sql")
	for range 2 {
		if err := Apply(t.Context(), dsn, dir); err != nil {
			t.Fatal(err)
		}
	}
	schemaVersion(t, pool, 9)
	items, err := repository.NewPackages(pool).Catalog(t.Context(), 100, "")
	if err != nil || len(items) != 1 || items[0].ID != id || items[0].Requests != 99 || items[0].Name != "Существующий пакет" {
		t.Fatalf("version 8 catalog changed: %+v %v", items, err)
	}
	quotaBalance(t, pool, identity.AccountID, before)
	var count int
	if err := pool.QueryRowContext(t.Context(), "SELECT count(*) FROM package_requests").Scan(&count); err != nil || count != 0 {
		t.Fatalf("version 9 invented requests: %d %v", count, db.WrapError("read package request count", err))
	}
	quotaExec(t, pool, `INSERT INTO package_requests (id,account_id,requested_by,package_id,request_count,key_hash)
		VALUES ($1,$2,$3,$4,99,sha256('migration'))`, chatID(602), identity.AccountID, identity.UserID, id)
	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(db.WrapError("connect package migration runner", err))
	}
	driver, err := postgres.WithConnection(t.Context(), conn, &postgres.Config{StatementTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(db.WrapError("package migration driver", errors.Join(err, conn.Close())))
	}
	runner, err := migrate.NewWithDatabaseInstance((&url.URL{Scheme: "file", Path: dir}).String(), "postgres", driver)
	if err != nil {
		t.Fatal(db.WrapError("package migration runner", errors.Join(err, driver.Close())))
	}
	defer func() {
		sourceErr, dbErr := runner.Close()
		if err := errors.Join(sourceErr, dbErr); err != nil {
			t.Error(db.WrapError("close package migration runner", err))
		}
	}()
	if err := runner.Steps(-1); err != nil {
		t.Fatal(db.WrapError("down package migration", err))
	}
	schemaVersion(t, pool, 8)
	var name string
	var size int
	if err := pool.QueryRowContext(t.Context(), "SELECT name, request_count FROM quota_packages WHERE id=$1", id).Scan(&name, &size); err != nil || name != items[0].Name || size != 99 {
		t.Fatalf("rollback changed existing catalog: %s %d %v", name, size, db.WrapError("read version 8 catalog", err))
	}
	quotaBalance(t, pool, identity.AccountID, before)
	if err := runner.Up(); err != nil {
		t.Fatal(db.WrapError("reapply package migration", err))
	}
	schemaVersion(t, pool, 9)
	items, err = repository.NewPackages(pool).Catalog(t.Context(), 100, "")
	if err != nil || len(items) != 1 || items[0].ID != id || items[0].Requests != int64(size) || items[0].Name != name {
		t.Fatalf("reapplying changed existing catalog: %+v %v", items, err)
	}
	quotaBalance(t, pool, identity.AccountID, before)
	if err := pool.QueryRowContext(t.Context(), "SELECT count(*) FROM package_requests").Scan(&count); err != nil || count != 0 {
		t.Fatalf("reapplying restored rolled-back requests: %d %v", count, db.WrapError("read package request count", err))
	}
}

func TestPackageBalanceSQLSnapshot(t *testing.T) {
	pool := chatDatabase(t)
	a, b := chatID(1), chatID(2)
	for _, row := range []struct{ account, age string }{{a, "2 days"}, {b, "20 days"}} {
		quotaExec(t, pool, "INSERT INTO trial_bootstrap_intents(account_id,created_at) VALUES ($1,now()-$2::interval)", row.account, row.age)
	}
	quotaExec(t, pool, "SELECT grant_trial_quota($1,$2,10,14), grant_trial_quota($3,$4,20,14)", a, chatID(51), b, chatID(52))
	var activeExpiry time.Time
	if err := pool.QueryRowContext(t.Context(), "SELECT expires_at FROM quota_allocations WHERE id=$1", chatID(51)).Scan(&activeExpiry); err != nil {
		t.Fatal(db.WrapError("read active trial expiry", err))
	}
	quotaExec(t, pool, "INSERT INTO quota_packages(id,name,request_count) VALUES ($1,'Купленный пакет',50)", chatID(53))
	quotaExec(t, pool, `INSERT INTO quota_allocations (id,account_id,kind,package_id,request_count,granted_at) VALUES
		($1,$2,'purchased',$3,50,now()-interval '2 days'),
		($4,$5,'purchased',$3,5,now()-interval '12 days'),
		($6,$2,'purchased',$3,100,now()+interval '1 hour')`, chatID(54), a, chatID(53), chatID(55), b, chatID(56))

	store := repository.NewAIRequests(pool)
	for i, row := range []struct {
		allocation                      int
		state, reservedAgo, deadlineAgo string
	}{{51, "active", "1 hour", "30 minutes"}, {51, "consumed", "1 hour", "30 minutes"}, {54, "released", "1 hour", "30 minutes"},
		{54, "active", "15 minutes", "-1 hour"}, {52, "active", "10 days", "9 days"}, {52, "consumed", "10 days", "9 days"}} {
		in := chatInput()
		in.ID, in.IdempotencyKey = chatID(60+i), chatID(60+i)
		if row.allocation == 52 {
			in.AccountID, in.AgentID, in.ConversationID, in.MessageID = b, chatID(8), chatID(13), chatID(23)
		}
		if _, err := store.CreateOrRead(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		quotaExec(t, pool, `INSERT INTO quota_reservations (ai_request_id,account_id,allocation_id,state,reserved_at,deadline_at,finalized_at)
			SELECT $1,$2,$3,$4,now()-$5::interval,now()-$6::interval,
			       CASE WHEN $4<>'active' THEN now()-$5::interval+interval '1 minute' END`,
			in.ID, in.AccountID, chatID(row.allocation), row.state, row.reservedAgo, row.deadlineAgo)
		if row.state == "consumed" {
			quotaExec(t, pool, "INSERT INTO quota_usage_events (operation_id,ai_request_id,account_id) VALUES ($1,$1,$2)", in.ID, in.AccountID)
		}
	}

	quota := repository.NewQuota(pool)
	for _, c := range []struct {
		account                                               string
		available, reserved, allocations, allocated, consumed int64
		expiry                                                *time.Time
	}{{a, 57, 2, 2, 60, 1, &activeExpiry}, {b, 5, 1, 1, 5, 1, nil}} {
		got, err := quota.Balance(t.Context(), c.account)
		if err != nil || got.Available != c.available || got.Reserved != c.reserved ||
			got.AllocationCount != c.allocations || got.Allocated != c.allocated || got.Consumed != c.consumed {
			t.Fatalf("unexpected balance for %s: %+v %v", c.account, got, err)
		}
		if (got.ExpiresAt == nil) != (c.expiry == nil) || c.expiry != nil && !got.ExpiresAt.Equal(*c.expiry) {
			t.Fatalf("unexpected expiry for %s: %v", c.account, got.ExpiresAt)
		}
		quotaBalance(t, pool, c.account, got.Available)
	}
	quotaExec(t, pool, `UPDATE quota_reservations SET state='released', finalized_at=now() WHERE ai_request_id IN ($1,$2)`, chatID(60), chatID(64))
	for _, c := range []struct {
		account             string
		available, reserved int64
	}{{a, 58, 1}, {b, 5, 0}} {
		got, err := quota.Balance(t.Context(), c.account)
		if err != nil || got.Available != c.available || got.Reserved != c.reserved {
			t.Fatalf("release changed quota balance incorrectly: %+v %v", got, err)
		}
	}
	quotaExec(t, pool, "UPDATE quota_allocations SET expires_at='infinity' WHERE id=$1", chatID(51))
	legacy, err := quota.Balance(t.Context(), a)
	if err != nil || legacy.ExpiresAt != nil || legacy.Available != 58 || legacy.AllocationCount != 2 || legacy.Allocated != 60 {
		t.Fatalf("infinite expiry changed quota balance: %+v %v", legacy, err)
	}
	quotaBalance(t, pool, a, legacy.Available)
}

func TestPackageRequestsRestrictedRole(t *testing.T) {
	role := os.Getenv("TEST_AUDIT_ROLE")
	if role == "" {
		t.Skip("set TEST_AUDIT_ROLE for restricted package writes")
	}
	dsn, pool := database(t)
	ctx := t.Context()
	if err := Apply(ctx, dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	identity, err := repository.NewAuth(pool).Bootstrap(ctx, "package-restricted")
	if err != nil {
		t.Fatal(err)
	}
	packageID := chatID(700)
	quotaExec(t, pool, "INSERT INTO quota_packages(id,name,request_count) VALUES ($1,'Каталог',30)", packageID)
	var schema string
	if err := pool.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(db.WrapError("read package schema", err))
	}
	roleSQL := pgx.Identifier{role}.Sanitize()
	for _, q := range []string{
		"GRANT USAGE ON SCHEMA " + pgx.Identifier{schema}.Sanitize(),
		"GRANT SELECT, INSERT ON account_members",
		"GRANT SELECT ON quota_packages, quota_allocations, quota_reservations, quota_usage_events, package_requests",
		"GRANT INSERT (id, account_id, requested_by, package_id, request_count, key_hash) ON package_requests",
	} {
		quotaExec(t, pool, q+" TO "+roleSQL)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(db.WrapError("parse package test database", err))
	}
	q := u.Query()
	q.Set("role", role)
	u.RawQuery = q.Encode()
	limited, err := db.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := limited.Close(); err != nil {
			t.Error(db.WrapError("close restricted package database", err))
		}
	})
	id := chatID(701)
	assertQuotaSQLState(t, limited, "42501", "SELECT cancel_package_request($1,$2)", identity.AccountID, id)
	assertQuotaSQLState(t, limited, "42501", "SELECT lock_package_request_member($1,$2)", identity.AccountID, identity.UserID)
	quotaExec(t, pool, "GRANT EXECUTE ON FUNCTION cancel_package_request(uuid,uuid), lock_package_request_member(uuid,uuid) TO "+roleSQL)
	repo := repository.NewPackages(limited)
	catalog, err := repo.Catalog(ctx, 20, "")
	if err != nil || len(catalog) != 1 || catalog[0].ID != packageID {
		t.Fatalf("restricted package catalog: %+v %v", catalog, err)
	}
	balance, err := repository.NewQuota(limited).Balance(ctx, identity.AccountID)
	if err != nil || balance.Available != 25 {
		t.Fatalf("restricted package balance: %+v %v", balance, err)
	}
	hash := sha256.Sum256([]byte("restricted"))
	err = db.WithTx(ctx, limited, func(ctx context.Context, tx *sql.Tx) error {
		got, created, err := repo.Create(ctx, tx, identity.AccountID, identity.UserID, id, packageID, hash[:])
		if err != nil {
			return err
		}
		if !created || got.ID != id || got.Status != "pending" || got.Requests != 30 {
			t.Errorf("restricted role did not create request: %+v", got)
		}
		item, changed, err := repo.Cancel(ctx, tx, identity.AccountID, identity.UserID, id)
		if err == nil && (changed == nil || item.Status != "cancelled") {
			t.Errorf("restricted role did not cancel request: %+v", item)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"UPDATE package_requests SET status='approved' WHERE id=$1",
		"UPDATE package_requests SET request_count=100 WHERE id=$1",
		"INSERT INTO package_requests (id,status) VALUES ($1,'approved')",
		"DELETE FROM package_requests WHERE id=$1",
		"UPDATE quota_packages SET request_count=5 WHERE id=$1",
		"UPDATE quota_allocations SET request_count=5 WHERE id=$1",
		"UPDATE account_members SET role='admin' WHERE user_id=$1",
		"DELETE FROM account_members WHERE user_id=$1",
	} {
		assertQuotaSQLState(t, limited, "42501", query, id)
	}
	assertDenied := func(label string) {
		t.Helper()
		for _, mutate := range []func(context.Context, *sql.Tx) error{
			func(ctx context.Context, tx *sql.Tx) error {
				_, _, err := repo.Create(ctx, tx, identity.AccountID, identity.UserID, chatID(702), packageID, hash[:])
				return err
			},
			func(ctx context.Context, tx *sql.Tx) error {
				_, _, err := repo.Cancel(ctx, tx, identity.AccountID, identity.UserID, id)
				return err
			},
		} {
			if err := db.WithTx(ctx, limited, mutate); !errors.Is(err, service.ErrForbidden) {
				t.Fatalf("%s accepted or gave wrong error: %v", label, err)
			}
		}
	}
	quotaExec(t, pool, "ALTER TABLE account_members DROP CONSTRAINT account_members_role_check")
	revoke := func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout='100ms'"); err != nil {
			return db.WrapError("set membership revocation lock timeout", err)
		}
		_, err := tx.ExecContext(ctx, "UPDATE account_members SET role='member' WHERE account_id=$1 AND user_id=$2", identity.AccountID, identity.UserID)
		return db.WrapError("revoke owner role", err)
	}
	err = db.WithTx(ctx, limited, func(ctx context.Context, tx *sql.Tx) error {
		_, created, err := repo.Create(ctx, tx, identity.AccountID, identity.UserID, id, packageID, hash[:])
		if err != nil {
			return err
		}
		if created {
			t.Error("same key created another request")
		}
		sqlState(t, db.WithTx(ctx, pool, revoke), "55P03")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	holder, err := pool.BeginTx(waitCtx, nil)
	if err != nil {
		t.Fatal(db.WrapError("begin package replay holder", err))
	}
	defer func() { _ = holder.Rollback() }()
	key := "package-request:" + identity.AccountID + ":" + identity.UserID + ":" + hex.EncodeToString(hash[:])
	if _, err := holder.ExecContext(waitCtx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", key); err != nil {
		t.Fatal(db.WrapError("hold package replay key", err))
	}
	var pid int
	if err := holder.QueryRowContext(waitCtx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(db.WrapError("read package replay holder", err))
	}
	results := make(chan error, 1)
	go func() {
		results <- db.WithTx(waitCtx, limited, func(ctx context.Context, tx *sql.Tx) error {
			_, _, err := repo.Create(ctx, tx, identity.AccountID, identity.UserID, id, packageID, hash[:])
			return err
		})
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := pool.QueryRowContext(waitCtx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND $1::int=ANY(pg_blocking_pids(pid))
		)`, pid).Scan(&blocked)
		if err != nil {
			t.Fatal(db.WrapError("observe blocked package replay", err))
		}
		if blocked {
			break
		}
		select {
		case err := <-results:
			t.Fatalf("replay finished before key lock release: %v", err)
		case <-waitCtx.Done():
			t.Fatal(waitCtx.Err())
		case <-ticker.C:
		}
	}
	if err := db.WithTx(waitCtx, pool, revoke); err != nil {
		t.Fatal("queued replay blocked revocation", err)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(db.WrapError("release package replay key", err))
	}
	if err := <-results; !errors.Is(err, service.ErrForbidden) {
		t.Fatalf("queued replay bypassed role revocation: %v", err)
	}
	assertDenied("revoked owner/admin role")
	quotaExec(t, pool, "DELETE FROM account_members WHERE account_id=$1 AND user_id=$2", identity.AccountID, identity.UserID)
	assertDenied("removed membership")
}
