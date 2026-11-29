package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

const decisionRoute = "/api/v1/platform/package-requests/"
const approveOrder = `{"status":"approved","basis":{"kind":"external_order","order_id":"ord_test-42.1"}}`
const approveManual = `{"status":"approved","basis":{"kind":"manual_grant","service_code":"demo","reference_id":"00000000-0000-4000-8000-000000000241"}}`
const rejectOrder = `{"status":"rejected","reason":"order_unconfirmed"}`

func TestPlatformPackageDecisionMethod(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	h := NewHandler(&Health{}, NewPackageHandler(nil, nil, agentOrigin))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, decisionRoute+packageOne, nil))
	r := w.Result()
	if r.StatusCode != 405 || r.Header.Get("Allow") != "PATCH" {
		t.Fatalf("status %d Allow %q", r.StatusCode, r.Header.Get("Allow"))
	}
	responseContract(t, doc, decisionRoute+"{id}", "PATCH", r)
}

func makePackageRequest(t *testing.T, f *agentFixture, c agentClient, key string) string {
	t.Helper()
	r := f.request(t, c, "POST", requestsRoute, packageBody, key, "", nil)
	expectAgentStatus(t, r, 201)
	return decodeAgentResponse[dto.PackageRequest](t, r).ID
}

func usePackageDecisionWriter(t *testing.T, f *agentFixture, audit service.AuditWriter) {
	t.Helper()
	f.server.Close()
	packages := service.NewPackages(f.pool, repository.NewPackages(f.pool), repository.NewQuota(f.pool), audit, agentCursorKey)
	f.server = httptest.NewServer(NewHandler(&Health{}, NewPackageHandler(f.auth, packages, agentOrigin)))
	t.Cleanup(f.server.Close)
}

func assertDecisionRows(t *testing.T, f *agentFixture, id, status string, allocations, decisions, audited int) {
	t.Helper()
	var gotStatus string
	var gotAllocations, gotDecisions, gotAudited int
	err := f.pool.QueryRowContext(t.Context(), `
		SELECT status,
		  (SELECT count(*) FROM quota_allocations WHERE package_request_id = $1),
		  (SELECT count(*) FROM package_request_decisions WHERE request_id = $1),
		  (SELECT count(*) FROM audit_events WHERE entity_id = $1::uuid::text AND action IN ('package.request_approved','package.request_rejected'))
		FROM package_requests WHERE id = $1`, id).Scan(&gotStatus, &gotAllocations, &gotDecisions, &gotAudited)
	if err != nil {
		t.Fatal(db.WrapError("read durable package decision", err))
	}
	if gotStatus != status || gotAllocations != allocations || gotDecisions != decisions || gotAudited != audited {
		t.Fatalf("status %s, allocations %d, decisions %d, audit %d, want %s %d %d %d",
			gotStatus, gotAllocations, gotDecisions, gotAudited, status, allocations, decisions, audited)
	}
}

func TestPlatformPackageDecisionHTTP(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	f := newAgentFixture(t)
	owner := f.login(t, "decision-owner@example.org")
	operator := f.login(t, "decision-operator@example.org")
	packageExec(t, f, "INSERT INTO account_members(user_id,account_id,role) VALUES ($1,$2,'admin')", operator.identity.UserID, owner.identity.AccountID)
	admin := operator
	adminToken := sha256.Sum256([]byte(admin.cookie.Value))
	packageExec(t, f, "UPDATE sessions SET account_id=$1 WHERE token_hash=$2", owner.identity.AccountID, adminToken[:])
	seedPackages(t, f)
	id := makePackageRequest(t, f, owner, "first-package")
	second := makePackageRequest(t, f, owner, "second-package")
	third := makePackageRequest(t, f, owner, "third-package")
	fourth := makePackageRequest(t, f, owner, "fourth-package")
	packageExec(t, f, "UPDATE sessions SET account_id=$1 WHERE token_hash=$2", operator.identity.AccountID, adminToken[:])
	send := func(c agentClient, path, body, key string, headers map[string]string, status int) agentResponse {
		t.Helper()
		r := f.request(t, c, "PATCH", decisionRoute+path, body, key, "", headers)
		assertPackageResponse(t, doc, decisionRoute+"{id}", "PATCH", r, status)
		return r
	}
	conflict := func(path, body, key, code string) {
		t.Helper()
		r := send(operator, path, body, key, nil, 409)
		if got := decodeAgentResponse[dto.APIError](t, r).Code; got != code {
			t.Fatalf("conflict code %q, want %q", got, code)
		}
	}
	send(agentClient{}, id, approveOrder, "approve", nil, 401)
	send(owner, id, approveOrder, "approve", map[string]string{"X-Role": "platform_admin"}, 403)
	packageExec(t, f, "UPDATE sessions SET account_id=$1 WHERE token_hash=$2", owner.identity.AccountID, adminToken[:])
	send(admin, id, approveOrder, "approve", nil, 403)
	packageExec(t, f, "UPDATE sessions SET account_id=$1 WHERE token_hash=$2", operator.identity.AccountID, adminToken[:])
	send(owner, "missing", "", "", nil, 403)
	packageExec(t, f, "INSERT INTO platform_package_managers(user_id) VALUES ($1)", operator.identity.UserID)
	send(operator, id, approveOrder, "approve", map[string]string{"Origin": "https://other.invalid"}, 403)
	send(operator, id, approveOrder, "approve", map[string]string{"X-CSRF-Token": "wrong"}, 403)
	send(operator, id, approveOrder, "", nil, 400)
	send(operator, id+"?account_id=forged", approveOrder, "approve", nil, 400)
	send(operator, "invalid-id", approveOrder, "approve", nil, 404)
	send(operator, packageThree, approveOrder, "approve", nil, 404)
	for _, invalid := range []string{
		`{"status":"approved","basis":{"kind":"external_order","order_id":"test@example.org"}}`,
		`{"status":"approved","basis":{"kind":"manual_grant","service_code":"demo","reference_id":"https://example.invalid/123"}}`,
		`{"status":"approved","basis":{"kind":"manual_grant","service_code":"other","reference_id":"00000000-0000-4000-8000-000000000241"}}`,
		`{"status":"approved","basis":{"kind":"external_order","order_id":"ord","order_id":"duplicate"}}`,
		`{"status":"approved","status":"rejected","reason":"order_unconfirmed"}`,
		`{"status":"rejected","reason":"order_unconfirmed","account_id":"other"}`,
		`{"status":"rejected","reason":"order_unconfirmed","basis":null}`,
		`{"status":"rejected","reason":"Свободный текст"}`,
		`{"status":"rejected","reason":"order_unconfirmed"}{}`,
		strings.Repeat(" ", 4096) + approveOrder,
	} {
		send(operator, id, invalid, "approve", nil, 400)
	}
	assertDecisionRows(t, f, id, "pending", 0, 0, 0)
	packageExec(t, f, "UPDATE quota_packages SET request_count=999, name='Переименован', available_until=now() WHERE id=$1", packageOne)
	r := send(operator, id, approveOrder, "approve", map[string]string{"X-Request-ID": "client-request-id"}, 200)
	got := decodeAgentResponse[dto.PackageDecisionResult](t, r)
	if got.Replayed || got.Status != "approved" || got.Reason != nil || got.Requests != 100 || strings.Contains(string(r.body), "ord_test") {
		t.Fatalf("unexpected approval: %s", r.body)
	}
	assertDecisionRows(t, f, id, "approved", 1, 1, 1)
	var granted, targetAccount, sourceAccount, actor, actorType, auditID, metadata string
	var sameTime bool
	var quantity int
	var storedHash []byte
	err := f.pool.QueryRowContext(t.Context(), `
		SELECT a.kind, a.account_id, d.actor_account_id, e.actor_id, e.actor_type, e.request_id, e.metadata::text,
		       a.granted_at=d.decided_at AND d.decided_at=e.occurred_at, a.request_count, d.key_hash
		  FROM package_request_decisions d
		  JOIN quota_allocations a ON a.id=d.allocation_id
		  JOIN audit_events e ON e.entity_id=d.request_id::text AND e.action='package.request_approved'
		  WHERE d.request_id=$1 AND e.account_id=a.account_id AND e.scope='tenant' AND d.actor_id::text=e.actor_id`, id).
		Scan(&granted, &targetAccount, &sourceAccount, &actor, &actorType, &auditID, &metadata, &sameTime, &quantity, &storedHash)
	if err != nil {
		t.Fatal(db.WrapError("read scoped package approval audit", err))
	}
	keyHash := sha256.Sum256([]byte("approve"))
	if granted != "purchased" || targetAccount != owner.identity.AccountID || sourceAccount != operator.identity.AccountID ||
		actor != operator.identity.UserID || actorType != "platform_admin" || !sameTime || quantity != 100 ||
		auditID == "client-request-id" || !strings.Contains(metadata, sourceAccount) || strings.Contains(metadata, "ord_test") ||
		string(storedHash) != string(keyHash[:]) {
		t.Fatal("wrong allocation, hash or cross-tenant audit")
	}
	for _, pair := range []struct {
		client agentClient
		want   int64
	}{{owner, 125}, {operator, 25}} {
		b := f.request(t, pair.client, "GET", "/api/v1/packages/balance", "", "", "", nil)
		expectAgentStatus(t, b, 200)
		if got := decodeAgentResponse[dto.Balance](t, b).RemainingRequests; got != pair.want {
			t.Fatalf("remaining requests %d, want %d", got, pair.want)
		}
	}

	usePackageDecisionWriter(t, f, f.audit)
	replay := send(operator, id, `{ "basis": {"order_id":"ord_test-42.1", "kind":"external_order"},"status":"approved" }`, "approve", nil, 200)
	replayed := decodeAgentResponse[dto.PackageDecisionResult](t, replay)
	if !replayed.Replayed || replayed.PackageRequest != got.PackageRequest {
		t.Fatalf("durable replay changed approval: %s", replay.body)
	}
	assertDecisionRows(t, f, id, "approved", 1, 1, 1)
	conflict(second, approveOrder, "approve", "idempotency_conflict")
	conflict(id, rejectOrder, "approve", "idempotency_conflict")
	conflict(id, strings.Replace(approveOrder, "ord_test-42.1", "ord_test-42.2", 1), "approve", "idempotency_conflict")
	conflict(id, approveOrder, "new-key", "conflict")
	packageExec(t, f, "INSERT INTO platform_package_managers(user_id) VALUES ($1)", owner.identity.UserID)
	otherOrder := strings.Replace(approveOrder, "ord_test-42.1", "ord_test-43.1", 1)
	if independent := decodeAgentResponse[dto.PackageDecisionResult](t, send(owner, fourth, otherOrder, "approve", nil, 200)); independent.Replayed || independent.ID != fourth {
		t.Fatalf("different operator did not record an independent decision: %+v", independent)
	}
	assertDecisionRows(t, f, fourth, "approved", 1, 1, 1)
	send(operator, second, approveManual, "manual", nil, 200)
	conflict(second, strings.Replace(approveManual, `"demo"`, `"support"`, 1), "manual", "idempotency_conflict")
	conflict(second, strings.Replace(approveManual, "000000000241", "000000000242", 1), "manual", "idempotency_conflict")
	assertDecisionRows(t, f, second, "approved", 1, 1, 1)
	r = send(operator, third, rejectOrder, "reject", nil, 200)
	rejection := decodeAgentResponse[dto.PackageDecisionResult](t, r)
	if rejection.Replayed || rejection.Status != "rejected" || rejection.Reason == nil || *rejection.Reason != "order_unconfirmed" {
		t.Fatalf("unexpected rejection: %s", r.body)
	}
	r = send(operator, third, rejectOrder, "reject", nil, 200)
	rejectedReplay := decodeAgentResponse[dto.PackageDecisionResult](t, r)
	if !rejectedReplay.Replayed || rejectedReplay.ID != rejection.ID || rejectedReplay.Status != rejection.Status ||
		rejectedReplay.CreatedAt != rejection.CreatedAt || rejectedReplay.PackageID != rejection.PackageID ||
		rejectedReplay.Requests != rejection.Requests || rejectedReplay.Reason == nil || *rejectedReplay.Reason != *rejection.Reason {
		t.Fatalf("replay changed rejection: %s", r.body)
	}
	conflict(third, strings.Replace(rejectOrder, "order_unconfirmed", "invalid_request", 1), "reject", "idempotency_conflict")
	r = f.request(t, owner, "GET", requestsRoute+"/"+third, "", "", "", nil)
	assertPackageResponse(t, doc, requestRoute, "GET", r, 200)
	tenant := decodeAgentResponse[dto.PackageRequest](t, r)
	if tenant.Reason == nil || *tenant.Reason != *rejection.Reason || tenant.Status != "rejected" {
		t.Fatalf("wrong tenant outcome: %s", r.body)
	}
	assertDecisionRows(t, f, third, "rejected", 0, 1, 1)
	packageExec(t, f, "DELETE FROM platform_package_managers WHERE user_id=$1", operator.identity.UserID)
	for _, path := range []string{id, third, "missing"} {
		send(operator, path, approveOrder, "approve", nil, 403)
	}
}

func TestPlatformPackageDecisionRaces(t *testing.T) {
	f := newAgentFixture(t)
	owner := f.login(t, "race-owner@example.org")
	operator := f.login(t, "race-operator@example.org")
	seedPackages(t, f)
	packageExec(t, f, "INSERT INTO platform_package_managers(user_id) VALUES ($1)", operator.identity.UserID)
	type op struct{ method, body, key string }
	for _, scenario := range []struct {
		name           string
		a, b           op
		same, distinct bool
	}{
		{"same-decision", op{"PATCH", approveOrder, "same"}, op{"PATCH", approveOrder, "same"}, true, false},
		{"approve-approve", op{"PATCH", approveOrder, "approve-1"}, op{"PATCH", approveOrder, "approve-2"}, false, false},
		{"approve-reject", op{"PATCH", approveOrder, "approve-3"}, op{"PATCH", rejectOrder, "reject-1"}, false, false},
		{"approve-cancel", op{"PATCH", approveOrder, "approve-4"}, op{"DELETE", "", ""}, false, false},
		{"distinct-requests", op{"PATCH", approveOrder, "shared-key"}, op{"PATCH", approveOrder, "shared-key"}, false, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			id := makePackageRequest(t, f, owner, scenario.name)
			ids := [2]string{id, id}
			conflictCode := "conflict"
			if scenario.distinct {
				ids[1] = makePackageRequest(t, f, owner, scenario.name+"-other")
				conflictCode = "idempotency_conflict"
			}
			start := make(chan struct{})
			type result struct {
				response agentResponse
				err      error
			}
			out := make(chan result, 2)
			for i, in := range []op{scenario.a, scenario.b} {
				go func() {
					<-start
					id := ids[i]
					client, path := operator, decisionRoute+id
					if in.method == "DELETE" {
						client, path = owner, requestsRoute+"/"+id
					}
					r, err := f.doRequest(t.Context(), client, in.method, path, in.body, in.key, "", nil)
					out <- result{r, err}
				}()
			}
			close(start)
			success, conflict, replay, status := 0, 0, 0, ""
			var winner string
			for range 2 {
				got := <-out
				if got.err != nil {
					t.Fatal(got.err)
				}
				switch got.response.status {
				case 200:
					success++
					item := decodeAgentResponse[dto.PackageDecisionResult](t, got.response)
					status = item.Status
					winner = item.ID
					if item.Replayed {
						replay++
					}
				case 409:
					conflict++
					if code := decodeAgentResponse[dto.APIError](t, got.response).Code; code != conflictCode {
						t.Fatalf("conflict code %q, want %q", code, conflictCode)
					}
				default:
					t.Fatalf("unexpected decision response: %d %s", got.response.status, got.response.body)
				}
			}
			if scenario.distinct {
				if winner != ids[0] && winner != ids[1] {
					t.Fatalf("unexpected winning request %q", winner)
				}
				for _, candidate := range ids {
					if candidate != winner {
						assertDecisionRows(t, f, candidate, "pending", 0, 0, 0)
					}
				}
				id = winner
			}
			if scenario.same && (success != 2 || replay != 1) || !scenario.same && (success != 1 || conflict != 1) {
				t.Fatalf("success %d, replay %d, conflict %d", success, replay, conflict)
			}
			switch status {
			case "approved":
				assertDecisionRows(t, f, id, status, 1, 1, 1)
			case "rejected":
				assertDecisionRows(t, f, id, status, 0, 1, 1)
			case "cancelled":
				assertDecisionRows(t, f, id, status, 0, 0, 0)
			default:
				t.Fatalf("unexpected terminal status: %s", status)
			}
		})
	}
}

type decisionAuditFault func(context.Context, *sql.Tx, models.AuditActor, models.AuditEvent) error

func (f decisionAuditFault) WriteInTx(ctx context.Context, tx *sql.Tx, actor models.AuditActor, event models.AuditEvent) error {
	return f(ctx, tx, actor, event)
}

func TestPlatformPackageDecisionRollback(t *testing.T) {
	f := newAgentFixture(t)
	owner := f.login(t, "fault-owner@example.org")
	operator := f.login(t, "fault-operator@example.org")
	seedPackages(t, f)
	packageExec(t, f, "INSERT INTO platform_package_managers(user_id) VALUES ($1)", operator.identity.UserID)
	id := makePackageRequest(t, f, owner, "fault-package")
	try := func(status int) {
		t.Helper()
		r := f.request(t, operator, "PATCH", decisionRoute+id, approveOrder, "fault-approval", "", nil)
		expectAgentStatus(t, r, status)
	}
	packageExec(t, f, "ALTER TABLE audit_events ADD CONSTRAINT fail_decision_audit CHECK (action <> 'package.request_approved')")
	try(500)
	assertDecisionRows(t, f, id, "pending", 0, 0, 0)
	packageExec(t, f, "ALTER TABLE audit_events DROP CONSTRAINT fail_decision_audit")
	packageExec(t, f, `CREATE FUNCTION fail_decision_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'test commit failure'; END;
		$$`)
	packageExec(t, f, `CREATE CONSTRAINT TRIGGER fail_decision_commit AFTER INSERT ON package_request_decisions
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_decision_commit()`)
	try(500)
	assertDecisionRows(t, f, id, "pending", 0, 0, 0)
	packageExec(t, f, "DROP TRIGGER fail_decision_commit ON package_request_decisions")
	terminated := make(chan bool, 1)
	usePackageDecisionWriter(t, f, decisionAuditFault(func(ctx context.Context, tx *sql.Tx, actor models.AuditActor, event models.AuditEvent) error {
		if err := f.audit.WriteInTx(ctx, tx, actor, event); err != nil {
			return err
		}
		var pid int
		if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			return db.WrapError("read test transaction pid", err)
		}
		var stopped bool
		err := f.pool.QueryRowContext(ctx, "SELECT pg_terminate_backend($1,2000)", pid).Scan(&stopped)
		terminated <- err == nil && stopped
		if err == nil && !stopped {
			return errors.New("test database connection survived termination")
		}
		return db.WrapError("terminate test transaction", err)
	}))
	try(500)
	select {
	case ok := <-terminated:
		if !ok {
			t.Fatal("test did not terminate the database transaction")
		}
	default:
		t.Fatal("test did not reach the fault after writing the audit")
	}
	assertDecisionRows(t, f, id, "pending", 0, 0, 0)
	usePackageDecisionWriter(t, f, f.audit)
	try(200)
	assertDecisionRows(t, f, id, "approved", 1, 1, 1)
}
