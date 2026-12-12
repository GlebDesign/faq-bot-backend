package aigeneration

import (
	"context"
	"strings"
	"testing"

	"faqbot/backend/internal/aiclient"
	"faqbot/backend/internal/aipb"
	"faqbot/backend/internal/models"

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
			{Role: "user", Text: "Старый вопрос"}, {Role: "assistant", Text: answer},
			{Role: "user", Text: "Недавний вопрос"}, {Role: "assistant", Text: answer},
		},
	})
	if err != nil {
		t.Fatal(err)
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
