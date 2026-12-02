package handlers

import (
	"bytes"
	"crypto/sha256"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"faqbot/backend/internal/handlers/dto"
)

func TestAuditReadHTTPSQL(t *testing.T) {
	f := newAgentFixture(t)
	doc := contract(t, "openapi.yaml")
	owner := f.login(t, "audit-owner@example.org")
	other := f.login(t, "audit-other@example.org")
	const listPath = "/api/v1/audit-events"
	const detailPath = listPath + "/{id}"
	get := func(t *testing.T, client agentClient, path, contractPath string, status int) agentResponse {
		t.Helper()
		response := f.request(t, client, http.MethodGet, path, "", "", "", map[string]string{"X-Request-ID": "external-value"})
		expectAgentStatus(t, response, status)
		responseContract(t, doc, contractPath, http.MethodGet, &http.Response{
			StatusCode: response.status, Header: response.header, Body: io.NopCloser(bytes.NewReader(response.body)),
		})
		return response
	}
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		if _, err := f.pool.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	setRole := func(t *testing.T, client agentClient, role string, auditRead bool) {
		t.Helper()
		exec(t, `UPDATE account_members SET role=$1, audit_read=$2 WHERE account_id=$3 AND user_id=$4`,
			role, auditRead, client.identity.AccountID, client.identity.UserID)
	}

	get(t, agentClient{}, listPath, listPath, http.StatusUnauthorized)
	empty := decodeAgentResponse[dto.AuditPage](t, get(t, owner, listPath, listPath, http.StatusOK))
	if empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != nil {
		t.Fatalf("unexpected empty page: %+v", empty)
	}

	const id1 = "00000000-0000-4000-8000-000000000001"
	const id2 = "00000000-0000-4000-8000-000000000002"
	const id3 = "00000000-0000-4000-8000-000000000003"
	const olderID = "00000000-0000-4000-8000-000000000004"
	const foreignID = "00000000-0000-4000-8000-000000000005"
	const missingID = "00000000-0000-4000-8000-000000000006"
	recorded := time.Date(2026, 12, 2, 12, 0, 0, 123456000, time.UTC)
	longRequestID := "go-api:" + strings.Repeat("x", 121)
	seed := func(t *testing.T, client agentClient, id string, storedAt time.Time, actorType string, actorID, resourceID, requestID *string) {
		t.Helper()
		exec(t, `INSERT INTO audit_events (id, event_key, scope, account_id, actor_type, actor_id, action, entity_type,
			entity_id, request_id, outcome, occurred_at, recorded_at, trace_id, source_service, metadata)
			VALUES ($1::uuid, repeat('0',63) || right($1::uuid::text,1), 'tenant', $2, $3, $4, 'security.suspicious_activity', 'security',
			$5, $6, 'denied', $7, $8, 'trace-private', 'go-api', '{"denial_code":"forbidden"}')`,
			id, client.identity.AccountID, actorType, actorID, resourceID, requestID, storedAt.Add(-time.Hour), storedAt)
	}
	serviceID, resourceID := "go-api", missingID
	seed(t, owner, id1, recorded, "user", &owner.identity.UserID, nil, nil)
	seed(t, owner, id2, recorded, "service", &serviceID, &resourceID, &longRequestID)
	seed(t, owner, id3, recorded, "unknown", nil, nil, nil)
	seed(t, owner, olderID, recorded.Add(-time.Second), "user", &owner.identity.UserID, nil, nil)
	seed(t, other, foreignID, recorded, "user", &other.identity.UserID, nil, nil)

	foreignPage := decodeAgentResponse[dto.AuditPage](t, get(t, other, listPath, listPath, http.StatusOK))
	if len(foreignPage.Items) != 1 || foreignPage.Items[0].ID != foreignID {
		t.Fatal("foreign company did not receive just its own event")
	}
	first := decodeAgentResponse[dto.AuditPage](t, get(t, owner, listPath+"?limit=1", listPath, http.StatusOK))
	if len(first.Items) != 1 || first.Items[0].ID != id3 || first.NextCursor == nil {
		t.Fatalf("unexpected first page: %+v", first)
	}
	cursor := *first.NextCursor
	tokenQuery := url.QueryEscape(cursor)
	get(t, other, listPath+"?cursor="+tokenQuery, listPath, http.StatusBadRequest)
	payload, signature, _ := strings.Cut(cursor, ".")
	firstChar := "A"
	if signature[0] == 'A' {
		firstChar = "B"
	}
	get(t, owner, listPath+"?cursor="+url.QueryEscape(payload+"."+firstChar+signature[1:]), listPath, http.StatusBadRequest)
	second := decodeAgentResponse[dto.AuditPage](t, get(t, owner, listPath+"?limit=2&cursor="+tokenQuery, listPath, http.StatusOK))
	if len(second.Items) != 2 || second.Items[0].ID != id2 || second.Items[1].ID != id1 || second.NextCursor == nil {
		t.Fatalf("unexpected second page: %+v", second)
	}
	last := decodeAgentResponse[dto.AuditPage](t, get(t, owner, listPath+"?limit=100&cursor="+url.QueryEscape(*second.NextCursor), listPath, http.StatusOK))
	if len(last.Items) != 1 || last.Items[0].ID != olderID || last.NextCursor != nil {
		t.Fatalf("unexpected last page: %+v", last)
	}

	nullEntry := decodeAgentResponse[dto.AuditEvent](t, get(t, owner, listPath+"/"+id3, detailPath, http.StatusOK))
	if nullEntry.AccountID != owner.identity.AccountID || nullEntry.ActorID != nil || nullEntry.ResourceID != nil ||
		nullEntry.RequestID != nil || nullEntry.CreatedAt != recorded.Format(time.RFC3339Nano) {
		t.Fatalf("unexpected nullable detail: %+v", nullEntry)
	}
	fullEntry := decodeAgentResponse[dto.AuditEvent](t, get(t, owner, listPath+"/"+id2, detailPath, http.StatusOK))
	if fullEntry.ActorID == nil || *fullEntry.ActorID != serviceID || fullEntry.ResourceID == nil || *fullEntry.ResourceID != missingID ||
		fullEntry.RequestID == nil || *fullEntry.RequestID != longRequestID {
		t.Fatalf("unexpected populated detail: %+v", fullEntry)
	}
	for _, id := range []string{foreignID, missingID, "invalid"} {
		response := get(t, owner, listPath+"/"+id, detailPath, http.StatusNotFound)
		if strings.Contains(string(response.body), id+"\"") {
			t.Fatal("not-found response exposes requested ID")
		}
	}
	for _, query := range []string{"limit=0", "limit=-1", "limit=101", "limit=1.5", "limit=1&limit=2", "cursor=", "cursor=%0A" + tokenQuery,
		"action=audit.access_denied", "account_id=" + other.identity.AccountID, "limit=%ZZ"} {
		get(t, owner, listPath+"?"+query, listPath, http.StatusBadRequest)
	}
	get(t, owner, listPath+"/"+id1+"?limit=1", detailPath, http.StatusBadRequest)

	setRole(t, owner, "admin", true)
	get(t, owner, listPath, listPath, http.StatusOK)
	get(t, owner, listPath+"/"+id1, detailPath, http.StatusOK)
	setRole(t, owner, "admin", false)
	get(t, owner, listPath, listPath, http.StatusForbidden)
	exec(t, `ALTER TABLE account_members DROP CONSTRAINT account_members_role_check,
		ADD CHECK (role IN ('owner', 'admin', 'member'))`)
	setRole(t, other, "member", true)
	get(t, other, listPath+"/"+id1, detailPath, http.StatusForbidden)
	get(t, other, listPath+"?account_id="+owner.identity.AccountID, listPath, http.StatusForbidden)

	for _, tc := range []struct {
		client agentClient
		want   int
	}{{owner, 1}, {other, 2}} {
		var count int
		err := f.pool.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE account_id=$1
			AND actor_type='user' AND actor_id=$2 AND action='audit.access_denied' AND scope='tenant'
			AND entity_type='audit' AND entity_id IS NULL AND outcome='denied' AND request_id IS NULL
			AND metadata='{"denial_code":"forbidden"}'::jsonb`,
			tc.client.identity.AccountID, tc.client.identity.UserID).Scan(&count)
		if err != nil || count != tc.want {
			t.Fatalf("denials = %d, want %d, err=%v", count, tc.want, err)
		}
	}
	if count := f.count(t, "audit_events"); count != 8 {
		t.Fatalf("unexpected audit record count: %d", count)
	}
	exec(t, `ALTER TABLE audit_events ADD CONSTRAINT test_deny_insert CHECK (action <> 'audit.access_denied') NOT VALID`)
	get(t, owner, listPath, listPath, http.StatusInternalServerError)
	if count := f.count(t, "audit_events"); count != 8 {
		t.Fatalf("failed denial INSERT added record: %d", count)
	}
}

func TestAuditWidgetRequestIDProvenanceSQL(t *testing.T) {
	f := newAgentFixture(t)
	owner := f.login(t, "audit-widget-provenance@example.org")
	created := f.request(t, owner, "POST", "/api/v1/agents", agentBody, "create-widget-provenance", "", nil)
	expectAgentStatus(t, created, 201)
	agent := decodeAgentResponse[struct {
		ID string `json:"id"`
	}](t, created)
	path := "/api/v1/agents/" + agent.ID + "/widget-settings/reset"
	const clientID = "client-controlled-probe"
	patched := f.request(t, owner, "POST", path, "", "reset-widget-provenance", `"1"`, map[string]string{"X-Request-ID": clientID})
	expectAgentStatus(t, patched, 200)
	if patched.header.Get("X-Request-ID") != clientID {
		t.Fatal("HTTP correlation header changed")
	}

	var newID, operationID string
	keyHash := sha256.Sum256([]byte("reset-widget-provenance"))
	if err := f.pool.QueryRowContext(t.Context(), `SELECT a.id, o.id FROM audit_events a JOIN agent_operations o
		ON o.account_id=a.account_id AND o.id::text=a.request_id
		WHERE a.account_id=$1 AND a.action='widget.settings_updated' AND o.key_hash=$2`,
		owner.identity.AccountID, keyHash[:]).Scan(&newID, &operationID); err != nil {
		t.Fatal(err)
	}
	const legacyID = "00000000-0000-4000-8000-000000000721"
	if _, err := f.pool.ExecContext(t.Context(), `INSERT INTO audit_events
		(id,event_key,scope,account_id,actor_type,actor_id,action,entity_type,entity_id,outcome,occurred_at,request_id,source_service,metadata)
		SELECT $1,repeat('b',64),scope,account_id,actor_type,actor_id,action,entity_type,entity_id,outcome,occurred_at,$2,source_service,
			'{"field_names_changed":["widget_settings"]}'::jsonb
		FROM audit_events WHERE id=$3`, legacyID, clientID, newID); err != nil {
		t.Fatal(err)
	}
	const audit = "/api/v1/audit-events"
	list := f.request(t, owner, "GET", audit, "", "", "", map[string]string{"Origin": "", "X-CSRF-Token": ""})
	expectAgentStatus(t, list, 200)
	page := decodeAgentResponse[dto.AuditPage](t, list)
	found := map[string]bool{}
	check := func(event dto.AuditEvent) {
		t.Helper()
		switch event.ID {
		case legacyID:
			if event.RequestID != nil {
				t.Fatal("old client request ID is visible")
			}
		case newID:
			if event.RequestID == nil || *event.RequestID != operationID {
				t.Fatal("server-generated operation ID is missing")
			}
		}
	}
	for _, event := range page.Items {
		check(event)
		found[event.ID] = true
	}
	for _, id := range []string{legacyID, newID} {
		if !found[id] {
			t.Fatal("widget event is missing from audit list")
		}
		response := f.request(t, owner, "GET", audit+"/"+id, "", "", "", nil)
		expectAgentStatus(t, response, 200)
		event := decodeAgentResponse[dto.AuditEvent](t, response)
		if event.ID != id {
			t.Fatal("wrong audit event returned")
		}
		check(event)
	}
}
