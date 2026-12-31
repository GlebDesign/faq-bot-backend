package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

const testWidgetOrigin = "https://shop.example.test"

func TestPublicationAndWidgetChatSQL(t *testing.T) {
	entered := make(chan models.ChatGenerationContext, 1)
	release := make(chan struct{})
	f := newAgentFixtureWithChat(t, func(pool *sql.DB) *service.Chat {
		return service.NewChat(pool, repository.NewChat(pool), agentCursorKey, service.ChatRuntime{
			Generation: service.NewGeneration(repository.NewQuota(pool)), Timeout: 5 * time.Second,
			Generate: func(ctx context.Context, _, _, _, _ string, in models.ChatGenerationContext) (*models.GeneratedAnswer, error) {
				if in.Question == "Следующий вопрос" {
					select {
					case entered <- in:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return &models.GeneratedAnswer{Answer: "Ответ", HasAnswer: true, KnowledgeRevision: in.KnowledgeRevision}, nil
			},
		})
	})
	owner := f.login(t, "widget-owner@example.org")
	other := f.login(t, "widget-foreign@example.org")
	created := f.request(t, owner, http.MethodPost, "/api/v1/agents", agentBody, "create-widget-agent", "", nil)
	expectAgentStatus(t, created, http.StatusCreated)
	agent := decodeAgentResponse[models.Agent](t, created)
	path := "/api/v1/agents/" + agent.ID + "/publish"
	body := `{"knowledge_revision":1,"config_revision":1,"public_sources_enabled":false}`
	publish := func(client agentClient, key, payload string) agentResponse {
		return f.request(t, client, http.MethodPost, path, payload, key, "", nil)
	}
	set := func(query string, args ...any) {
		t.Helper()
		if _, err := f.pool.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(db.WrapError("prepare publication fixture", err))
		}
	}
	set("UPDATE agents SET knowledge_revision=1 WHERE id=$1", agent.ID)
	expectAgentStatus(t, publish(other, "publish", body), http.StatusNotFound)
	expectAgentStatus(t, publish(owner, "publish", strings.Replace(body, "false", "null", 1)), http.StatusBadRequest)
	expectAgentStatus(t, publish(owner, "publish", strings.Replace(body, "revision\":1", "revision\":2", 1)), http.StatusConflict)
	expectAgentStatus(t, publish(owner, "publish", body), http.StatusUnprocessableEntity)
	set("UPDATE agents SET active_knowledge_revision=1 WHERE id=$1", agent.ID)
	set("UPDATE accounts SET company_name='Учебная компания' WHERE id=$1", agent.AccountID)
	set("INSERT INTO widget_allowed_origins(account_id,agent_id,origin) VALUES($1,$2,$3)", agent.AccountID, agent.ID, testWidgetOrigin)
	published := publish(owner, "publish", body)
	expectAgentStatus(t, published, http.StatusOK)
	snapshot := decodeAgentResponse[models.Agent](t, published)
	if snapshot.Status != "published" || snapshot.PublishedConfigRevision != 1 || published.header.Get("ETag") != `"2"` {
		t.Fatalf("unexpected publication: %s", published.body)
	}
	replayed := publish(owner, "publish", body)
	expectAgentStatus(t, replayed, http.StatusOK)
	if string(replayed.body) != string(published.body) || f.count(t, "audit_events") != 2 {
		t.Fatal("publication replay changed result or audit")
	}
	cors := f.request(t, agentClient{}, http.MethodOptions, widgetMessagesPath, "", "", "", map[string]string{
		"Origin": testWidgetOrigin, "Access-Control-Request-Method": http.MethodGet,
		"Access-Control-Request-Headers": "authorization",
	})
	expectAgentStatus(t, cors, http.StatusNoContent)
	if cors.header.Get("Access-Control-Allow-Origin") != testWidgetOrigin ||
		!strings.Contains(strings.ToLower(cors.header.Get("Access-Control-Allow-Headers")), "authorization") {
		t.Fatal("preflight did not allow the configured origin and authorization header")
	}
	sessionBody := `{"agent_public_id":"` + agent.PublicID + `"}`
	expectAgentStatus(t, f.request(t, agentClient{}, http.MethodPost, widgetSessionsPath, sessionBody, "", "", nil), http.StatusForbidden)
	createSession := func() dto.WidgetSession {
		t.Helper()
		response := f.request(t, agentClient{}, http.MethodPost, widgetSessionsPath, sessionBody, "", "", map[string]string{"Origin": testWidgetOrigin})
		expectAgentStatus(t, response, http.StatusCreated)
		return decodeAgentResponse[dto.WidgetSession](t, response)
	}
	first, second := createSession(), createSession()
	auth := func(session dto.WidgetSession, origin string) map[string]string {
		return map[string]string{"Origin": origin, "Authorization": "Bearer " + session.SessionToken}
	}
	message := func(session dto.WidgetSession, text string) string {
		t.Helper()
		raw, err := json.Marshal(dto.MessageCreate{ConversationID: session.ConversationID, Message: text})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	send := func(session dto.WidgetSession, origin, key, payload string) agentResponse {
		t.Helper()
		return f.request(t, agentClient{}, http.MethodPost, widgetMessagesPath, payload, key, "", auth(session, origin))
	}
	payload := message(first, "Вопрос")
	expectAgentStatus(t, send(first, agentOrigin, "question", payload), http.StatusForbidden)
	expectAgentStatus(t, send(second, testWidgetOrigin, "question", payload), http.StatusNotFound)
	answer := send(first, testWidgetOrigin, "question", payload)
	expectAgentStatus(t, answer, http.StatusOK)
	public := decodeAgentResponse[dto.ChatAnswer](t, answer)
	if public.ConversationID != first.ConversationID || !public.HasAnswer || public.Sources == nil || len(public.Sources) != 0 ||
		strings.Contains(string(answer.body), "knowledge_revision") {
		t.Fatalf("unexpected public answer: %s", answer.body)
	}
	replay := send(first, testWidgetOrigin, "question", payload)
	expectAgentStatus(t, replay, http.StatusOK)
	if string(replay.body) != string(answer.body) || f.count(t, "quota_usage_events") != 1 {
		t.Fatal("message replay changed result or usage")
	}
	expectAgentStatus(t, send(first, testWidgetOrigin, "question", message(first, "Другой текст")), http.StatusConflict)
	sessions := service.NewWidgetSessions(f.pool, repository.NewWidgetSessions(f.pool))
	withoutAI := *f
	withoutAI.server = httptest.NewServer(NewHandler(&Health{}, NewWidgetSessionHandler(sessions, agentOrigin),
		NewWidgetChatHandler(sessions, service.NewChat(f.pool, repository.NewChat(f.pool), agentCursorKey))))
	t.Cleanup(withoutAI.server.Close)
	offlineReplay := withoutAI.request(t, agentClient{}, http.MethodPost, widgetMessagesPath, payload, "question", "", auth(first, testWidgetOrigin))
	expectAgentStatus(t, offlineReplay, http.StatusOK)
	if string(offlineReplay.body) != string(answer.body) {
		t.Fatal("replay changed while AI was disabled")
	}
	offlineConflict := withoutAI.request(t, agentClient{}, http.MethodPost, widgetMessagesPath, message(first, "Другой текст"), "question", "", auth(first, testWidgetOrigin))
	expectAgentStatus(t, offlineConflict, http.StatusConflict)
	offlineNew := withoutAI.request(t, agentClient{}, http.MethodPost, widgetMessagesPath, payload, "offline-new", "", auth(first, testWidgetOrigin))
	expectAgentStatus(t, offlineNew, http.StatusServiceUnavailable)
	if f.count(t, "messages") != 1 || f.count(t, "quota_usage_events") != 1 {
		t.Fatal("disabled AI accepted a new message or charged a replay")
	}
	pendingPayload := message(first, "Следующий вопрос")
	done := make(chan agentResponse, 1)
	errs := make(chan error, 1)
	go func() {
		response, err := f.doRequest(t.Context(), agentClient{}, http.MethodPost, widgetMessagesPath, pendingPayload, "pending", "", auth(first, testWidgetOrigin))
		if err != nil {
			errs <- err
			return
		}
		done <- response
	}()
	select {
	case in := <-entered:
		if len(in.History) != 2 || in.History[0].Text != "Вопрос" || in.History[1].Text != "Ответ" {
			t.Fatalf("invalid generation history: %+v", in.History)
		}
	case err := <-errs:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("generation did not start")
	}
	pending := send(first, testWidgetOrigin, "pending", pendingPayload)
	expectAgentStatus(t, pending, http.StatusAccepted)
	if pending.header.Get("Retry-After") == "" || pending.header.Get("Access-Control-Expose-Headers") != "Retry-After" {
		t.Fatal("retry interval is unavailable to the browser")
	}
	history := f.request(t, agentClient{}, http.MethodGet, widgetMessagesPath+"?limit=1", "", "", "", auth(first, ""))
	expectAgentStatus(t, history, http.StatusOK)
	page := decodeAgentResponse[dto.MessagePage](t, history)
	if len(page.Items) != 1 || page.NextCursor == nil || page.Items[0].ConversationID != first.ConversationID {
		t.Fatalf("unexpected history: %s", history.body)
	}
	cursor := widgetMessagesPath + "?cursor=" + url.QueryEscape(*page.NextCursor)
	next := f.request(t, agentClient{}, http.MethodGet, cursor, "", "", "", auth(first, testWidgetOrigin))
	expectAgentStatus(t, next, http.StatusOK)
	previous := decodeAgentResponse[dto.MessagePage](t, next)
	if len(previous.Items) != 1 || previous.Items[0].ID != public.MessageID ||
		previous.Items[0].ID == page.Items[0].ID || previous.NextCursor != nil {
		t.Fatalf("unexpected second history page: %s", next.body)
	}
	expectAgentStatus(t, f.request(t, agentClient{}, http.MethodGet, cursor, "", "", "", auth(second, testWidgetOrigin)), http.StatusBadRequest)
	expectAgentStatus(t, f.request(t, agentClient{}, http.MethodGet, widgetMessagesPath+"?conversation_id="+first.ConversationID, "", "", "", auth(second, testWidgetOrigin)), http.StatusBadRequest)
	empty := f.request(t, agentClient{}, http.MethodGet, widgetMessagesPath, "", "", "", auth(second, testWidgetOrigin))
	expectAgentStatus(t, empty, http.StatusOK)
	if len(decodeAgentResponse[dto.MessagePage](t, empty).Items) != 0 {
		t.Fatal("foreign session read the first conversation")
	}
	policy := publish(owner, "show-sources", strings.Replace(body, "false", "true", 1))
	expectAgentStatus(t, policy, http.StatusOK)
	if policy.header.Get("ETag") != `"3"` {
		t.Fatal("source policy change did not increment revision")
	}
	close(release)
	select {
	case response := <-done:
		expectAgentStatus(t, response, http.StatusUnauthorized)
	case err := <-errs:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("revoked generation did not finish")
	}
	expectAgentStatus(t, send(first, testWidgetOrigin, "question", payload), http.StatusUnauthorized)
	if f.count(t, "quota_usage_events") != 1 {
		t.Fatal("revoked generation spent quota")
	}
	var state, reservation string
	if err := f.pool.QueryRowContext(t.Context(), `SELECT r.state,q.state FROM ai_requests r
		JOIN quota_reservations q ON q.ai_request_id=r.id WHERE r.idempotency_key='pending'`).Scan(&state, &reservation); err != nil {
		t.Fatal(db.WrapError("read revoked request", err))
	}
	if state != "cancelled" || reservation != "released" {
		t.Fatalf("revoked request state=%s, reservation=%s", state, reservation)
	}
	set("UPDATE quota_allocations SET request_count=1 WHERE account_id=$1", agent.AccountID)
	third := createSession()
	expectAgentStatus(t, send(third, testWidgetOrigin, "exhausted", message(third, "Без квоты")), http.StatusUnprocessableEntity)
	if f.count(t, "quota_usage_events") != 1 {
		t.Fatal("exhausted quota changed usage")
	}
	draft := service.DefaultWidgetConfig()
	draft.Name = "Новый помощник"
	draftJSON, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	draftResponse := f.request(t, owner, http.MethodPatch, "/api/v1/agents/"+agent.ID+"/widget-settings",
		string(draftJSON), "edit-draft", `"1"`, nil)
	expectAgentStatus(t, draftResponse, http.StatusOK)
	if old := createSession(); old.WidgetConfig.Name != third.WidgetConfig.Name || old.ConfigRevision != 1 {
		t.Fatal("unpublished draft changed the visible config")
	}
	configured := `{"knowledge_revision":1,"config_revision":2,"public_sources_enabled":true}`
	expectAgentStatus(t, publish(owner, "new-config", configured), http.StatusOK)
	if newSession := createSession(); newSession.WidgetConfig.Name != draft.Name || newSession.ConfigRevision != 2 {
		t.Fatal("publication did not copy the edited draft")
	}
	expectAgentStatus(t, f.request(t, agentClient{}, http.MethodGet, widgetMessagesPath, "", "", "", auth(third, testWidgetOrigin)), http.StatusUnauthorized)
}

func TestPublishForCabinetWithoutWidgetSetupSQL(t *testing.T) {
	f := newAgentFixtureWithChat(t, func(pool *sql.DB) *service.Chat {
		return service.NewChat(pool, repository.NewChat(pool), agentCursorKey, service.ChatRuntime{
			Generation: service.NewGeneration(repository.NewQuota(pool)), Timeout: 5 * time.Second,
			Generate: func(_ context.Context, _, _, _, _ string, in models.ChatGenerationContext) (*models.GeneratedAnswer, error) {
				return &models.GeneratedAnswer{Answer: "Ответ", HasAnswer: true, KnowledgeRevision: in.KnowledgeRevision}, nil
			},
		})
	})
	owner := f.login(t, "cabinet@example.org")
	agent := createChatAgent(t, f, owner, "agent")
	if _, err := f.pool.ExecContext(t.Context(), "UPDATE agents SET knowledge_revision=1, active_knowledge_revision=1 WHERE id=$1", agent); err != nil {
		t.Fatal(db.WrapError("prepare ready knowledge", err))
	}
	path := "/api/v1/agents/" + agent
	published := f.request(t, owner, http.MethodPost, path+"/publish", `{"knowledge_revision":1,"config_revision":1,"public_sources_enabled":true}`, "publish", "", nil)
	expectAgentStatus(t, published, http.StatusOK)
	snapshot := decodeAgentResponse[models.Agent](t, published)
	if snapshot.Status != "published" || snapshot.PublishedConfigRevision != 1 {
		t.Fatal("missing publication")
	}
	conversation := createChatConversation(t, f, owner, agent, "dialog")
	answer := f.request(t, owner, http.MethodPost, path+"/test-chat/messages", chatBody(conversation.ID, "Вопрос"), "ask", "", nil)
	expectAgentStatus(t, answer, http.StatusOK)
	if got := decodeAgentResponse[dto.TestChatAnswer](t, answer); got.Status != "completed" || got.KnowledgeRevision != 1 {
		t.Fatal("missing cabinet answer")
	}
	session := func() agentResponse {
		return f.request(t, agentClient{}, http.MethodPost, widgetSessionsPath, `{"agent_public_id":"`+snapshot.PublicID+`"}`, "", "", map[string]string{"Origin": testWidgetOrigin})
	}
	expectAgentStatus(t, session(), http.StatusForbidden)
	if _, err := f.pool.ExecContext(t.Context(), "INSERT INTO widget_allowed_origins(account_id,agent_id,origin) VALUES($1,$2,$3)", snapshot.AccountID, agent, testWidgetOrigin); err != nil {
		t.Fatal(db.WrapError("prepare origin without company", err))
	}
	expectAgentStatus(t, session(), http.StatusNotFound)
	if f.count(t, "widget_sessions") != 0 {
		t.Fatal("unexpected public session")
	}
}
