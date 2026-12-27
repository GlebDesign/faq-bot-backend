package aigeneration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"faqbot/backend/internal/aiclient"
	"faqbot/backend/internal/aipb"
	"faqbot/backend/internal/models"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

type clientFunc func(context.Context, *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error)

func (f clientFunc) Generate(ctx context.Context, req *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
	return f(ctx, req)
}

func TestGenerateUsesServerScopeAndRequestID(t *testing.T) {
	client := clientFunc(func(_ context.Context, req *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
		if req.GetRequestId() != "request" || req.GetTraceId() != "request" || req.GetAccountId() != "account" ||
			req.GetAgentId() != "agent" || req.GetConversationId() != "conversation" || req.GetQuestion() != "question" ||
			req.GetKnowledgeRevision() != 4 || len(req.GetHistory()) != 2 || req.GetHistory()[0].GetRole() != "user" ||
			req.GetHistory()[0].GetText() != "previous question" || req.GetHistory()[1].GetRole() != "assistant" ||
			req.GetHistory()[1].GetText() != "previous answer" {
			t.Fatalf("unexpected AI request: %+v", req)
		}
		return &aipb.GenerateAnswerResponse{RequestId: req.GetRequestId(), Answer: "answer", HasAnswer: true, KnowledgeRevision: 4}, nil
	})
	generator, err := New(client)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := generator.Generate(t.Context(), "request", "account", "agent", "conversation", models.ChatGenerationContext{
		Question: "question", KnowledgeRevision: 4, History: []models.ChatHistoryMessage{
			{Role: "user", Text: "previous question"}, {Role: "assistant", Text: "previous answer"},
		},
	})
	if err != nil || answer.Answer != "answer" || !answer.HasAnswer || answer.KnowledgeRevision != 4 {
		t.Fatalf("got answer %+v, error %v", answer, err)
	}
}

func TestGenerateFitsHistoryInRequestLimit(t *testing.T) {
	answer := strings.Repeat("📖", 8500)
	generator, err := New(clientFunc(func(_ context.Context, req *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
		history := req.GetHistory()
		if proto.Size(req) > aiclient.MaxRequestBytes || req.GetQuestion() != "Следующий вопрос" ||
			len(history) != 2 || history[0].GetText() != "Недавний вопрос" || history[1].GetText() != answer {
			t.Errorf("unexpected request size or history: size=%d history=%d", proto.Size(req), len(history))
		}
		return &aipb.GenerateAnswerResponse{RequestId: req.GetRequestId(), Answer: "Ответ", HasAnswer: true, KnowledgeRevision: 4}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = generator.Generate(t.Context(), "request", "account", "agent", "conversation", models.ChatGenerationContext{
		Question: "Следующий вопрос", KnowledgeRevision: 4, History: []models.ChatHistoryMessage{
			{Role: "user", Text: "Первый вопрос"}, {Role: "assistant", Text: answer},
			{Role: "user", Text: "Старый вопрос"}, {Role: "assistant", Text: answer},
			{Role: "user", Text: "Недавний вопрос"}, {Role: "assistant", Text: answer},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGenerateWireSizeBoundary(t *testing.T) {
	revision := int64(4)
	oldAnswer := strings.Repeat("📖", 15000)
	request := &aipb.GenerateAnswerRequest{
		RequestId: "request", TraceId: "request", AccountId: "account", AgentId: "agent", ConversationId: "conversation",
		Question: "Следующий вопрос", KnowledgeRevision: &revision,
		History: []*aipb.HistoryMessage{
			{Role: "user", Text: "Старый вопрос"}, {Role: "assistant", Text: oldAnswer},
			{Role: "user", Text: "Недавний вопрос"}, {Role: "assistant", Text: "Недавний ответ"},
		},
	}
	padding := 64000 - proto.Size(request)
	for _, tc := range []struct {
		name      string
		wireSize  int
		wantFirst int
	}{
		{name: "at limit", wireSize: 64000},
		{name: "one byte over", wireSize: 64001, wantFirst: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request.History[1].Text = oldAnswer + strings.Repeat("x", padding+tc.wireSize-64000)
			if got := proto.Size(request); got != tc.wireSize {
				t.Fatalf("fixture is %d bytes, want %d", got, tc.wireSize)
			}
			want := proto.Clone(request).(*aipb.GenerateAnswerRequest)
			want.History = want.History[tc.wantFirst:]
			generator, err := New(clientFunc(func(_ context.Context, req *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
				if !proto.Equal(req, want) {
					t.Errorf("wire size = %d, want %d, history length = %d, want %d", proto.Size(req), proto.Size(want), len(req.History), len(want.History))
				}
				return &aipb.GenerateAnswerResponse{RequestId: req.GetRequestId(), Answer: "Ответ", HasAnswer: true, KnowledgeRevision: revision}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			input := models.ChatGenerationContext{Question: request.Question, KnowledgeRevision: revision}
			for _, msg := range request.History {
				input.History = append(input.History, models.ChatHistoryMessage{Role: msg.Role, Text: msg.Text})
			}
			if _, err := generator.Generate(t.Context(), request.RequestId, request.AccountId, request.AgentId, request.ConversationId, input); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGenerateRejectsMismatchedRequestID(t *testing.T) {
	generator, err := New(clientFunc(func(context.Context, *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
		return &aipb.GenerateAnswerResponse{RequestId: "different"}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := generator.Generate(t.Context(), "request", "account", "agent", "conversation", models.ChatGenerationContext{Question: "question", KnowledgeRevision: 1}); err == nil {
		t.Fatal("mismatched request ID was accepted")
	}
	if _, err := New(nil); err == nil {
		t.Fatal("nil client was accepted")
	}
}

func TestGenerateRejectsUnverifiedSourcesAndRevision(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response *aipb.GenerateAnswerResponse
	}{
		{name: "sources", response: &aipb.GenerateAnswerResponse{RequestId: "request", Answer: "answer", HasAnswer: true, KnowledgeRevision: 4, Sources: []*aipb.Source{{DocumentId: "document"}}}},
		{name: "revision", response: &aipb.GenerateAnswerResponse{RequestId: "request", Answer: "answer", HasAnswer: true, KnowledgeRevision: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			generator, err := New(clientFunc(func(context.Context, *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
				return tc.response, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			_, err = generator.Generate(t.Context(), "request", "account", "agent", "conversation", models.ChatGenerationContext{Question: "question", KnowledgeRevision: 4})
			if err == nil {
				t.Fatalf("unverified AI response was accepted: %v", err)
			}
		})
	}
}

func TestGeneratePreservesSourceClaim(t *testing.T) {
	generator, err := New(clientFunc(func(_ context.Context, req *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
		return &aipb.GenerateAnswerResponse{
			RequestId: req.GetRequestId(), Answer: "Ответ", HasAnswer: true, KnowledgeRevision: req.GetKnowledgeRevision(),
			Sources: []*aipb.Source{{DocumentId: "document", DocumentVersion: 3, ChunkId: "chunk", Excerpt: "Цитата"}},
		}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	answer, err := generator.Generate(t.Context(), "request", "account", "agent", "conversation",
		models.ChatGenerationContext{Question: "Вопрос", KnowledgeRevision: 4})
	want := models.SourceClaim{DocumentID: "document", DocumentVersion: 3, ChunkID: "chunk", Excerpt: "Цитата"}
	if err != nil || len(answer.Sources) != 1 || answer.Sources[0] != want {
		t.Fatalf("unexpected source: %+v, %v", answer, err)
	}
}

func TestGeneratePreservesRPCFailure(t *testing.T) {
	for _, tc := range []struct {
		code codes.Code
		want models.GenerationFailure
	}{
		{codes.InvalidArgument, models.GenerationRejected},
		{codes.ResourceExhausted, models.GenerationExhausted},
		{codes.FailedPrecondition, models.GenerationPrecondition},
		{codes.Internal, models.GenerationInternal},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			cause := fmt.Errorf("generate answer: %w", &aiclient.CallError{Code: tc.code})
			generator, err := New(clientFunc(func(context.Context, *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
				return nil, cause
			}))
			if err != nil {
				t.Fatal(err)
			}
			_, err = generator.Generate(t.Context(), "request", "account", "agent", "conversation",
				models.ChatGenerationContext{Question: "Вопрос", KnowledgeRevision: 1})
			if !errors.Is(err, tc.want) || !errors.Is(err, cause) {
				t.Fatalf("expected %s and original error, got %v", tc.want, err)
			}
		})
	}
}
