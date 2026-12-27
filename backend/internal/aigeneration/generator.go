package aigeneration

import (
	"context"
	"errors"

	"faqbot/backend/internal/aiclient"
	"faqbot/backend/internal/aipb"
	"faqbot/backend/internal/models"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

type Client interface {
	Generate(context.Context, *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error)
}

type Generator struct{ client Client }

func New(client Client) (*Generator, error) {
	if client == nil {
		return nil, errors.New("AI client is required")
	}
	return &Generator{client: client}, nil
}

func (g *Generator) Generate(ctx context.Context, requestID, accountID, agentID, conversationID string, input models.ChatGenerationContext) (*models.GeneratedAnswer, error) {
	history := make([]*aipb.HistoryMessage, 0, len(input.History))
	for _, message := range input.History {
		history = append(history, &aipb.HistoryMessage{Role: message.Role, Text: message.Text})
	}
	request := &aipb.GenerateAnswerRequest{
		RequestId: requestID, TraceId: requestID, AccountId: accountID,
		AgentId: agentID, ConversationId: conversationID, Question: input.Question,
		History: history, KnowledgeRevision: &input.KnowledgeRevision,
	}
	for len(request.History) > 0 && proto.Size(request) > aiclient.MaxRequestBytes {
		request.History = request.History[min(2, len(request.History)):]
	}
	response, err := g.client.Generate(ctx, request)
	if err != nil {
		return nil, generationError(err)
	}
	if response == nil || response.GetRequestId() != requestID || response.GetKnowledgeRevision() != input.KnowledgeRevision {
		return nil, &aiclient.CallError{Code: codes.DataLoss}
	}
	if len(response.GetSources()) > 5 {
		return nil, &aiclient.CallError{Code: codes.DataLoss}
	}
	answer := &models.GeneratedAnswer{
		Answer: response.GetAnswer(), HasAnswer: response.GetHasAnswer(),
		KnowledgeRevision: response.GetKnowledgeRevision(), Sources: make([]models.SourceClaim, 0, len(response.GetSources())),
	}
	for _, source := range response.GetSources() {
		if source.GetDocumentId() == "" || source.GetDocumentVersion() < 1 || source.GetChunkId() == "" || source.GetExcerpt() == "" {
			return nil, &aiclient.CallError{Code: codes.DataLoss}
		}
		answer.Sources = append(answer.Sources, models.SourceClaim{
			DocumentID: source.GetDocumentId(), DocumentVersion: source.GetDocumentVersion(),
			ChunkID: source.GetChunkId(), Excerpt: source.GetExcerpt(),
		})
	}
	return answer, nil
}

func generationError(err error) error {
	var callErr *aiclient.CallError
	if !errors.As(err, &callErr) {
		return err
	}
	switch callErr.Code {
	case codes.InvalidArgument:
		return errors.Join(models.GenerationRejected, err)
	case codes.ResourceExhausted:
		return errors.Join(models.GenerationExhausted, err)
	case codes.FailedPrecondition:
		return errors.Join(models.GenerationPrecondition, err)
	case codes.Internal:
		return errors.Join(models.GenerationInternal, err)
	default:
		return err
	}
}
