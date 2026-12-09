package aiclient

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"faqbot/backend/internal/aipb"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type generateStub func(context.Context, *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error)

func (f generateStub) GenerateAnswer(ctx context.Context, req *aipb.GenerateAnswerRequest, _ ...grpc.CallOption) (*aipb.GenerateAnswerResponse, error) {
	return f(ctx, req)
}

func TestGenerateContextErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rpcCode   codes.Code
		cancel    bool
		wantCode  codes.Code
		wantCause error
	}{
		{"remote deadline", codes.DeadlineExceeded, false, codes.DeadlineExceeded, context.DeadlineExceeded},
		{"remote cancellation", codes.Canceled, false, codes.Canceled, context.Canceled},
		{"success after local cancellation", codes.OK, true, codes.Canceled, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rpcErr := status.Error(tc.rpcCode, "remote error")
			client := Client{timeout: time.Second, stub: generateStub(func(_ context.Context, req *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
				if tc.cancel {
					cancel()
				}
				if rpcErr != nil {
					return nil, rpcErr
				}
				return &aipb.GenerateAnswerResponse{RequestId: req.GetRequestId()}, nil
			})}

			res, err := client.Generate(ctx, &aipb.GenerateAnswerRequest{RequestId: "test-request"})
			var callErr *CallError
			if res != nil || !errors.As(err, &callErr) || callErr.Code != tc.wantCode || !errors.Is(err, tc.wantCause) {
				t.Fatalf("got response %v and error %v, want %s with cause %v", res, err, tc.wantCode, tc.wantCause)
			}
			if rpcErr != nil && !errors.Is(err, rpcErr) {
				t.Fatal("original RPC error was lost")
			}
		})
	}
}

func TestGenerateRejectsMismatchedResponseID(t *testing.T) {
	client := Client{timeout: time.Second, stub: generateStub(func(context.Context, *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
		return &aipb.GenerateAnswerResponse{RequestId: "different"}, nil
	})}
	response, err := client.Generate(t.Context(), &aipb.GenerateAnswerRequest{RequestId: "expected", Question: "private question"})
	var callErr *CallError
	if response != nil || !errors.As(err, &callErr) || callErr.Code != codes.DataLoss || strings.Contains(err.Error(), "private question") {
		t.Fatalf("got response %v and error %v, want redacted DATA_LOSS", response, err)
	}
}
