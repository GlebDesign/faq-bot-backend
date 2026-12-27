package handlers

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"faqbot/backend/internal/aiclient"
	"faqbot/backend/internal/aigeneration"
	"faqbot/backend/internal/aipb"
	"faqbot/backend/internal/db"
	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const chatRPCDeadlineQuestion = "Вопрос с ошибкой AI"
const chatRPCDeadlineMessage = "test deadline from chat probe"

func newChatRPCFixture(t *testing.T) (*agentFixture, *chatRPCProbe) {
	t.Helper()
	const timeout = 5 * time.Second
	rpc := &chatRPCProbe{requests: make(chan *aipb.GenerateAnswerRequest, 4)}
	f := newAgentFixtureWithChat(t, func(pool *sql.DB) *service.Chat {
		address, clientTLS := startChatRPCProbe(t, rpc)
		client, err := aiclient.New(address, clientTLS, timeout)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := client.Close(); err != nil {
				t.Error(err)
			}
		})
		generator, err := aigeneration.New(client)
		if err != nil {
			t.Fatal(err)
		}
		return service.NewChat(pool, repository.NewChat(pool), agentCursorKey, service.ChatRuntime{
			Generation: service.NewGeneration(repository.NewQuota(pool)),
			Timeout:    timeout,
			Generate: func(ctx context.Context, requestID, accountID, agentID, conversationID string, input models.ChatGenerationContext) (*models.GeneratedAnswer, error) {
				answer, err := generator.Generate(ctx, requestID, accountID, agentID, conversationID, input)
				if input.Question == chatRPCDeadlineQuestion {
					var remote interface{ GRPCStatus() *status.Status }
					if !errors.As(err, &remote) || remote.GRPCStatus().Message() != chatRPCDeadlineMessage {
						t.Errorf("expected deadline from gRPC server, got %v", err)
					}
				}
				return answer, err
			},
		})
	})
	return f, rpc
}

func TestChatHTTPGenerationGRPCSQL(t *testing.T) {
	f, rpc := newChatRPCFixture(t)
	owner := f.login(t, "owner@example.org")
	accountID := owner.identity.AccountID
	agentID := createChatAgent(t, f, owner, "agent")
	setChatAgentReady(t, f, agentID)
	conversation := createChatConversation(t, f, owner, agentID, "conversation")
	if _, err := f.pool.ExecContext(t.Context(), "UPDATE quota_allocations SET request_count=3 WHERE account_id=$1", accountID); err != nil {
		t.Fatal(db.WrapError("set test chat quota", err))
	}
	const activeRevision int64 = 3
	const route = "/api/v1/agents/{id}/test-chat/messages"
	path := "/api/v1/agents/" + agentID + "/test-chat/messages"
	doc := contract(t, "openapi.yaml")
	checkResponse := func(response agentResponse, wantHTTP int) {
		t.Helper()
		expectAgentStatus(t, response, wantHTTP)
		responseContract(t, doc, route, http.MethodPost, &http.Response{
			StatusCode: response.status, Header: response.header, Body: io.NopCloser(bytes.NewReader(response.body)),
		})
		if wantHTTP == http.StatusGatewayTimeout {
			if got := decodeAgentResponse[dto.APIError](t, response); got.Code != "deadline_exceeded" || got.RequestID != response.header.Get("X-Request-ID") {
				t.Fatalf("unexpected HTTP timeout: %+v", got)
			}
		}
	}
	quota := repository.NewQuota(f.pool)
	var history []*aipb.HistoryMessage
	var remaining int64 = 3

	for _, step := range []struct {
		key, question string
		wantHTTP      int
	}{
		{"first", "Первый вопрос", http.StatusOK},
		{"second", "Второй вопрос", http.StatusOK},
		{"deadline", chatRPCDeadlineQuestion, http.StatusGatewayTimeout},
	} {
		body := chatBody(conversation.ID, step.question)
		response := f.request(t, owner, http.MethodPost, path, body, step.key, "", nil)
		checkResponse(response, step.wantHTTP)

		wantState, wantReservation, wantUsage := "failed", "released", 0
		storedResult := `{"status":"failed","code":"deadline_exceeded"}`
		var wantMessageAnswer *string
		var answer dto.TestChatAnswer
		if step.wantHTTP == http.StatusOK {
			remaining--
			answer = decodeAgentResponse[dto.TestChatAnswer](t, response)
			if answer.ConversationID != conversation.ID || answer.Status != "completed" ||
				answer.Answer != "Ответ: "+step.question || !answer.HasAnswer ||
				answer.KnowledgeRevision != activeRevision || answer.RemainingRequests != remaining {
				t.Fatalf("%s: unexpected HTTP answer: %+v", step.key, answer)
			}
			wantState, wantReservation, wantUsage = "completed", "consumed", 1
			wantMessageAnswer, storedResult = &answer.Answer, string(response.body)
		}

		var operationID, messageID, state, reservation string
		var resultMatches, messageMatches bool
		var usage int
		err := f.pool.QueryRowContext(t.Context(), `
			SELECT r.id,r.message_id,r.state,q.state,r.result=$6::jsonb,
			       (m.status=r.state AND m.question=$7 AND m.answer IS NOT DISTINCT FROM $8::text),
			       (SELECT count(*) FROM quota_usage_events e WHERE (e.account_id,e.ai_request_id)=(r.account_id,r.id))
			FROM ai_requests r
			JOIN messages m ON (m.account_id,m.agent_id,m.conversation_id,m.id)=(r.account_id,r.agent_id,r.conversation_id,r.message_id)
			JOIN quota_reservations q ON (q.account_id,q.ai_request_id)=(r.account_id,r.id)
			WHERE r.account_id=$1 AND r.agent_id=$2 AND r.conversation_id=$3 AND r.member_id=$4
			  AND r.idempotency_key=$5 AND r.operation='test_message'`,
			accountID, agentID, conversation.ID, owner.identity.UserID, step.key, storedResult, step.question, wantMessageAnswer).
			Scan(&operationID, &messageID, &state, &reservation, &resultMatches, &messageMatches, &usage)
		if err != nil {
			t.Fatal(db.WrapError("read saved chat operation", err))
		}
		if state != wantState || reservation != wantReservation || usage != wantUsage || !resultMatches || !messageMatches {
			t.Fatalf("%s: state=%s, reservation=%s, charges=%d, matching result=%t, matching message=%t",
				step.key, state, reservation, usage, resultMatches, messageMatches)
		}
		if step.wantHTTP == http.StatusOK && answer.MessageID != messageID {
			t.Fatalf("%s: HTTP message ID %s differs from saved ID %s", step.key, answer.MessageID, messageID)
		}

		var request *aipb.GenerateAnswerRequest
		select {
		case request = <-rpc.requests:
		default:
			t.Fatalf("%s: no request reached the gRPC server", step.key)
		}
		wantRequest := &aipb.GenerateAnswerRequest{
			RequestId: operationID, TraceId: operationID, AccountId: accountID, AgentId: agentID,
			ConversationId: conversation.ID, Question: step.question, History: history, KnowledgeRevision: proto.Int64(activeRevision),
		}
		if !proto.Equal(request, wantRequest) {
			t.Fatalf("%s: RPC request = %v, want %v", step.key, request, wantRequest)
		}
		if step.wantHTTP == http.StatusOK {
			history = append(history,
				&aipb.HistoryMessage{Role: "user", Text: step.question},
				&aipb.HistoryMessage{Role: "assistant", Text: answer.Answer},
			)
		}

		replay := f.request(t, owner, http.MethodPost, path, body, step.key, "", nil)
		checkResponse(replay, step.wantHTTP)
		if step.wantHTTP == http.StatusOK && !bytes.Equal(replay.body, response.body) {
			t.Fatalf("%s: replay changed the saved response: %s", step.key, replay.body)
		}
		select {
		case extra := <-rpc.requests:
			t.Fatalf("%s: unexpected additional RPC: %v", step.key, extra)
		default:
		}
		available, err := quota.Available(t.Context(), accountID)
		if err != nil {
			t.Fatal(err)
		}
		if available != remaining {
			t.Fatalf("%s: available quota after replay = %d, want %d", step.key, available, remaining)
		}
	}
	for table, want := range map[string]int{"ai_requests": 3, "messages": 3, "quota_reservations": 3, "quota_usage_events": 2} {
		if got := f.count(t, table); got != want {
			t.Fatalf("%s count = %d, want %d", table, got, want)
		}
	}
}

type chatRPCProbe struct {
	aipb.UnimplementedAIServiceServer
	requests chan *aipb.GenerateAnswerRequest
}

func (s *chatRPCProbe) GenerateAnswer(ctx context.Context, req *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
	select {
	case s.requests <- req:
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	switch req.GetQuestion() {
	case "rejected":
		return nil, status.Error(codes.InvalidArgument, "invalid_input")
	case "internal":
		return nil, status.Error(codes.Internal, "private details")
	case "exhausted":
		return nil, status.Error(codes.ResourceExhausted, "context_limit")
	case "busy":
		return nil, status.Error(codes.ResourceExhausted, "generation_busy")
	case "precondition":
		return nil, status.Error(codes.FailedPrecondition, "stale_index")
	case "offline":
		return nil, status.Error(codes.Unavailable, "private details")
	case "cancelled":
		return nil, status.Error(codes.Canceled, "private details")
	case chatRPCDeadlineQuestion:
		return nil, status.Error(codes.DeadlineExceeded, chatRPCDeadlineMessage)
	}
	return &aipb.GenerateAnswerResponse{
		RequestId: req.GetRequestId(), Answer: "Ответ: " + req.GetQuestion(),
		HasAnswer: true, KnowledgeRevision: req.GetKnowledgeRevision(),
	}, nil
}

func startChatRPCProbe(t *testing.T, probe *chatRPCProbe) (string, *tls.Config) {
	t.Helper()
	const serverName = "chat-ai.test"
	now := time.Now()
	caPublic, caPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Chat RPC test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, template, template, caPublic, caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	issue := func(serial int64, usage x509.ExtKeyUsage, dnsNames []string) tls.Certificate {
		t.Helper()
		publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{
			SerialNumber: big.NewInt(serial), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, DNSNames: dnsNames,
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca, publicKey, caPrivate)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey}
	}
	serverTLS := &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{issue(2, x509.ExtKeyUsageServerAuth, []string{serverName})},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots,
	}
	clientTLS := &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{issue(3, x509.ExtKeyUsageClientAuth, nil)},
		ServerName: serverName, RootCAs: roots,
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS)))
	aipb.RegisterAIServiceServer(server, probe)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		if err := <-served; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	})
	return listener.Addr().String(), clientTLS
}

func TestChatInputAndRPCFailuresSQL(t *testing.T) {
	t.Run("cabinet", func(t *testing.T) { checkChatEndpoint(t, false) })
	t.Run("widget", func(t *testing.T) { checkChatEndpoint(t, true) })
}

func checkChatEndpoint(t *testing.T, widget bool) {
	f, rpc := newChatRPCFixture(t)
	owner := f.login(t, "owner@example.org")
	agent := createChatAgent(t, f, owner, "agent")
	account := owner.identity.AccountID
	if _, err := f.pool.ExecContext(t.Context(), "UPDATE quota_allocations SET request_count=20 WHERE account_id=$1", account); err != nil {
		t.Fatal(db.WrapError("prepare chat quota", err))
	}
	var headers map[string]string
	var conversationID string
	path := "/api/v1/agents/" + agent + "/test-chat/messages"
	client := owner
	route := "/api/v1/agents/{id}/test-chat/messages"
	if widget {
		session := publishChatWidget(t, f, owner, agent)
		path, route = widgetMessagesPath, widgetMessagesPath
		headers = map[string]string{"Origin": testWidgetOrigin, "Authorization": "Bearer " + session.SessionToken}
		client, conversationID = agentClient{}, session.ConversationID
	} else {
		setChatAgentReady(t, f, agent)
		conversationID = createChatConversation(t, f, owner, agent, "conversation").ID
	}
	doc := contract(t, "openapi.yaml")
	send := func(t *testing.T, text, key string, want int) agentResponse {
		t.Helper()
		r := f.request(t, client, http.MethodPost, path, chatBody(conversationID, text), key, "", headers)
		expectAgentStatus(t, r, want)
		responseContract(t, doc, route, http.MethodPost, &http.Response{
			StatusCode: r.status, Header: r.header, Body: io.NopCloser(bytes.NewReader(r.body)),
		})
		return r
	}
	for i, text := range []string{"", " \u00a0\t", strings.Repeat("ж", 4001), strings.Repeat("🙂", 4001)} {
		r := send(t, text, fmt.Sprintf("invalid-%d", i), 400)
		if decodeAgentResponse[dto.APIError](t, r).Code != "invalid_request" {
			t.Fatal("expected invalid_request")
		}
	}
	for _, raw := range []string{`a\u0000b`, "a\xffb"} {
		body := strings.Replace(chatBody(conversationID, "placeholder"), "placeholder", raw, 1)
		r := f.request(t, client, http.MethodPost, path, body, "invalid-body", "", headers)
		expectAgentStatus(t, r, http.StatusBadRequest)
	}
	for _, table := range []string{"ai_requests", "messages", "quota_reservations", "quota_usage_events"} {
		if f.count(t, table) != 0 {
			t.Fatalf("invalid input wrote to %s", table)
		}
	}
	if len(rpc.requests) != 0 {
		t.Fatal("invalid input reached AI")
	}
	for i, tc := range []struct {
		question, state, stored, public string
		httpStatus                      int
	}{
		{"rejected", "failed", "rpc_invalid_argument", "internal_error", 500},
		{"internal", "failed", "rpc_internal", "internal_error", 500},
		{"exhausted", "failed", "rpc_resource_exhausted", "ai_unavailable", 503},
		{"busy", "failed", "rpc_resource_exhausted", "ai_unavailable", 503},
		{"precondition", "failed", "rpc_failed_precondition", "ai_unavailable", 503},
		{"offline", "failed", "ai_unavailable", "ai_unavailable", 503},
		{"cancelled", "cancelled", "ai_unavailable", "ai_unavailable", 503},
		{chatRPCDeadlineQuestion, "failed", "deadline_exceeded", "deadline_exceeded", 504},
	} {
		t.Run(tc.question, func(t *testing.T) {
			key := fmt.Sprintf("failure-%d", i)
			for range 2 {
				r := send(t, tc.question, key, tc.httpStatus)
				got := decodeAgentResponse[dto.APIError](t, r)
				if got.Code != tc.public || strings.Contains(string(r.body), "private details") || strings.Contains(string(r.body), "rpc_") {
					t.Fatalf("unexpected public error: %s", r.body)
				}
			}
			var state, message, reservation, code string
			err := f.pool.QueryRowContext(t.Context(), `
				SELECT r.state, m.status, q.state, r.result->>'code'
				FROM ai_requests r JOIN messages m ON m.id=r.message_id
				JOIN quota_reservations q ON q.ai_request_id=r.id
				WHERE r.idempotency_key=$1`, key).Scan(&state, &message, &reservation, &code)
			if err != nil {
				t.Fatal(db.WrapError("read chat failure", err))
			}
			if state != tc.state || message != state || reservation != "released" || code != tc.stored {
				t.Fatalf("request=%s message=%s quota=%s code=%s", state, message, reservation, code)
			}
		})
		if len(rpc.requests) != 1 || (<-rpc.requests).Question != tc.question {
			t.Fatal("expected one RPC for request and replay")
		}
	}
	if f.count(t, "quota_usage_events") != 0 {
		t.Fatal("failed generation spent quota")
	}

	valid := []string{
		"я", strings.Repeat("я", 1999), strings.Repeat("я", 2000), strings.Repeat("я", 2001),
		strings.Repeat("я", 3999), strings.Repeat("я", 4000), strings.Repeat("Aя🙂界", 1000),
	}
	for i, text := range valid {
		key := fmt.Sprintf("valid-%d", i)
		r := send(t, text, key, 200)
		replay := send(t, text, key, 200)
		if !bytes.Equal(r.body, replay.body) || len(rpc.requests) != 1 || (<-rpc.requests).Question != text {
			t.Fatalf("%s: request text changed or replay repeated generation", key)
		}
	}
	if f.count(t, "quota_usage_events") != len(valid) {
		t.Fatal("expected one charge per successful question")
	}
}

func publishChatWidget(t *testing.T, f *agentFixture, owner agentClient, agent string) dto.WidgetSession {
	t.Helper()
	account := owner.identity.AccountID
	if _, err := f.pool.ExecContext(t.Context(), "UPDATE accounts SET company_name='Company' WHERE id=$1", account); err != nil {
		t.Fatal(db.WrapError("prepare widget company", err))
	}
	if _, err := f.pool.ExecContext(t.Context(), "INSERT INTO widget_allowed_origins(account_id,agent_id,origin) VALUES($1,$2,$3)", account, agent, testWidgetOrigin); err != nil {
		t.Fatal(db.WrapError("prepare widget origin", err))
	}
	if _, err := f.pool.ExecContext(t.Context(), "UPDATE agents SET knowledge_revision=1, active_knowledge_revision=1 WHERE id=$1", agent); err != nil {
		t.Fatal(db.WrapError("prepare widget knowledge", err))
	}
	r := f.request(t, owner, http.MethodPost, "/api/v1/agents/"+agent+"/publish",
		`{"knowledge_revision":1,"config_revision":1,"public_sources_enabled":false}`, "publish", "", nil)
	expectAgentStatus(t, r, http.StatusOK)
	id := decodeAgentResponse[models.Agent](t, r).PublicID
	session := f.request(t, agentClient{}, http.MethodPost, widgetSessionsPath, `{"agent_public_id":"`+id+`"}`, "", "", map[string]string{"Origin": testWidgetOrigin})
	expectAgentStatus(t, session, http.StatusCreated)
	return decodeAgentResponse[dto.WidgetSession](t, session)
}
