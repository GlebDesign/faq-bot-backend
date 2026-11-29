package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/handlers/dto"
)

const (
	packageOne       = "00000000-0000-4000-8000-000000000201"
	packageTwo       = "00000000-0000-4000-8000-000000000202"
	packageThree     = "00000000-0000-4000-8000-000000000203"
	requestsRoute    = "/api/v1/package-requests"
	requestRoute     = requestsRoute + "/{id}"
	packageBody      = `{"package_id":"` + packageOne + `"}`
	otherPackageBody = `{"package_id":"` + packageTwo + `"}`
)

func packageExec(t *testing.T, f *agentFixture, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(db.WrapError("prepare package HTTP database", err))
	}
}

func seedPackages(t *testing.T, f *agentFixture) {
	t.Helper()
	packageExec(t, f, `INSERT INTO quota_packages (id,name,request_count,available_until) VALUES
		($1,'Пакет A',100,NULL),($2,'Пакет B',200,now()+interval '1 day'),($3,'Истёкший',300,now()-interval '1 day')`,
		packageOne, packageTwo, packageThree)
}

func assertPackageResponse(t *testing.T, doc *openapi3.T, path, method string, r agentResponse, want int) {
	t.Helper()
	expectAgentStatus(t, r, want)
	responseContract(t, doc, path, method, &http.Response{StatusCode: r.status, Header: r.header, Body: io.NopCloser(bytes.NewReader(r.body))})
}

func TestPackageMethodNotAllowedContract(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	h := NewHandler(&Health{}, NewPackageHandler(nil, nil, agentOrigin))
	for _, route := range []struct{ path, pattern, allow string }{
		{"/api/v1/packages", "/api/v1/packages", "GET"},
		{"/api/v1/packages/balance", "/api/v1/packages/balance", "GET"},
		{requestsRoute, requestsRoute, "GET, POST"},
		{requestsRoute + "/" + packageOne, requestRoute, "GET, DELETE"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, route.path, nil))
		r := w.Result()
		got := r.Header.Get("Allow")
		allow := doc.Paths.Value(route.pattern).Get.Responses.Status(405).Value.Headers["Allow"].Value
		if r.StatusCode != http.StatusMethodNotAllowed || got != route.allow || !allow.Required {
			t.Errorf("%s: status=%d Allow=%q, want %q", route.path, r.StatusCode, got, route.allow)
		}
		if err := allow.Schema.Value.VisitJSON(got); err != nil {
			t.Error(err)
		}
		responseContract(t, doc, route.pattern, http.MethodPatch, r)
	}
}

func TestPackagesHTTPAccessAndPagination(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	f := newAgentFixture(t)
	owner := f.login(t, "packages-owner@example.org")
	admin := f.login(t, "packages-admin@example.org")
	other := f.login(t, "packages-other@example.org")
	packageExec(t, f, "INSERT INTO account_members (user_id,account_id,role) VALUES ($1,$2,'admin')",
		admin.identity.UserID, owner.identity.AccountID)
	hash := sha256.Sum256([]byte(admin.cookie.Value))
	packageExec(t, f, "UPDATE sessions SET account_id=$1 WHERE token_hash=$2", owner.identity.AccountID, hash[:])
	send := func(c agentClient, method, path, body, key string, headers map[string]string) agentResponse {
		return f.request(t, c, method, path, body, key, "", headers)
	}

	const catalog = "/api/v1/packages"
	const balance = catalog + "/balance"
	assertPackageResponse(t, doc, catalog, "GET", send(agentClient{}, "GET", catalog, "", "", nil), 401)
	empty := send(owner, "GET", catalog, "", "", nil)
	assertPackageResponse(t, doc, catalog, "GET", empty, 200)
	if string(empty.body) != "{\"items\":[],\"next_cursor\":null}\n" {
		t.Fatalf("empty package page: %s", empty.body)
	}
	seedPackages(t, f)
	first := send(admin, "GET", catalog+"?limit=1", "", "", nil)
	assertPackageResponse(t, doc, catalog, "GET", first, 200)
	page := decodeAgentResponse[dto.PackagePage](t, first)
	if len(page.Items) != 1 || page.Items[0].ID != packageOne || page.NextCursor == nil {
		t.Fatalf("unexpected first catalog page: %+v", page)
	}
	next := "?limit=1&cursor=" + url.QueryEscape(*page.NextCursor)
	assertPackageResponse(t, doc, catalog, "GET", send(other, "GET", catalog+next, "", "", nil), 400)
	second := send(owner, "GET", catalog+next, "", "", nil)
	assertPackageResponse(t, doc, catalog, "GET", second, 200)
	page = decodeAgentResponse[dto.PackagePage](t, second)
	if len(page.Items) != 1 || page.Items[0].ID != packageTwo || page.NextCursor != nil {
		t.Fatalf("expired package appeared in catalog: %+v", page)
	}
	agent := createChatAgent(t, f, owner, "quota-agent")
	conversation := createChatConversation(t, f, owner, agent, "quota-conversation")
	for _, key := range []string{"active", "consumed"} {
		expectAgentStatus(t, send(owner, "POST", "/api/v1/agents/"+agent+"/test-chat/messages",
			chatBody(conversation.ID, key), key, nil), 202)
	}
	packageExec(t, f, `INSERT INTO quota_reservations
		(ai_request_id, account_id, allocation_id, state, reserved_at, deadline_at, finalized_at)
		SELECT r.id, r.account_id, a.id, CASE WHEN r.idempotency_key='active' THEN 'active' ELSE 'consumed' END,
		       now(), now()+interval '1 hour', CASE WHEN r.idempotency_key='consumed' THEN now() END
		FROM ai_requests r JOIN quota_allocations a ON a.account_id=r.account_id WHERE r.account_id=$1`, owner.identity.AccountID)
	packageExec(t, f, `INSERT INTO quota_usage_events (operation_id, ai_request_id, account_id)
		SELECT ai_request_id, ai_request_id, account_id FROM quota_reservations WHERE account_id=$1 AND state='consumed'`, owner.identity.AccountID)
	b := send(admin, "GET", balance, "", "", nil)
	assertPackageResponse(t, doc, balance, "GET", b, 200)
	got := decodeAgentResponse[dto.Balance](t, b)
	if got.AccountID != owner.identity.AccountID || got.RemainingRequests != 23 || got.ReservedRequests != 1 ||
		got.ExpiresAt == nil || got.Allocations.ActiveCount != 1 || got.Allocations.ActiveRequests != 25 || got.Usage.ConsumedRequests != 1 {
		t.Fatalf("unexpected balance: %+v", got)
	}

	for _, spoofed := range []string{
		strings.TrimSuffix(packageBody, "}") + `,"account_id":"` + other.identity.AccountID + `"}`,
		strings.TrimSuffix(packageBody, "}") + `,"role":"owner"}`,
		strings.TrimSuffix(packageBody, "}") + `,"package_id":"` + packageTwo + `"}`,
	} {
		assertPackageResponse(t, doc, requestsRoute, "POST", send(owner, "POST", requestsRoute, spoofed, "invalid", nil), 400)
	}
	assertPackageResponse(t, doc, requestsRoute, "POST", send(owner, "POST", requestsRoute, packageBody, "", nil), 400)
	assertPackageResponse(t, doc, requestsRoute, "POST", send(owner, "POST", requestsRoute, packageBody, "invalid", map[string]string{"Origin": "https://other.invalid"}), 403)
	assertPackageResponse(t, doc, requestsRoute, "POST", send(owner, "POST", requestsRoute, packageBody, "invalid", map[string]string{"X-CSRF-Token": ""}), 403)
	assertPackageResponse(t, doc, requestsRoute, "POST", send(owner, "POST", requestsRoute,
		`{"package_id":"`+packageThree+`"}`, "expired", nil), 404)

	firstRequest := send(owner, "POST", requestsRoute, packageBody, "shared", nil)
	assertPackageResponse(t, doc, requestsRoute, "POST", firstRequest, 201)
	created := decodeAgentResponse[dto.PackageRequest](t, firstRequest)
	if created.Status != "pending" || created.PackageID != packageOne || created.Requests != 100 || created.Reason != nil || created.CreatedAt == "" {
		t.Fatalf("unexpected request: %+v", created)
	}
	path := requestsRoute + "/" + created.ID
	assertPackageResponse(t, doc, requestRoute, "GET", send(admin, "GET", path, "", "", nil), 200)
	assertPackageResponse(t, doc, requestRoute, "GET", send(other, "GET", path, "", "",
		map[string]string{"X-Role": "owner", "X-Account-ID": owner.identity.AccountID}), 404)
	assertPackageResponse(t, doc, requestRoute, "DELETE", send(other, "DELETE", path, "", "", nil), 404)
	assertPackageResponse(t, doc, requestRoute, "DELETE", send(admin, "DELETE", path, "", "", map[string]string{"X-CSRF-Token": "wrong"}), 403)
	assertPackageResponse(t, doc, requestRoute, "DELETE", send(admin, "DELETE", path, "{}", "", nil), 400)
	sameTenant := send(admin, "POST", requestsRoute, otherPackageBody, "shared", nil)
	assertPackageResponse(t, doc, requestsRoute, "POST", sameTenant, 201)
	adminID := decodeAgentResponse[dto.PackageRequest](t, sameTenant).ID
	packageExec(t, f, "UPDATE package_requests SET created_at='2026-11-28 12:00Z' WHERE account_id=$1", owner.identity.AccountID)
	firstID, secondID := created.ID, adminID
	if adminID > created.ID {
		firstID, secondID = adminID, created.ID
	}
	assertPackageResponse(t, doc, requestsRoute, "POST", send(other, "POST", requestsRoute, otherPackageBody, "shared", nil), 201)
	r := send(admin, "GET", requestsRoute+"?limit=1", "", "", nil)
	assertPackageResponse(t, doc, requestsRoute, "GET", r, 200)
	requestPage := decodeAgentResponse[dto.PackageRequestPage](t, r)
	if requestPage.NextCursor == nil || len(requestPage.Items) != 1 || requestPage.Items[0].ID != firstID {
		t.Fatalf("unexpected first request page: %+v", requestPage)
	}
	cursor := *requestPage.NextCursor
	next = "?limit=1&cursor=" + url.QueryEscape(cursor)
	assertPackageResponse(t, doc, requestsRoute, "GET", send(other, "GET", requestsRoute+next, "", "", nil), 400)
	assertPackageResponse(t, doc, catalog, "GET", send(owner, "GET", catalog+next, "", "", nil), 400)
	payload, signature, ok := strings.Cut(cursor, ".")
	if !ok || signature == "" {
		t.Fatal("request cursor has no signature")
	}
	changed := "A"
	if strings.HasPrefix(signature, changed) {
		changed = "B"
	}
	tampered := payload + "." + changed + signature[1:]
	assertPackageResponse(t, doc, requestsRoute, "GET", send(owner, "GET", requestsRoute+"?cursor="+url.QueryEscape(tampered), "", "", nil), 400)
	r = send(owner, "GET", requestsRoute+next, "", "", nil)
	assertPackageResponse(t, doc, requestsRoute, "GET", r, 200)
	requestPage = decodeAgentResponse[dto.PackageRequestPage](t, r)
	if requestPage.NextCursor != nil || len(requestPage.Items) != 1 || requestPage.Items[0].ID != secondID || requestPage.Items[0].CreatedAt != "2026-11-28T12:00:00Z" {
		t.Fatalf("unexpected scoped second request page: %+v", requestPage)
	}
	assertUnchangedBalance := func(step string) {
		t.Helper()
		unchanged := send(admin, "GET", balance, "", "", nil)
		assertPackageResponse(t, doc, balance, "GET", unchanged, 200)
		if !bytes.Equal(unchanged.body, b.body) {
			t.Fatalf("%s: balance changed from %s to %s", step, b.body, unchanged.body)
		}
	}
	assertUnchangedBalance("after request")
	assertPackageResponse(t, doc, requestRoute, "DELETE", send(admin, "DELETE", path, "", "", nil), 200)
	assertUnchangedBalance("after cancellation")
	expectAgentStatus(t, send(owner, "PATCH", "/api/v1/platform/package-requests/"+created.ID, `{"status":"approved"}`, "shared", nil), 403)
}

func TestPackageRequestsHTTPReplayAndAudit(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	f := newAgentFixture(t)
	owner := f.login(t, "packages-replay@example.org")
	seedPackages(t, f)
	send := func(method, path, body, key string) agentResponse {
		return f.request(t, owner, method, path, body, key, "", map[string]string{"X-Request-ID": "client-request-id"})
	}
	type result struct {
		response agentResponse
		err      error
	}
	run := func(method, path, body, key string) []agentResponse {
		t.Helper()
		const n = 6
		start := make(chan struct{})
		results := make(chan result, n)
		for range n {
			go func() {
				<-start
				r, err := f.doRequest(t.Context(), owner, method, path, body, key, "", map[string]string{"X-Request-ID": "client-request-id"})
				results <- result{r, err}
			}()
		}
		close(start)
		out := make([]agentResponse, 0, n)
		for range n {
			item := <-results
			if item.err != nil {
				t.Error(item.err)
			}
			out = append(out, item.response)
		}
		if t.Failed() {
			t.FailNow()
		}
		return out
	}
	created := run("POST", requestsRoute, packageBody, "replayed")
	original := decodeAgentResponse[dto.PackageRequest](t, created[0])
	for _, r := range created {
		assertPackageResponse(t, doc, requestsRoute, "POST", r, 201)
		if !bytes.Equal(r.body, created[0].body) {
			t.Fatal("concurrent create changed the original response")
		}
	}
	assertPackageResponse(t, doc, requestsRoute, "POST", send("POST", requestsRoute, otherPackageBody, "replayed"), 409)
	packageExec(t, f, "UPDATE quota_packages SET available_until=now(), request_count=999 WHERE id=$1", packageOne)
	assertPackageResponse(t, doc, requestsRoute, "POST", send("POST", requestsRoute, packageBody, "new-key"), 404)
	path := requestsRoute + "/" + original.ID
	cancelled := run("DELETE", path, "", "")
	for _, r := range cancelled {
		assertPackageResponse(t, doc, requestRoute, "DELETE", r, 200)
		out := decodeAgentResponse[dto.PackageRequest](t, r)
		if out.ID != original.ID || out.Status != "cancelled" || out.Requests != 100 || out.CreatedAt != original.CreatedAt {
			t.Fatalf("unexpected cancellation: %+v", out)
		}
	}
	replay := send("POST", requestsRoute, packageBody, "replayed")
	assertPackageResponse(t, doc, requestsRoute, "POST", replay, 201)
	if !bytes.Equal(replay.body, created[0].body) || f.count(t, "package_requests") != 1 || f.count(t, "audit_events") != 2 {
		t.Fatal("replay changed the original response, request count or audit")
	}
	rows, err := f.pool.QueryContext(t.Context(), `SELECT action, actor_id, account_id, entity_id, outcome, metadata, request_id
		FROM audit_events ORDER BY action`)
	if err != nil {
		t.Fatal(db.WrapError("read package audit", err))
	}
	defer func() { _ = rows.Close() }()
	for i, expected := range []struct{ action, outcome, status string }{
		{"package.request_cancelled", "success", "cancelled"}, {"package.requested", "pending", "pending"},
	} {
		var action, actor, account, entity, outcome, requestID string
		var metadata []byte
		if !rows.Next() {
			t.Fatalf("audit event %d missing", i)
		}
		if err := rows.Scan(&action, &actor, &account, &entity, &outcome, &metadata, &requestID); err != nil {
			t.Fatal(db.WrapError("read package audit row", err))
		}
		var fields map[string]string
		if err := json.Unmarshal(metadata, &fields); err != nil {
			t.Fatal(err)
		}
		if action != expected.action || actor != owner.identity.UserID || account != owner.identity.AccountID ||
			entity != original.ID || outcome != expected.outcome || len(fields) != 2 ||
			fields["package_id"] != packageOne || fields["new_status"] != expected.status ||
			!requestIDPattern.MatchString(requestID) || requestID == "client-request-id" {
			t.Fatalf("wrong stored package audit event: %s %v", action, fields)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(db.WrapError("iterate package audit events", err))
	}
}

func TestPackageRequestsHTTPRollBackOnAuditFailure(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	f := newAgentFixture(t)
	owner := f.login(t, "packages-audit@example.org")
	seedPackages(t, f)
	send := func(method, path, body, key string) agentResponse {
		return f.request(t, owner, method, path, body, key, "", nil)
	}

	packageExec(t, f, "ALTER TABLE audit_events ADD CONSTRAINT fail_requested CHECK (action <> 'package.requested')")
	assertPackageResponse(t, doc, requestsRoute, "POST", send("POST", requestsRoute, packageBody, "retry"), 500)
	if f.count(t, "package_requests") != 0 || f.count(t, "audit_events") != 0 {
		t.Fatal("failed audit did not roll creation back")
	}
	packageExec(t, f, "ALTER TABLE audit_events DROP CONSTRAINT fail_requested")
	r := send("POST", requestsRoute, packageBody, "retry")
	assertPackageResponse(t, doc, requestsRoute, "POST", r, 201)
	created := decodeAgentResponse[dto.PackageRequest](t, r)
	path := requestsRoute + "/" + created.ID
	packageExec(t, f, "ALTER TABLE audit_events ADD CONSTRAINT fail_cancelled CHECK (action <> 'package.request_cancelled')")
	assertPackageResponse(t, doc, requestRoute, "DELETE", send("DELETE", path, "", ""), 500)
	got := send("GET", path, "", "")
	if !bytes.Equal(r.body, got.body) || f.count(t, "audit_events") != 1 {
		t.Fatalf("failed audit did not roll cancellation back: %s", got.body)
	}
	packageExec(t, f, "ALTER TABLE audit_events DROP CONSTRAINT fail_cancelled")
	for _, status := range []string{"approved", "rejected"} {
		packageExec(t, f, "UPDATE package_requests SET status=$1 WHERE id=$2", status, created.ID)
		assertPackageResponse(t, doc, requestRoute, "DELETE", send("DELETE", path, "", ""), 409)
	}
	if f.count(t, "audit_events") != 1 {
		t.Fatal("cancelling terminal state wrote an audit event")
	}
}
