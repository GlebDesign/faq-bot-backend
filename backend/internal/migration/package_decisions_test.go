package migration

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

const decisionSignature = "decide_package_request(uuid,uuid,uuid,bytea,text,text,text,text,text,uuid)"
const callDecision = "SELECT result FROM decide_package_request($1,$2,$3,sha256('approve'),'approved',NULL,'external_order','ref-042',NULL,$4)"

func TestPackageDecisionMigrationPreservesVersion9(t *testing.T) {
	dsn, pool := database(t)
	dir := t.TempDir()
	files, err := filepath.Glob("../../migrations/00000[1-9]_*.sql")
	if err != nil || len(files) != 18 {
		t.Fatalf("version 9 files: %d: %v", len(files), err)
	}
	for _, path := range files {
		copyMigrations(t, dir, filepath.Base(path))
	}
	if err := Apply(t.Context(), dsn, dir); err != nil {
		t.Fatal(err)
	}
	schemaVersion(t, pool, 9)
	identity, err := repository.NewAuth(pool).Bootstrap(t.Context(), "package-decision-version-nine")
	if err != nil {
		t.Fatal(err)
	}
	packageID := chatID(800)
	quotaExec(t, pool, "INSERT INTO quota_packages(id,name,request_count) VALUES ($1,'Version 9 package',30)", packageID)
	for i, status := range []string{"pending", "cancelled", "approved", "rejected"} {
		quotaExec(t, pool, `INSERT INTO package_requests (id,account_id,requested_by,package_id,request_count,key_hash,status,reason)
			VALUES ($1,$2,$3,$4,30,sha256(convert_to($1::uuid::text,'UTF8')),$5,CASE WHEN $5='rejected' THEN 'legacy free-form reason' END)`,
			chatID(801+i), identity.AccountID, identity.UserID, packageID, status)
	}
	quotaExec(t, pool, `INSERT INTO quota_allocations (id,account_id,kind,package_id,request_count)
		VALUES ($1,$2,'purchased',$3,12)`, chatID(805), identity.AccountID, packageID)
	quotaBalance(t, pool, identity.AccountID, 37)
	copyMigrations(t, dir, "000010_package_decisions.up.sql", "000010_package_decisions.down.sql")
	for range 2 {
		if err := Apply(t.Context(), dsn, dir); err != nil {
			t.Fatal(err)
		}
		schemaVersion(t, pool, 10)
	}
	quotaBalance(t, pool, identity.AccountID, 37)
	for i, status := range []string{"pending", "cancelled", "approved", "rejected"} {
		id := chatID(801 + i)
		item, err := repository.NewPackages(pool).Get(t.Context(), nil, identity.AccountID, id)
		if err != nil || item.ID != id || item.PackageID != packageID || item.Requests != 30 || item.Status != status || item.Reason != nil {
			t.Fatalf("legacy status lost or legacy reason exposed: %+v %v", item, err)
		}
	}
	var reason string
	if err := pool.QueryRowContext(t.Context(), "SELECT reason FROM package_requests WHERE id=$1", chatID(804)).Scan(&reason); err != nil || reason != "legacy free-form reason" {
		t.Fatalf("legacy database reason was changed: %v", db.WrapError("read legacy reason", err))
	}
	zeroPackageDecisions(t, pool)
	down, err := os.ReadFile(filepath.Join(dir, "000010_package_decisions.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(t.Context(), string(down)); err != nil {
		t.Fatal(db.WrapError("test down SQL with empty permission and decision tables", err))
	}
	quotaBalance(t, pool, identity.AccountID, 37)
	up, err := os.ReadFile(filepath.Join(dir, "000010_package_decisions.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(t.Context(), string(up)); err != nil {
		t.Fatal(db.WrapError("reapply package decision SQL", err))
	}
	quotaExec(t, pool, "INSERT INTO platform_package_managers (user_id) VALUES ($1)", identity.UserID)
	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(db.WrapError("connect to test downgrade", err))
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Error(db.WrapError("close downgrade connection", err))
		}
	}()
	checkBlockedDowngrade := func() {
		t.Helper()
		_, err := conn.ExecContext(t.Context(), string(down))
		sqlState(t, err, "P0001")
		if _, err := conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
			t.Fatal(db.WrapError("rollback refused downgrade", err))
		}
	}
	checkBlockedDowngrade()
	if result := runDecision(t, pool, chatID(801), identity, chatID(806)); result != "applied" {
		t.Fatalf("existing open request could not be decided: %s", result)
	}
	quotaExec(t, pool, "DELETE FROM platform_package_managers WHERE user_id=$1", identity.UserID)
	checkBlockedDowngrade()
	quotaExec(t, pool, "INSERT INTO platform_package_managers (user_id) VALUES ($1)", identity.UserID)
	if result := runDecision(t, pool, chatID(801), identity, chatID(807)); result != "replayed" {
		t.Fatalf("refused downgrade damaged saved decision: %s", result)
	}
	quotaBalance(t, pool, identity.AccountID, 67)
}

func zeroPackageDecisions(t *testing.T, pool *sql.DB) {
	t.Helper()
	var count int
	if err := pool.QueryRowContext(t.Context(), "SELECT count(*) FROM package_request_decisions").Scan(&count); err != nil || count != 0 {
		t.Fatalf("migration created decisions: %d %v", count, db.WrapError("read decisions", err))
	}
}

func makeDecisionRows(t *testing.T, pool *sql.DB) (models.Identity, models.Identity) {
	t.Helper()
	auth := repository.NewAuth(pool)
	tenant, err := auth.Bootstrap(t.Context(), "package-decision-tenant")
	if err != nil {
		t.Fatal(err)
	}
	operator, err := auth.Bootstrap(t.Context(), "package-decision-operator")
	if err != nil {
		t.Fatal(err)
	}
	quotaExec(t, pool, "INSERT INTO quota_packages (id,name,request_count) VALUES ($1,'Package',40),($2,'Other package',60)", chatID(810), chatID(811))
	quotaExec(t, pool, `INSERT INTO package_requests (id,account_id,requested_by,package_id,request_count,key_hash)
		VALUES ($1,$2,$3,$4,40,sha256('request'))`, chatID(812), tenant.AccountID, tenant.UserID, chatID(810))
	return tenant, operator
}

func runDecision(t *testing.T, pool *sql.DB, request string, actor models.Identity, allocation string) string {
	t.Helper()
	var result string
	if err := pool.QueryRowContext(t.Context(), callDecision, request, actor.UserID, actor.AccountID, allocation).Scan(&result); err != nil {
		t.Fatal(db.WrapError("call package decision", err))
	}
	return result
}

func TestPackageDecisionRestrictedRoleAndConstraints(t *testing.T) {
	role := os.Getenv("TEST_AUDIT_ROLE")
	if role == "" {
		t.Skip("set TEST_AUDIT_ROLE for restricted package decisions")
	}
	dsn, pool := database(t)
	if err := Apply(t.Context(), dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	schemaVersion(t, pool, 10)
	tenant, operator := makeDecisionRows(t, pool)
	var schema string
	if err := pool.QueryRowContext(t.Context(), "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(db.WrapError("read test schema", err))
	}
	roleSQL := pgx.Identifier{role}.Sanitize()
	for _, query := range []string{
		"GRANT USAGE ON SCHEMA " + pgx.Identifier{schema}.Sanitize(),
		"GRANT SELECT ON package_requests, quota_allocations",
		"GRANT INSERT (id, account_id, requested_by, package_id, request_count, key_hash) ON package_requests",
	} {
		quotaExec(t, pool, query+" TO "+roleSQL)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(db.WrapError("parse test DSN", err))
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
			t.Error(db.WrapError("close restricted database", err))
		}
	})
	id, allocation := chatID(812), chatID(813)
	assertQuotaSQLState(t, limited, "42501", callDecision, id, operator.UserID, operator.AccountID, allocation)
	quotaExec(t, pool, "GRANT EXECUTE ON FUNCTION "+decisionSignature+" TO "+roleSQL)
	if result := runDecision(t, limited, id, tenant, allocation); result != "forbidden" {
		t.Fatalf("tenant owner can make a platform decision: %s", result)
	}
	for _, query := range []string{
		"INSERT INTO platform_package_managers(user_id) VALUES ($1)",
		"DELETE FROM platform_package_managers WHERE user_id=$1",
		"UPDATE platform_package_managers SET granted_at=now() WHERE user_id=$1",
		"SELECT * FROM platform_package_managers WHERE user_id=$1",
		"UPDATE package_requests SET status='approved' WHERE id=$1",
		"UPDATE package_requests SET reason='forged' WHERE id=$1",
		"DELETE FROM package_requests WHERE id=$1",
		"SELECT * FROM package_request_decisions WHERE request_id=$1",
		"INSERT INTO package_request_decisions(request_id) VALUES ($1)",
		"INSERT INTO quota_allocations(id) VALUES ($1)",
		"UPDATE quota_allocations SET request_count=200 WHERE id=$1",
		"DELETE FROM quota_allocations WHERE id=$1",
	} {
		assertQuotaSQLState(t, limited, "42501", query, id)
	}
	direct := `INSERT INTO quota_allocations (id,account_id,kind,package_id,request_count,package_request_id)
		VALUES ($1,$2,'purchased',$3,$4,$5)`
	assertQuotaSQLState(t, pool, "23503", direct, allocation, operator.AccountID, chatID(810), 40, id)
	assertQuotaSQLState(t, pool, "23503", direct, allocation, tenant.AccountID, chatID(811), 40, id)
	assertQuotaSQLState(t, pool, "23503", direct, allocation, tenant.AccountID, chatID(810), 50, id)
	assertQuotaSQLState(t, pool, "23503", direct, allocation, tenant.AccountID, chatID(810), 40, id)
	zeroPackageDecisions(t, pool)
	quotaExec(t, pool, "INSERT INTO platform_package_managers (user_id) VALUES ($1)", operator.UserID)

	hash := sha256.Sum256([]byte("approve"))
	input := models.PackageDecision{Status: "approved", BasisKind: "external_order", BasisReference: "ref-042"}
	apply := func(ctx context.Context, tx *sql.Tx) error {
		item, account, decided, replay, err := repository.NewPackages(limited).Decide(ctx, tx, id, operator.UserID, operator.AccountID, allocation, hash[:], input)
		if err != nil {
			return err
		}
		if item.Status != "approved" || item.Requests != 40 || account != tenant.AccountID || decided.IsZero() || replay {
			t.Errorf("wrong restricted-role decision: %+v %s %v %v", item, account, decided, replay)
		}
		return service.NewAudit(repository.NewAudit()).WriteInTx(ctx, tx, models.AuditActor{Type: "platform_admin", ID: operator.UserID}, models.AuditEvent{
			OperationID: item.ID, Scope: "tenant", AccountID: account, Action: "package.request_approved",
			EntityType: "package", EntityID: item.ID, Outcome: "success", OccurredAt: decided.UTC(), SourceService: "go-api",
		})
	}
	sqlState(t, db.WithTx(t.Context(), limited, apply), "42501")
	zeroPackageDecisions(t, pool)
	quotaExec(t, pool, "GRANT INSERT, SELECT ON audit_events TO "+roleSQL)
	if err := db.WithTx(t.Context(), limited, apply); err != nil {
		t.Fatal(err)
	}
	assertQuotaSQLState(t, pool, "23503", "UPDATE package_request_decisions SET allocation_id=$1 WHERE request_id=$2", chatID(814), id)
	assertQuotaSQLState(t, pool, "23503", "UPDATE package_requests SET status='rejected' WHERE id=$1", id)
	assertQuotaSQLState(t, pool, "23514", "UPDATE package_request_decisions SET basis_reference='forged@example.org' WHERE request_id=$1", id)
	rejectedID := chatID(815)
	quotaExec(t, pool, `INSERT INTO package_requests (id,account_id,requested_by,package_id,request_count,key_hash)
		VALUES ($1,$2,$3,$4,40,sha256('rejected-request'))`, rejectedID, tenant.AccountID, tenant.UserID, chatID(810))
	var result string
	err = pool.QueryRowContext(t.Context(), `SELECT result FROM decide_package_request(
		$1,$2,$3,sha256('reject'),'rejected','order_unconfirmed',NULL,NULL,NULL,NULL)`,
		rejectedID, operator.UserID, operator.AccountID).Scan(&result)
	if err != nil || result != "applied" {
		t.Fatalf("cannot record rejection: %s %v", result, db.WrapError("record package rejection", err))
	}
	assertQuotaSQLState(t, pool, "23503", direct, chatID(816), tenant.AccountID, chatID(810), 40, rejectedID)
	assertQuotaSQLState(t, pool, "23503", "UPDATE package_requests SET reason='invalid_request' WHERE id=$1", rejectedID)
	assertQuotaSQLState(t, pool, "23503", "UPDATE package_request_decisions SET reason='invalid_request' WHERE request_id=$1", rejectedID)
	quotaBalance(t, pool, tenant.AccountID, 65)
}

func TestPackageDecisionRoleRevocationOrdering(t *testing.T) {
	dsn, pool := database(t)
	if err := Apply(t.Context(), dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	_, operator := makeDecisionRows(t, pool)
	id, allocation := chatID(812), chatID(813)
	const revoke = "DELETE FROM platform_package_managers WHERE user_id=$1"
	quotaExec(t, pool, "INSERT INTO platform_package_managers (user_id) VALUES ($1)", operator.UserID)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	decision, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(db.WrapError("begin decision", err))
	}
	defer func() { _ = decision.Rollback() }()
	var result string
	if err := decision.QueryRowContext(ctx, callDecision, id, operator.UserID, operator.AccountID, allocation).Scan(&result); err != nil || result != "applied" {
		t.Fatalf("could not hold first decision: %s %v", result, db.WrapError("apply package decision", err))
	}
	revokeDone := make(chan error, 1)
	go func() {
		_, err := pool.ExecContext(ctx, revoke, operator.UserID)
		revokeDone <- db.WrapError("revoke platform package permission", err)
	}()
	waitForPackagePermissionLock(t, ctx, pool, decision)
	if err := decision.Commit(); err != nil {
		t.Fatal(db.WrapError("commit package decision before revoke", err))
	}
	if err := <-revokeDone; err != nil {
		t.Fatal(err)
	}
	if result := runDecision(t, pool, id, operator, allocation); result != "forbidden" {
		t.Fatalf("replay after revoke saw the saved result: %s", result)
	}

	quotaExec(t, pool, "INSERT INTO platform_package_managers (user_id) VALUES ($1)", operator.UserID)
	ctx2, cancel2 := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel2()
	revocation, err := pool.BeginTx(ctx2, nil)
	if err != nil {
		t.Fatal(db.WrapError("begin package permission revocation", err))
	}
	defer func() { _ = revocation.Rollback() }()
	if _, err := revocation.ExecContext(ctx2, revoke, operator.UserID); err != nil {
		t.Fatal(db.WrapError("hold revocation", err))
	}
	type decisionResult struct {
		status string
		err    error
	}
	replayDone := make(chan decisionResult, 1)
	go func() {
		var status string
		err := pool.QueryRowContext(ctx2, callDecision, id, operator.UserID, operator.AccountID, allocation).Scan(&status)
		replayDone <- decisionResult{status, db.WrapError("read queued package replay", err)}
	}()
	waitForPackagePermissionLock(t, ctx2, pool, revocation)
	if err := revocation.Commit(); err != nil {
		t.Fatal(db.WrapError("commit package permission revocation before replay", err))
	}
	if got := <-replayDone; got.err != nil || got.status != "forbidden" {
		t.Fatalf("queued replay bypassed revocation: %s %v", got.status, got.err)
	}
}

func waitForPackagePermissionLock(t *testing.T, ctx context.Context, pool *sql.DB, holder *sql.Tx) {
	t.Helper()
	var pid int
	if err := holder.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(db.WrapError("read platform permission lock owner", err))
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := pool.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND $1::int = ANY(pg_blocking_pids(pid))
		)`, pid).Scan(&blocked)
		if err != nil {
			t.Fatal(db.WrapError("observe lock on platform permission", err))
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}
