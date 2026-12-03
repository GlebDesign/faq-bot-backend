package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

const supportDescription = "Не удаётся загрузить документ"
const supportCreateBody = `{"category":"technical","agent_id":null,"description":"` + supportDescription + `"}`

func newSupportFixture(t *testing.T) *agentFixture {
	t.Helper()
	f := newAgentFixture(t)
	f.server.Close()
	support := NewSupportHandler(f.auth, service.NewSupport(f.pool, repository.NewSupport(f.pool), f.audit, agentCursorKey), agentOrigin)
	f.server = httptest.NewServer(NewHandler(&Health{},
		NewAuthHandler(f.auth, agentOrigin, true), NewAgentHandler(f.auth, f.agents, agentOrigin), support))
	t.Cleanup(f.server.Close)
	return f
}

func TestSupportMethodNotAllowed(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	h := NewHandler(&Health{}, NewSupportHandler(nil, nil, agentOrigin))
	for _, route := range []struct{ path, method, allow string }{
		{supportTicketsPath, http.MethodGet, "GET, POST"},
		{supportTicketsPath, http.MethodPost, "GET, POST"},
		{supportTicketPath, http.MethodGet, "GET"},
		{platformTicketPath, http.MethodPatch, "PATCH"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, strings.Replace(route.path, "{id}", "test-ticket", 1), nil))
		r := w.Result()
		if r.StatusCode != http.StatusMethodNotAllowed || r.Header.Get("Allow") != route.allow {
			t.Fatalf("%s status=%d Allow=%q, want 405 and %q", route.path, r.StatusCode, r.Header.Get("Allow"), route.allow)
		}
		responseContract(t, doc, route.path, route.method, r)
	}
}

func TestSupportTicketsHTTP(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	f := newSupportFixture(t)
	owner := f.login(t, "support-owner@example.org")
	operator := f.login(t, "support-operator@example.org")

	send := func(c agentClient, method, contractPath, path, body, key string, headers map[string]string, status int) agentResponse {
		t.Helper()
		r := f.request(t, c, method, path, body, key, "", headers)
		assertPackageResponse(t, doc, contractPath, method, r, status)
		return r
	}
	create := func(c agentClient, body, key string, want int) agentResponse {
		t.Helper()
		return send(c, http.MethodPost, supportTicketsPath, supportTicketsPath, body, key, nil, want)
	}
	list := func(c agentClient, query string, status int) agentResponse {
		t.Helper()
		return send(c, http.MethodGet, supportTicketsPath, supportTicketsPath+query, "", "", nil, status)
	}
	patch := func(c agentClient, id, body, key string, want int) agentResponse {
		t.Helper()
		path := strings.Replace(platformTicketPath, "{id}", id, 1)
		return send(c, http.MethodPatch, platformTicketPath, path, body, key, nil, want)
	}
	statusBody := func(status string) string { return fmt.Sprintf(`{"status":%q}`, status) }

	create(agentClient{}, supportCreateBody, "shared", 401)
	list(agentClient{}, "", 401)
	empty := list(owner, "", 200)
	if string(empty.body) != "{\"items\":[],\"next_cursor\":null}\n" {
		t.Fatalf("unexpected empty page %s", empty.body)
	}
	send(owner, http.MethodPost, supportTicketsPath, supportTicketsPath, supportCreateBody, "shared", map[string]string{"Origin": ""}, 403)
	send(owner, http.MethodPost, supportTicketsPath, supportTicketsPath, supportCreateBody, "shared", map[string]string{"X-CSRF-Token": ""}, 403)
	create(owner, supportCreateBody, "", 400)
	create(owner, supportCreateBody+strings.Repeat(" ", 1<<20), "oversized", 400)
	send(owner, http.MethodPost, supportTicketsPath, supportTicketsPath+"?tenant_id=spoofed", supportCreateBody, "shared", nil, 400)
	list(owner, "?limit=1&limit=2", 400)
	list(owner, "?limit=101", 400)
	list(owner, "?tenant_id=spoofed", 400)
	for _, invalid := range []string{
		`{"category":"technical","description":"hi"}`,
		`{"category":"other","agent_id":null,"description":""}`,
		`{"category":"other","agent_id":null,"description":null}`,
		`{"category":"unknown","agent_id":null,"description":"hi"}`,
		`{"category":"technical","agent_id":null,"description":"hi","attachment_ids":[]}`,
		`{"category":"technical","agent_id":null,"description":"hi","account_id":"spoofed"}`,
		`{"category":"technical","agent_id":null,"agent_id":null,"description":"hi"}`,
		`{"category":"technical","agent_id":0,"description":"hi"}`,
		`{"category":"technical","agent_id":"","description":"hi"}`,
		`{"category":"technical","agent_id":null,"description":"\ud800"}`,
		`{"category":"technical","agent_id":null,"description":"\u0000"}`,
		supportCreateBody + "{}",
		fmt.Sprintf(`{"category":"other","agent_id":null,"description":%q}`, strings.Repeat("я", 5001)),
	} {
		create(owner, invalid, "invalid", 400)
	}

	agentID := createChatAgent(t, f, owner, "support-agent")
	otherAgent := createChatAgent(t, f, operator, "support-agent")
	agentBody := func(agent string) string {
		return fmt.Sprintf(`{"category":"integration","agent_id":%q,"description":"Связь с агентом"}`, agent)
	}
	create(owner, agentBody(otherAgent), "foreign-agent", 404)
	packageExec(t, f, "UPDATE agents SET status='deleted', deleted_at=clock_timestamp() WHERE id=$1", agentID)
	create(owner, agentBody(agentID), "deleted-agent", 404)

	first := create(owner, supportCreateBody, "shared", 201)
	ticket := decodeAgentResponse[dto.SupportTicket](t, first)
	if ticket.AgentID != nil || ticket.Status != "open" || len(ticket.AttachmentIDs) != 0 ||
		len(ticket.History) != 1 || ticket.History[0].Status != "open" || ticket.History[0].ChangedAt != ticket.CreatedAt {
		t.Fatalf("unexpected created ticket %+v", ticket)
	}
	id := ticket.ID
	details := strings.Replace(supportTicketPath, "{id}", id, 1)
	send(operator, http.MethodGet, supportTicketPath, details, "", "", nil, 404)
	send(agentClient{}, http.MethodGet, supportTicketPath, details, "", "", nil, 401)
	send(owner, http.MethodGet, supportTicketPath, details+"?tenant_id=spoofed", "", "", nil, 400)
	if got := send(owner, http.MethodGet, supportTicketPath, details, "", "", nil, 200); !bytes.Equal(got.body, first.body) {
		t.Fatalf("creation and details differ: %s %s", first.body, got.body)
	}

	other := create(operator, agentBody(otherAgent), "shared", 201)
	otherTicket := decodeAgentResponse[dto.SupportTicket](t, other)
	if otherTicket.AgentID == nil || *otherTicket.AgentID != otherAgent {
		t.Fatalf("linked agent missing: %+v", otherTicket)
	}
	large := fmt.Sprintf(`{"category":"client_hosted","agent_id":null,"description":%q}`, strings.Repeat("🚀", 5000))
	second := decodeAgentResponse[dto.SupportTicket](t, create(owner, large, "large", 201))
	page := decodeAgentResponse[dto.SupportTicketPage](t, list(owner, "?limit=1", 200))
	if len(page.Items) != 1 || page.Items[0].ID != second.ID || page.NextCursor == nil {
		t.Fatalf("unexpected first page: %d items, next cursor %v", len(page.Items), page.NextCursor)
	}
	cursor := "?limit=1&cursor=" + url.QueryEscape(*page.NextCursor)
	list(operator, cursor, 400)
	list(owner, cursor+"X", 400)
	list(owner, cursor+"%0A", 400)
	create(owner, `{"category":"partner","agent_id":null,"description":"later"}`, "later", 201)
	paged := decodeAgentResponse[dto.SupportTicketPage](t, list(owner, cursor, 200))
	if len(paged.Items) != 1 || paged.Items[0].ID != id || paged.NextCursor != nil {
		t.Fatalf("unexpected next page %+v", paged)
	}
	isolated := decodeAgentResponse[dto.SupportTicketPage](t, list(operator, "", 200))
	if len(isolated.Items) != 1 || isolated.Items[0].ID != otherTicket.ID {
		t.Fatalf("unexpected other company page %+v", isolated)
	}

	patch(agentClient{}, id, statusBody("in_progress"), "shared", 401)
	patch(owner, id, statusBody("in_progress"), "shared", 403)
	packageExec(t, f, "INSERT INTO platform_package_managers(user_id) VALUES ($1)", operator.identity.UserID)
	patch(operator, id, statusBody("in_progress"), "shared", 403)
	patch(operator, "opaque-missing-id", "", "", 403)
	packageExec(t, f, "INSERT INTO platform_support_operators(user_id) VALUES ($1)", operator.identity.UserID)
	platform := strings.Replace(platformTicketPath, "{id}", id, 1)
	send(operator, http.MethodPatch, platformTicketPath, platform, statusBody("in_progress"), "shared", map[string]string{"Origin": "https://other.invalid"}, 403)
	send(operator, http.MethodPatch, platformTicketPath, platform, statusBody("in_progress"), "shared", map[string]string{"X-CSRF-Token": "invalid"}, 403)
	patch(operator, id, statusBody("in_progress"), "", 400)
	patch(operator, id, statusBody("in_progress")+strings.Repeat(" ", 1<<20), "oversized", 400)
	patch(operator, id+"?tenant_id=spoofed", statusBody("in_progress"), "shared", 400)
	patch(operator, id, `{"status":"in_progress","status":"resolved"}`, "shared", 400)
	patch(operator, id, `{"status":"in_progress","account_id":"spoofed"}`, "shared", 400)
	patch(operator, id, statusBody("unknown"), "shared", 400)
	patch(operator, "opaque-missing-id", statusBody("in_progress"), "shared", 404)
	patch(operator, "00000000-0000-4000-8000-000000000001", statusBody("in_progress"), "shared", 404)
	invalidTransition := patch(operator, id, statusBody("resolved"), "shared", 409)
	if got := decodeAgentResponse[dto.APIError](t, invalidTransition).Code; got != "conflict" {
		t.Fatalf("unexpected state conflict code %q", got)
	}
	started := patch(operator, id, statusBody("in_progress"), "shared", 200)
	patch(operator, second.ID, statusBody("in_progress"), "shared", 200)
	patchConflict := patch(operator, id, statusBody("resolved"), "shared", 409)
	if got := decodeAgentResponse[dto.APIError](t, patchConflict).Code; got != "idempotency_conflict" {
		t.Fatalf("unexpected PATCH key conflict code %q", got)
	}
	patch(operator, id, statusBody("resolved"), "resolution", 200)
	patch(operator, id, statusBody("in_progress"), "reopen", 200)
	patch(operator, id, statusBody("resolved"), "resolve-again", 200)
	closed := patch(operator, id, statusBody("closed"), "close", 200)
	patch(operator, id, statusBody("in_progress"), "closed-reopen", 409)
	if replay := patch(operator, id, statusBody("in_progress"), "shared", 200); !bytes.Equal(replay.body, started.body) {
		t.Fatalf("PATCH replay changed: %s, want %s", replay.body, started.body)
	}
	if replay := create(owner, supportCreateBody, "shared", 201); !bytes.Equal(replay.body, first.body) {
		t.Fatalf("POST replay changed: %s, want %s", replay.body, first.body)
	}
	conflict := create(owner, agentBody(otherAgent), "shared", 409)
	if got := decodeAgentResponse[dto.APIError](t, conflict).Code; got != "idempotency_conflict" {
		t.Fatalf("unexpected key conflict code %q", got)
	}
	if got := send(owner, http.MethodGet, supportTicketPath, details, "", "", nil, 200); !bytes.Equal(got.body, closed.body) {
		t.Fatalf("details did not reflect the last transition: %s", got.body)
	}
	events := decodeAgentResponse[dto.SupportTicket](t, closed).History
	wantStatuses := []string{"open", "in_progress", "resolved", "in_progress", "resolved", "closed"}
	if len(events) != len(wantStatuses) {
		t.Fatalf("unexpected status history %+v", events)
	}
	for i, event := range events {
		if event.Status != wantStatuses[i] {
			t.Fatalf("history status at %d: %s, want %s", i, event.Status, wantStatuses[i])
		}
	}
	packageExec(t, f, "DELETE FROM platform_support_operators WHERE user_id=$1", operator.identity.UserID)
	patch(operator, id, statusBody("in_progress"), "shared", 403)

	var audited int
	err := f.pool.QueryRowContext(t.Context(), "SELECT count(*) FROM audit_events WHERE entity_id=$1", id).Scan(&audited)
	if err != nil || audited != len(events) {
		t.Fatalf("audit count: %d, want %d: %v", audited, len(events), err)
	}
	rows, err := f.pool.QueryContext(t.Context(), `
		SELECT h.position, h.status, h.changed_at, a.actor_id, a.actor_type, a.account_id, a.metadata, a.action
		FROM support_ticket_history AS h
		LEFT JOIN audit_events AS a ON a.entity_id=h.ticket_id::text AND a.occurred_at=h.changed_at
		WHERE h.ticket_id=$1 ORDER BY h.position`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	matched := 0
	for rows.Next() {
		var position int
		var status, userID, actorType, accountID, action string
		var changed time.Time
		var metadata []byte
		if err := rows.Scan(&position, &status, &changed, &userID, &actorType, &accountID, &metadata, &action); err != nil {
			t.Fatal(err)
		}
		if matched >= len(events) || position != matched+1 || status != events[matched].Status ||
			changed.UTC().Format(time.RFC3339Nano) != events[matched].ChangedAt {
			t.Fatalf("history and audit row %d has position %d, status %s, changed_at %s", matched, position, status, changed)
		}
		want := map[string]string{"new_status": status}
		wantUser, wantType, wantAction := owner.identity.UserID, "user", "support.ticket_created"
		if matched > 0 {
			want["old_status"] = events[matched-1].Status
			wantUser, wantType, wantAction = operator.identity.UserID, "platform_admin", "support.ticket_status_changed"
		}
		var payload map[string]string
		if err := json.Unmarshal(metadata, &payload); err != nil || !maps.Equal(payload, want) ||
			userID != wantUser || actorType != wantType || accountID != owner.identity.AccountID || action != wantAction {
			t.Fatalf("unexpected audit: %s %s %s %s %s (%v)", userID, actorType, accountID, action, metadata, err)
		}
		matched++
	}
	if err := rows.Err(); err != nil || matched != len(events) {
		t.Fatalf("matched %d audit events, want %d: %v", matched, len(events), err)
	}
}

func TestSupportActorScopesAndCursorTieHTTP(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	f := newSupportFixture(t)
	owner := f.login(t, "support-scope-owner@example.org")
	admin := f.login(t, "support-scope-admin@example.org")
	packageExec(t, f, "INSERT INTO account_members(user_id,account_id,role) VALUES ($1,$2,'admin')", admin.identity.UserID, owner.identity.AccountID)
	tokenHash := sha256.Sum256([]byte(admin.cookie.Value))
	packageExec(t, f, "UPDATE sessions SET account_id=$1 WHERE token_hash=$2", owner.identity.AccountID, tokenHash[:])

	const key = "same-company-same-key"
	create := func(c agentClient) dto.SupportTicket {
		t.Helper()
		r := f.request(t, c, http.MethodPost, supportTicketsPath, supportCreateBody, key, "", nil)
		assertPackageResponse(t, doc, supportTicketsPath, http.MethodPost, r, 201)
		return decodeAgentResponse[dto.SupportTicket](t, r)
	}
	first, second := create(owner), create(admin)
	if first.ID == second.ID {
		t.Fatal("POST key was shared between actors")
	}
	if replay := create(admin); replay.ID != second.ID {
		t.Fatalf("POST replay returned %s for %s", replay.ID, second.ID)
	}
	packageExec(t, f, "UPDATE support_tickets SET created_at='2026-10-22T12:00:00Z' WHERE account_id=$1", owner.identity.AccountID)
	bigger, smaller := first.ID, second.ID
	if bigger < smaller {
		bigger, smaller = smaller, bigger
	}
	page := func(query string) dto.SupportTicketPage {
		t.Helper()
		r := f.request(t, owner, http.MethodGet, supportTicketsPath+query, "", "", "", nil)
		assertPackageResponse(t, doc, supportTicketsPath, http.MethodGet, r, 200)
		return decodeAgentResponse[dto.SupportTicketPage](t, r)
	}
	page1 := page("?limit=1")
	if len(page1.Items) != 1 || page1.Items[0].ID != bigger || page1.NextCursor == nil {
		t.Fatalf("unexpected first page at equal timestamps: %+v", page1)
	}
	page2 := page("?limit=1&cursor=" + url.QueryEscape(*page1.NextCursor))
	if len(page2.Items) != 1 || page2.Items[0].ID != smaller || page2.NextCursor != nil {
		t.Fatalf("unexpected second page at equal timestamps: %+v", page2)
	}

	packageExec(t, f, "INSERT INTO platform_support_operators(user_id) VALUES ($1), ($2)", owner.identity.UserID, admin.identity.UserID)
	path := strings.Replace(platformTicketPath, "{id}", first.ID, 1)
	patch := func(c agentClient, status string) dto.SupportTicket {
		t.Helper()
		r := f.request(t, c, http.MethodPatch, path, fmt.Sprintf(`{"status":%q}`, status), key, "", nil)
		assertPackageResponse(t, doc, platformTicketPath, http.MethodPatch, r, 200)
		return decodeAgentResponse[dto.SupportTicket](t, r)
	}
	started := patch(owner, "in_progress")
	resolved := patch(admin, "resolved")
	replay := patch(owner, "in_progress")
	if started.Status != "in_progress" || resolved.Status != "resolved" || len(resolved.History) != 3 ||
		replay.Status != "in_progress" || len(replay.History) != 2 {
		t.Fatalf("unexpected actor-scoped PATCH outcomes: %s, %s, %s", started.Status, resolved.Status, replay.Status)
	}
}

func TestSupportMutationRollbackAndParallelHTTP(t *testing.T) {
	doc := contract(t, "openapi.yaml")
	f := newSupportFixture(t)
	owner := f.login(t, "support-failure-owner@example.org")
	operator := f.login(t, "support-failure-operator@example.org")
	packageExec(t, f, "INSERT INTO platform_support_operators(user_id) VALUES ($1)", operator.identity.UserID)
	packageExec(t, f, "ALTER TABLE audit_events ADD CONSTRAINT support_audit_fault CHECK (action <> 'support.ticket_created') NOT VALID")
	create := func(want int) agentResponse {
		t.Helper()
		r := f.request(t, owner, http.MethodPost, supportTicketsPath, supportCreateBody, "retry", "", nil)
		assertPackageResponse(t, doc, supportTicketsPath, http.MethodPost, r, want)
		return r
	}
	pair := func(c agentClient, method, path, body, firstKey, secondKey string) [2]agentResponse {
		t.Helper()
		type result struct {
			response agentResponse
			err      error
		}
		start := make(chan struct{})
		out := make(chan result, 2)
		for _, key := range []string{firstKey, secondKey} {
			go func() {
				<-start
				r, err := f.doRequest(t.Context(), c, method, path, body, key, "", nil)
				out <- result{r, err}
			}()
		}
		close(start)
		one, two := <-out, <-out
		if one.err != nil || two.err != nil {
			t.Fatalf("parallel requests failed: %v, %v", one.err, two.err)
		}
		return [2]agentResponse{one.response, two.response}
	}
	create(500)
	if count := f.count(t, "support_tickets"); count != 0 {
		t.Fatalf("failed creation left %d support tickets", count)
	}
	if count := f.count(t, "support_ticket_history"); count != 0 {
		t.Fatalf("failed creation left %d history rows", count)
	}
	packageExec(t, f, "ALTER TABLE audit_events DROP CONSTRAINT support_audit_fault")
	created := pair(owner, http.MethodPost, supportTicketsPath, supportCreateBody, "retry", "retry")
	for _, r := range created {
		assertPackageResponse(t, doc, supportTicketsPath, http.MethodPost, r, 201)
	}
	if !bytes.Equal(created[0].body, created[1].body) || f.count(t, "support_tickets") != 1 || f.count(t, "support_ticket_history") != 1 {
		t.Fatalf("parallel creation was not a replay: %s %s", created[0].body, created[1].body)
	}
	id := decodeAgentResponse[dto.SupportTicket](t, created[0]).ID
	var creations int
	err := f.pool.QueryRowContext(t.Context(), "SELECT count(*) FROM audit_events WHERE entity_id=$1 AND action='support.ticket_created'", id).Scan(&creations)
	if err != nil || creations != 1 {
		t.Fatalf("parallel creation left %d audit events: %v", creations, err)
	}
	platform := strings.Replace(platformTicketPath, "{id}", id, 1)
	const body = `{"status":"in_progress"}`
	packageExec(t, f, "ALTER TABLE audit_events ADD CONSTRAINT support_audit_fault CHECK (action <> 'support.ticket_status_changed') NOT VALID")
	failed := f.request(t, operator, http.MethodPatch, platform, body, "retry", "", nil)
	assertPackageResponse(t, doc, platformTicketPath, http.MethodPatch, failed, 500)
	if count := f.count(t, "support_ticket_history"); count != 1 {
		t.Fatalf("failed PATCH left %d history rows", count)
	}
	packageExec(t, f, "ALTER TABLE audit_events DROP CONSTRAINT support_audit_fault")

	same := pair(operator, http.MethodPatch, platform, body, "retry", "retry")
	for _, r := range same {
		assertPackageResponse(t, doc, platformTicketPath, http.MethodPatch, r, 200)
	}
	if !bytes.Equal(same[0].body, same[1].body) {
		t.Fatalf("parallel replay was unstable: %s %s", same[0].body, same[1].body)
	}
	different := pair(operator, http.MethodPatch, platform, `{"status":"resolved"}`, "resolution-a", "resolution-b")
	if different[0].status == 409 {
		different[0], different[1] = different[1], different[0]
	}
	assertPackageResponse(t, doc, platformTicketPath, http.MethodPatch, different[0], 200)
	assertPackageResponse(t, doc, platformTicketPath, http.MethodPatch, different[1], 409)
	if count := f.count(t, "support_ticket_history"); count != 3 {
		t.Fatalf("parallel requests left %d history rows", count)
	}
	var audited int
	if err := f.pool.QueryRowContext(t.Context(), "SELECT count(*) FROM audit_events WHERE entity_id=$1", id).Scan(&audited); err != nil || audited != 3 {
		t.Fatalf("unexpected audit count %d: %v", audited, err)
	}
}
