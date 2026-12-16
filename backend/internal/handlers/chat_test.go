package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

func createChatAgent(t *testing.T, f *agentFixture, c agentClient, key string) string {
	t.Helper()
	r := f.request(t, c, "POST", "/api/v1/agents", agentBody, key, "", nil)
	expectAgentStatus(t, r, 201)
	return decodeAgentResponse[models.Agent](t, r).ID
}

func chatBody(conversation, message string) string {
	return fmt.Sprintf(`{"conversation_id":%q,"message":%q,"stream":false}`, conversation, message)
}

func createChatConversation(t *testing.T, f *agentFixture, c agentClient, agent, key string) dto.Conversation {
	t.Helper()
	r := f.request(t, c, "POST", "/api/v1/agents/"+agent+"/conversations", "", key, "", nil)
	expectAgentStatus(t, r, 201)
	return decodeAgentResponse[dto.Conversation](t, r)
}

func TestChatHTTPHistoryScopesAndPagesSQL(t *testing.T) {
	f := newAgentFixture(t)
	a := f.login(t, "owner-a@example.org")
	b := f.login(t, "owner-b@example.org")
	same := f.login(t, "admin-a@example.org")
	if _, err := f.pool.Exec("DELETE FROM account_members WHERE account_id=$1 AND user_id=$2", same.identity.AccountID, same.identity.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec("INSERT INTO account_members(account_id,user_id,role) VALUES($1,$2,'admin')", a.identity.AccountID, same.identity.UserID); err != nil {
		t.Fatal(err)
	}
	same = f.login(t, "admin-a@example.org")
	agent := createChatAgent(t, f, a, "agent-one")
	otherAgent := createChatAgent(t, f, a, "agent-two")
	foreignAgent := createChatAgent(t, f, b, "foreign-agent")

	first := createChatConversation(t, f, a, agent, "one")
	if replay := createChatConversation(t, f, a, agent, "one"); replay != first {
		t.Fatal("repeat changed conversation")
	}
	second := createChatConversation(t, f, a, agent, "two")
	differentAgent := createChatConversation(t, f, a, otherAgent, "one")
	differentMember := createChatConversation(t, f, same, agent, "one")
	foreign := createChatConversation(t, f, b, foreignAgent, "one")
	if f.count(t, "conversations") != 5 {
		t.Fatal("conversation scope or repeat added unexpected rows")
	}
	if _, err := f.pool.Exec("UPDATE conversations SET created_at='2026-11-24 12:00Z' WHERE id IN ($1,$2)", first.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	list := func(c agentClient, id, query string) agentResponse {
		return f.request(t, c, "GET", "/api/v1/agents/"+id+"/conversations"+query, "", "", "", nil)
	}
	messages := func(c agentClient, id, query string) agentResponse {
		return f.request(t, c, "GET", "/api/v1/conversations/"+id+"/messages"+query, "", "", "", nil)
	}
	r := list(a, agent, "?limit=1")
	expectAgentStatus(t, r, 200)
	page := decodeAgentResponse[dto.ConversationPage](t, r)
	if len(page.Items) != 1 || page.NextCursor == nil || page.Items[0].AgentID != agent {
		t.Fatalf("first page %+v", page)
	}
	wantFirst, wantSecond := first.ID, second.ID
	if wantFirst < wantSecond {
		wantFirst, wantSecond = wantSecond, wantFirst
	}
	if page.Items[0].ID != wantFirst {
		t.Fatal("not ordered by id on timestamp tie")
	}
	query := "?limit=1&cursor=" + url.QueryEscape(*page.NextCursor)
	r = list(a, agent, query)
	expectAgentStatus(t, r, 200)
	next := decodeAgentResponse[dto.ConversationPage](t, r)
	if len(next.Items) != 1 || next.Items[0].ID != wantSecond || next.NextCursor != nil {
		t.Fatalf("second page %+v", next)
	}
	for _, pair := range []struct {
		client agentClient
		id     string
	}{{a, otherAgent}, {same, agent}, {b, foreignAgent}} {
		expectAgentStatus(t, list(pair.client, pair.id, query), 400)
	}
	expectAgentStatus(t, list(a, agent, query+"tampered"), 400)
	expectAgentStatus(t, list(a, agent, "?limit=101"), 400)
	expectAgentStatus(t, list(a, agent, "?account_id="+b.identity.AccountID), 400)
	expectAgentStatus(t, list(a, foreignAgent, ""), 404)
	expectAgentStatus(t, list(agentClient{}, agent, ""), 401)
	for _, item := range []struct {
		client agentClient
		id     string
	}{{a, foreign.ID}, {a, differentMember.ID}, {same, first.ID}} {
		expectAgentStatus(t, messages(item.client, item.id, ""), 404)
	}
	expectAgentStatus(t, messages(a, first.ID, query), 400)
	r = messages(a, differentAgent.ID, "")
	expectAgentStatus(t, r, 200)
	if string(r.body) != "{\"items\":[],\"next_cursor\":null}\n" {
		t.Fatalf("empty messages %s", r.body)
	}
	send := func(c agentClient, agentID, conversation, key string) agentResponse {
		return f.request(t, c, "POST", "/api/v1/agents/"+agentID+"/test-chat/messages", chatBody(conversation, "Question"), key, "", nil)
	}
	expectAgentStatus(t, send(a, otherAgent, first.ID, "message"), 404)
	expectAgentStatus(t, send(a, agent, differentMember.ID, "message"), 404)
	expectAgentStatus(t, send(a, agent, foreign.ID, "message"), 404)
	expectAgentStatus(t, send(a, agent, first.ID, "message"), 202)
	expectAgentStatus(t, send(a, agent, first.ID, "message-two"), 202)
	r = messages(a, first.ID, "?limit=1")
	expectAgentStatus(t, r, 200)
	messagePage := decodeAgentResponse[dto.MessagePage](t, r)
	if len(messagePage.Items) != 1 || messagePage.Items[0].ConversationID != first.ID || messagePage.Items[0].Status != "accepted" || messagePage.Items[0].Answer != nil || messagePage.NextCursor == nil {
		t.Fatalf("message page %+v", messagePage)
	}
	messageQuery := "?limit=1&cursor=" + url.QueryEscape(*messagePage.NextCursor)
	expectAgentStatus(t, messages(a, second.ID, messageQuery), 400)
	r = messages(a, first.ID, messageQuery)
	expectAgentStatus(t, r, 200)
	nextMessages := decodeAgentResponse[dto.MessagePage](t, r)
	if len(nextMessages.Items) != 1 || nextMessages.Items[0].ID == messagePage.Items[0].ID || nextMessages.NextCursor != nil {
		t.Fatalf("second message page %+v", nextMessages)
	}
	expectAgentStatus(t, f.request(t, a, "DELETE", "/api/v1/agents/"+agent, "", "delete-agent", "", nil), 202)
	expectAgentStatus(t, list(a, agent, ""), 404)
	expectAgentStatus(t, messages(a, first.ID, ""), 404)
	expectAgentStatus(t, send(a, agent, first.ID, "message"), 404)
}

func TestChatHTTPConcurrentReplayAndTerminalSQL(t *testing.T) {
	f := newAgentFixture(t)
	c := f.login(t, "owner@example.org")
	agent := createChatAgent(t, f, c, "agent")
	conversation := createChatConversation(t, f, c, agent, "conversation")
	other := createChatConversation(t, f, c, agent, "other-conversation")
	path := "/api/v1/agents/" + agent + "/test-chat/messages"
	body := chatBody(conversation.ID, "  Привет?  ")
	submit := func(body, key string) agentResponse { return f.request(t, c, "POST", path, body, key, "", nil) }
	const workers = 6
	var wg sync.WaitGroup
	start := make(chan struct{})
	responses := make([]agentResponse, workers)
	workerErrors := make([]error, workers)
	for i := range responses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			responses[i], workerErrors[i] = f.doRequest(t.Context(), c, "POST", path, body, "same", "", nil)
		}()
	}
	close(start)
	wg.Wait()
	for _, err := range workerErrors {
		if err != nil {
			t.Fatal(err)
		}
	}
	first := responses[0]
	expectAgentStatus(t, first, 202)
	pending := decodeAgentResponse[dto.ChatOperation](t, first)
	if pending.OperationID == "" || pending.MessageID == "" || pending.ConversationID != conversation.ID || pending.Status != "accepted" || first.header.Get("Retry-After") == "" {
		t.Fatalf("pending %+v", pending)
	}
	for _, candidate := range responses {
		expectAgentStatus(t, candidate, 202)
		if string(candidate.body) != string(first.body) {
			t.Fatal("parallel replay changed operation")
		}
	}
	if f.count(t, "ai_requests") != 1 || f.count(t, "messages") != 1 {
		t.Fatal("parallel replay saved extra rows")
	}
	for _, body := range []string{chatBody(conversation.ID, "Привет?"), chatBody(other.ID, "  Привет?  ")} {
		conflict := submit(body, "same")
		expectAgentStatus(t, conflict, 409)
		if !strings.Contains(string(conflict.body), `"idempotency_conflict"`) {
			t.Fatalf("conflict %s", conflict.body)
		}
	}
	if _, err := f.pool.Exec(`UPDATE ai_requests SET state='generating' WHERE id=$1`, pending.OperationID); err != nil {
		t.Fatal(err)
	}
	replayGenerating := submit(body, "same")
	expectAgentStatus(t, replayGenerating, 202)
	generating := decodeAgentResponse[dto.ChatOperation](t, replayGenerating)
	pending.Status = "generating"
	if generating != pending {
		t.Fatalf("generating replay changed operation: %+v", generating)
	}
	for _, status := range []string{"completed", "no_answer"} {
		answer := dto.TestChatAnswer{MessageID: pending.MessageID, ConversationID: conversation.ID, Status: status, Answer: "Сохранённый ответ", HasAnswer: status == "completed", Sources: []dto.CabinetSource{}, RemainingRequests: 5, KnowledgeRevision: 1}
		stored, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(`UPDATE messages SET status=$1,answer=$2 WHERE id=$3`, status, answer.Answer, answer.MessageID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(`UPDATE ai_requests SET state=$1,result=$2::jsonb WHERE id=$3`, status, stored, pending.OperationID); err != nil {
			t.Fatal(err)
		}
		replay := submit(body, "same")
		expectAgentStatus(t, replay, 200)
		if strings.TrimSpace(string(replay.body)) != string(stored) {
			t.Fatalf("terminal replay changed result %s", replay.body)
		}
		if status == "completed" {
			history := f.request(t, c, "GET", "/api/v1/conversations/"+conversation.ID+"/messages", "", "", "", nil)
			expectAgentStatus(t, history, 200)
			items := decodeAgentResponse[dto.MessagePage](t, history).Items
			if len(items) != 1 || items[0].ID != answer.MessageID || items[0].Status != status ||
				items[0].Question != "  Привет?  " || items[0].Answer == nil || *items[0].Answer != answer.Answer {
				t.Fatalf("completed history: %+v", items)
			}
			if _, err := time.Parse(time.RFC3339Nano, items[0].CreatedAt); err != nil {
				t.Fatalf("completed history timestamp: %v", err)
			}
		}
	}
	for _, caseData := range []struct {
		state, code string
		status      int
	}{{"failed", "ai_unavailable", 503}, {"cancelled", "deadline_exceeded", 504}} {
		if _, err := f.pool.Exec(`UPDATE ai_requests SET state=$1,result=jsonb_build_object('status',$1::text,'code',$2::text) WHERE id=$3`, caseData.state, caseData.code, pending.OperationID); err != nil {
			t.Fatal(err)
		}
		got := submit(body, "same")
		expectAgentStatus(t, got, caseData.status)
		if !strings.Contains(string(got.body), caseData.code) {
			t.Fatalf("error replay %s", got.body)
		}
	}
	valid := map[string]any{"status": "completed", "message_id": pending.MessageID, "conversation_id": conversation.ID, "answer": "answer", "has_answer": true, "sources": []any{}, "remaining_requests": 0, "knowledge_revision": 1}
	for _, test := range []struct {
		name, field string
		value       any
	}{
		{"missing_has_answer", "has_answer", nil},
		{"null_remaining_requests", "remaining_requests", json.RawMessage("null")},
		{"negative_remaining_requests", "remaining_requests", -1},
		{"missing_revision", "knowledge_revision", nil},
		{"wrong_message", "message_id", conversation.ID},
		{"wrong_conversation", "conversation_id", other.ID},
		{"wrong_has_answer", "has_answer", false},
		{"empty_answer", "answer", ""},
		{"oversize_answer", "answer", strings.Repeat("ё", 10001)},
		{"null_sources", "sources", json.RawMessage("null")},
		{"invalid_source", "sources", []any{map[string]any{"citation_id": "citation"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := maps.Clone(valid)
			if test.value == nil {
				delete(result, test.field)
			} else {
				result[test.field] = test.value
			}
			stored, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(`UPDATE ai_requests SET state='completed',result=$1::jsonb WHERE id=$2`, stored, pending.OperationID); err != nil {
				t.Fatal(err)
			}
			r := submit(body, "same")
			expectAgentStatus(t, r, 500)
			if !strings.Contains(string(r.body), `"internal_error"`) {
				t.Fatalf("invalid replay result %s", r.body)
			}
		})
	}
	for _, stored := range []string{`{"status":"failed"}`, `{"status":"failed","code":"unknown"}`, `{"status":"failed","code":4}`} {
		if _, err := f.pool.Exec(`UPDATE ai_requests SET state='failed',result=$1::jsonb WHERE id=$2`, stored, pending.OperationID); err != nil {
			t.Fatal(err)
		}
		r := submit(body, "same")
		expectAgentStatus(t, r, 500)
		if !strings.Contains(string(r.body), `"internal_error"`) {
			t.Fatalf("invalid failure replay %s", r.body)
		}
	}
	if f.count(t, "ai_requests") != 1 || f.count(t, "messages") != 1 {
		t.Fatal("replay/conflict changed row counts")
	}
	var text string
	if err := f.pool.QueryRow(`SELECT question FROM messages WHERE id=$1`, pending.MessageID).Scan(&text); err != nil || text != "  Привет?  " {
		t.Fatal("question bytes changed", err)
	}
	for _, invalid := range []string{
		strings.Replace(body, `"stream":false`, `"stream":null`, 1),
		strings.Replace(body, `"stream":false`, `"stream":true`, 1),
		strings.Replace(body, `"stream":false`, `"stream":false,"account_id":"other"`, 1),
		strings.Replace(body, `"stream":false`, `"stream":false,"stream":false`, 1),
		chatBody(conversation.ID, "\u00a0\u202f"), chatBody(conversation.ID, strings.Repeat("ё", 4001)),
	} {
		expectAgentStatus(t, submit(invalid, "invalid"), 400)
	}
	expectAgentStatus(t, f.request(t, c, "POST", path, body, "bad-csrf", "", map[string]string{"X-CSRF-Token": "forged"}), 403)
	expectAgentStatus(t, f.request(t, c, "POST", path, body, "bad-origin", "", map[string]string{"Origin": "https://other.example.invalid"}), 403)
	if _, err := f.pool.Exec("DELETE FROM account_members WHERE account_id=$1 AND user_id=$2", c.identity.AccountID, c.identity.UserID); err != nil {
		t.Fatal(err)
	}
	expectAgentStatus(t, submit(body, "same"), 401)
}

func setChatAgentReady(t *testing.T, f *agentFixture, agent string) {
	t.Helper()
	if _, err := f.pool.ExecContext(t.Context(), `UPDATE agents
		SET status='published',knowledge_revision=4,active_knowledge_revision=3,published_config_revision=config_revision
		WHERE id=$1`, agent); err != nil {
		t.Fatal(err)
	}
}

func TestChatHTTPGenerationHistorySQL(t *testing.T) {
	inputs := make(chan models.ChatGenerationContext, 1)
	f := newAgentFixtureWithChat(t, func(pool *sql.DB) *service.Chat {
		runtime := service.ChatRuntime{
			Generation: service.NewGeneration(repository.NewQuota(pool)),
			Timeout:    5 * time.Second,
			Generate: func(ctx context.Context, _, _, _, _ string, input models.ChatGenerationContext) (*models.GeneratedAnswer, error) {
				select {
				case inputs <- input:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return &models.GeneratedAnswer{Answer: "Ответ: " + input.Question, HasAnswer: input.Question != "Вопрос 6", KnowledgeRevision: input.KnowledgeRevision}, nil
			},
		}
		return service.NewChat(pool, repository.NewChat(pool), agentCursorKey, runtime)
	})
	owner := f.login(t, "owner@example.org")
	foreignOwner := f.login(t, "foreign@example.org")
	agent := createChatAgent(t, f, owner, "agent")
	otherAgent := createChatAgent(t, f, owner, "other-agent")
	foreignAgent := createChatAgent(t, f, foreignOwner, "agent")
	for _, id := range []string{agent, otherAgent, foreignAgent} {
		setChatAgentReady(t, f, id)
	}
	conversation := createChatConversation(t, f, owner, agent, "conversation")
	otherConversation := createChatConversation(t, f, owner, agent, "other-conversation")
	otherAgentConversation := createChatConversation(t, f, owner, otherAgent, "conversation")
	foreignConversation := createChatConversation(t, f, foreignOwner, foreignAgent, "conversation")
	var requestNumber int
	send := func(client agentClient, agentID, conversationID, question string) agentResponse {
		requestNumber++
		return f.request(t, client, "POST", "/api/v1/agents/"+agentID+"/test-chat/messages",
			chatBody(conversationID, question), fmt.Sprintf("generation-%d", requestNumber), "", nil)
	}
	generate := func(client agentClient, agentID, conversationID, question string) models.ChatGenerationContext {
		t.Helper()
		r := send(client, agentID, conversationID, question)
		expectAgentStatus(t, r, 200)
		select {
		case input := <-inputs:
			return input
		default:
			t.Fatal("adapter did not receive generation context")
			return models.ChatGenerationContext{}
		}
	}
	for i := 1; i <= 6; i++ {
		question := fmt.Sprintf("Вопрос %d", i)
		input := generate(owner, agent, conversation.ID, question)
		if i == 1 && len(input.History) != 0 {
			t.Fatalf("first question history: %+v", input.History)
		}
	}
	for _, input := range []models.ChatGenerationContext{
		generate(owner, agent, otherConversation.ID, "Другой диалог"),
		generate(owner, otherAgent, otherAgentConversation.ID, "Другой агент"),
		generate(foreignOwner, foreignAgent, foreignConversation.ID, "Другая компания"),
	} {
		if len(input.History) != 0 {
			t.Fatalf("unexpected history across scopes: %+v", input.History)
		}
	}
	expectAgentStatus(t, send(owner, agent, foreignConversation.ID, "foreign-conversation"), 404)
	expectAgentStatus(t, send(owner, otherAgent, conversation.ID, "wrong-agent"), 404)
	expectAgentStatus(t, send(owner, foreignAgent, foreignConversation.ID, "foreign-agent"), 404)
	input := generate(owner, agent, conversation.ID, "Текущий вопрос")
	want := make([]models.ChatHistoryMessage, 0, 10)
	for i := 2; i <= 6; i++ {
		question := fmt.Sprintf("Вопрос %d", i)
		want = append(want, models.ChatHistoryMessage{Role: "user", Text: question}, models.ChatHistoryMessage{Role: "assistant", Text: "Ответ: " + question})
	}
	if input.Question != "Текущий вопрос" || input.KnowledgeRevision != 3 || !slices.Equal(input.History, want) {
		t.Fatalf("unexpected generation context: %+v", input)
	}
	if f.count(t, "ai_requests") != 10 || f.count(t, "messages") != 10 || f.count(t, "quota_usage_events") != 10 {
		t.Fatal("unexpected chat or usage rows after scoped generation")
	}
}

type gatedChatStore struct {
	*repository.Chat
	pause   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (s *gatedChatStore) GenerationContext(ctx context.Context, accountID, memberID, agentID, conversationID, requestID string) (models.AIRequest, *models.ChatGenerationContext, error) {
	if s.pause.Swap(false) {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return models.AIRequest{}, nil, ctx.Err()
		}
	}
	return s.Chat.GenerationContext(ctx, accountID, memberID, agentID, conversationID, requestID)
}

func TestChatHTTPUnpublishAfterAcceptSQL(t *testing.T) {
	store := &gatedChatStore{entered: make(chan struct{}), release: make(chan struct{})}
	var calls atomic.Int32
	f := newAgentFixtureWithChat(t, func(pool *sql.DB) *service.Chat {
		store.Chat = repository.NewChat(pool)
		return service.NewChat(pool, store, agentCursorKey, service.ChatRuntime{
			Generation: service.NewGeneration(repository.NewQuota(pool)),
			Timeout:    5 * time.Second,
			Generate: func(_ context.Context, _, _, _, _ string, input models.ChatGenerationContext) (*models.GeneratedAnswer, error) {
				calls.Add(1)
				return &models.GeneratedAnswer{Answer: "Ответ", HasAnswer: true, KnowledgeRevision: input.KnowledgeRevision}, nil
			},
		})
	})
	owner := f.login(t, "owner@example.org")
	agent := createChatAgent(t, f, owner, "agent")
	conversation := createChatConversation(t, f, owner, agent, "conversation")
	setChatAgentReady(t, f, agent)
	path := "/api/v1/agents/" + agent + "/test-chat/messages"
	body := chatBody(conversation.ID, "Вопрос")
	send := func(key, body string) agentResponse {
		return f.request(t, owner, "POST", path, body, key, "", nil)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type result struct {
		response agentResponse
		err      error
	}
	first := make(chan result, 1)
	store.pause.Store(true)
	go func() {
		response, err := f.doRequest(ctx, owner, "POST", path, body, "same", "", nil)
		first <- result{response, err}
	}()
	select {
	case <-store.entered:
	case <-ctx.Done():
		t.Fatal("request did not reach generation context", ctx.Err())
	}
	var operationID, messageID string
	if err := f.pool.QueryRowContext(ctx, `SELECT id,message_id FROM ai_requests
		WHERE account_id=$1 AND idempotency_key='same'`, owner.identity.AccountID).Scan(&operationID, &messageID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.ExecContext(ctx, "UPDATE agents SET status='draft' WHERE id=$1", agent); err != nil {
		t.Fatal(err)
	}
	close(store.release)
	var accepted agentResponse
	select {
	case got := <-first:
		if got.err != nil {
			t.Fatal(got.err)
		}
		accepted = got.response
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for _, response := range []agentResponse{accepted, send("same", body)} {
		expectAgentStatus(t, response, 202)
		want := dto.ChatOperation{OperationID: operationID, MessageID: messageID, ConversationID: conversation.ID, Status: "accepted"}
		if got := decodeAgentResponse[dto.ChatOperation](t, response); got != want || response.header.Get("Retry-After") != "1" {
			t.Fatalf("pending operation = %+v, want %+v with Retry-After", got, want)
		}
	}
	expectAgentStatus(t, send("other", body), 404)
	expectAgentStatus(t, send("same", chatBody(conversation.ID, "Другой вопрос")), 409)
	if f.count(t, "messages") != 1 || f.count(t, "ai_requests") != 1 ||
		f.count(t, "quota_reservations") != 0 || f.count(t, "quota_usage_events") != 0 || calls.Load() != 0 {
		t.Fatal("unpublished agent changed the accepted operation or used quota")
	}
	setChatAgentReady(t, f, agent)
	completed := send("same", body)
	expectAgentStatus(t, completed, 200)
	if got := decodeAgentResponse[dto.TestChatAnswer](t, completed); got.MessageID != messageID || got.Status != "completed" {
		t.Fatalf("unexpected completed operation: %+v", got)
	}
	if replay := send("same", body); replay.status != 200 || string(replay.body) != string(completed.body) {
		t.Fatalf("unexpected replay after completion: %d %s", replay.status, replay.body)
	}
	if f.count(t, "messages") != 1 || f.count(t, "ai_requests") != 1 ||
		f.count(t, "quota_reservations") != 1 || f.count(t, "quota_usage_events") != 1 || calls.Load() != 1 {
		t.Fatal("retry did not complete the original operation exactly once")
	}
}

func TestChatHTTPGenerationReplayReadinessAndQuotaSQL(t *testing.T) {
	aiEntered := make(chan string, 1)
	aiRelease := make(chan struct{})
	aiInputs := make(chan models.ChatGenerationContext, 3)
	store := &gatedChatStore{entered: make(chan struct{}), release: make(chan struct{})}
	var aiCalls atomic.Int32
	f := newAgentFixtureWithChat(t, func(pool *sql.DB) *service.Chat {
		store.Chat = repository.NewChat(pool)
		runtime := service.ChatRuntime{
			Generation: service.NewGeneration(repository.NewQuota(pool)),
			Timeout:    10 * time.Second,
			Generate: func(ctx context.Context, requestID, _, _, _ string, input models.ChatGenerationContext) (*models.GeneratedAnswer, error) {
				select {
				case aiInputs <- input:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if aiCalls.Add(1) == 1 {
					aiEntered <- requestID
					select {
					case <-aiRelease:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return &models.GeneratedAnswer{Answer: "Ответ", HasAnswer: true, KnowledgeRevision: input.KnowledgeRevision}, nil
			},
		}
		return service.NewChat(pool, store, agentCursorKey, runtime)
	})
	owner := f.login(t, "owner@example.org")
	agent := createChatAgent(t, f, owner, "agent")
	conversation := createChatConversation(t, f, owner, agent, "conversation")
	path := "/api/v1/agents/" + agent + "/test-chat/messages"
	send := func(key, question string) agentResponse {
		return f.request(t, owner, "POST", path, chatBody(conversation.ID, question), key, "", nil)
	}
	assertRows := func(messages, requests, reservations, usage int) {
		t.Helper()
		for table, want := range map[string]int{"messages": messages, "ai_requests": requests, "quota_reservations": reservations, "quota_usage_events": usage} {
			if got := f.count(t, table); got != want {
				t.Fatalf("%s count = %d, want %d", table, got, want)
			}
		}
	}
	expectAgentStatus(t, send("same", "Вопрос"), 404)
	assertRows(0, 0, 0, 0)
	setChatAgentReady(t, f, agent)
	if _, err := f.pool.ExecContext(t.Context(), "UPDATE quota_allocations SET request_count=1 WHERE account_id=$1", owner.identity.AccountID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		response agentResponse
		err      error
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := func() <-chan result {
		out := make(chan result, 1)
		go func() {
			response, err := f.doRequest(ctx, owner, "POST", path, chatBody(conversation.ID, "Вопрос"), "same", "", nil)
			out <- result{response, err}
		}()
		return out
	}
	read := func(ch <-chan result) agentResponse {
		t.Helper()
		select {
		case got := <-ch:
			if got.err != nil {
				t.Fatal(got.err)
			}
			return got.response
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return agentResponse{}
		}
	}
	first := start()
	var operationID string
	select {
	case operationID = <-aiEntered:
	case <-ctx.Done():
		t.Fatal("first request did not reach adapter", ctx.Err())
	}
	pending := send("same", "Вопрос")
	expectAgentStatus(t, pending, 202)
	op := decodeAgentResponse[dto.ChatOperation](t, pending)
	if op.OperationID != operationID || op.MessageID == "" || op.ConversationID != conversation.ID || pending.header.Get("Retry-After") != "1" {
		t.Fatalf("unexpected pending operation: %+v", op)
	}
	assertRows(1, 1, 1, 0)

	store.pause.Store(true)
	racing := start()
	select {
	case <-store.entered:
	case <-ctx.Done():
		t.Fatal("replay did not reach context boundary", ctx.Err())
	}
	if _, err := f.pool.ExecContext(t.Context(), "UPDATE agents SET status='draft' WHERE id=$1", agent); err != nil {
		t.Fatal(err)
	}
	pending = send("same", "Вопрос")
	expectAgentStatus(t, pending, 202)
	if got := decodeAgentResponse[dto.ChatOperation](t, pending); got != op || pending.header.Get("Retry-After") != "1" {
		t.Fatalf("unexpected pending operation after unpublish: %+v", got)
	}
	assertRows(1, 1, 1, 0)
	close(aiRelease)
	completed := read(first)
	expectAgentStatus(t, completed, 200)
	answer := decodeAgentResponse[dto.TestChatAnswer](t, completed)
	if answer.MessageID != op.MessageID || answer.ConversationID != conversation.ID || answer.Status != "completed" || answer.RemainingRequests != 0 {
		t.Fatalf("unexpected answer: %+v", answer)
	}
	close(store.release)
	for _, replay := range []agentResponse{read(racing), send("same", "Вопрос")} {
		expectAgentStatus(t, replay, 200)
		if string(replay.body) != string(completed.body) {
			t.Fatalf("replayed response differs: %s", replay.body)
		}
	}
	expectAgentStatus(t, send("same", "Другой текст"), 409)
	expectAgentStatus(t, send("unready", "Новый вопрос"), 404)
	assertRows(1, 1, 1, 1)

	setChatAgentReady(t, f, agent)
	errorSchema := contract(t, "openapi.yaml").Components.Schemas["APIError"].Value
	for i := 0; i < 2; i++ {
		exhausted := send("quota", "Новый вопрос")
		expectAgentStatus(t, exhausted, 422)
		var payload map[string]any
		if err := json.Unmarshal(exhausted.body, &payload); err != nil {
			t.Fatal(err)
		}
		if err := errorSchema.VisitJSON(payload); err != nil {
			t.Fatalf("quota error does not match APIError: %v", err)
		}
		if payload["code"] != "package_limit_exhausted" || payload["request_id"] != exhausted.header.Get("X-Request-ID") ||
			exhausted.header.Get("Cache-Control") != "no-store" || exhausted.header.Get("Content-Type") != "application/json" {
			t.Fatalf("unexpected quota error: %s", exhausted.body)
		}
	}
	assertRows(2, 2, 1, 1)
	if got := aiCalls.Load(); got != 1 {
		t.Fatalf("adapter called %d times, want one", got)
	}

	var quotaRequestID, quotaMessageID string
	if err := f.pool.QueryRowContext(t.Context(), `SELECT id,message_id FROM ai_requests
		WHERE account_id=$1 AND idempotency_key='quota'`, owner.identity.AccountID).Scan(&quotaRequestID, &quotaMessageID); err != nil {
		t.Fatal(err)
	}
	expectAgentStatus(t, send("later", "Более поздний вопрос"), 422)
	if _, err := f.pool.ExecContext(t.Context(), "UPDATE quota_allocations SET request_count=3 WHERE account_id=$1", owner.identity.AccountID); err != nil {
		t.Fatal(err)
	}
	expectAgentStatus(t, send("later", "Более поздний вопрос"), 200)
	refilled := send("quota", "Новый вопрос")
	expectAgentStatus(t, refilled, 200)
	if got := decodeAgentResponse[dto.TestChatAnswer](t, refilled); got.MessageID != quotaMessageID || got.RemainingRequests != 0 {
		t.Fatalf("unexpected answer after replenishment: %+v", got)
	}
	if replay := send("quota", "Новый вопрос"); replay.status != 200 || string(replay.body) != string(refilled.body) {
		t.Fatal("replay did not return the saved answer after replenishment")
	}
	assertRows(3, 3, 3, 3)
	var charged int
	if err := f.pool.QueryRowContext(t.Context(), `SELECT count(*) FROM quota_usage_events
		WHERE account_id=$1 AND ai_request_id=$2`, owner.identity.AccountID, quotaRequestID).Scan(&charged); err != nil || charged != 1 {
		t.Fatalf("charges after replenishment = %d, error = %v", charged, err)
	}
	if got := aiCalls.Load(); got != 3 {
		t.Fatalf("adapter called %d times, want three", got)
	}
	for i := 0; i < 3; i++ {
		input := <-aiInputs
		if i == 2 && (input.Question != "Новый вопрос" || len(input.History) != 2 || input.History[0].Text != "Вопрос") {
			t.Fatalf("later message leaked into earlier history: %+v", input.History)
		}
	}
}
