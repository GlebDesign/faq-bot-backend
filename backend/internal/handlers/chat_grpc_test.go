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
	"io"
	"math/big"
	"net"
	"net/http"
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

func TestChatHTTPGenerationGRPCSQL(t *testing.T) {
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
	if req.GetQuestion() == chatRPCDeadlineQuestion {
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
