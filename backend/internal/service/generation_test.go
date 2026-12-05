package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"faqbot/backend/internal/models"
)

type generationQuotaFunc func(context.Context, string, string, time.Duration) (time.Time, error)

func (f generationQuotaFunc) Reserve(ctx context.Context, accountID, requestID string, timeout time.Duration) (time.Time, error) {
	return f(ctx, accountID, requestID, timeout)
}

func (f generationQuotaFunc) ReadGeneration(context.Context, string, string) (models.AIRequest, error) {
	return models.AIRequest{}, ErrInvalidGeneration
}

func (f generationQuotaFunc) Settle(context.Context, context.Context, string, string, models.GenerationOutcome) (models.AIRequest, error) {
	return models.AIRequest{}, ErrInvalidGeneration
}

func TestGenerationRejectsInvalidOrCanceledStart(t *testing.T) {
	const accountID = "00000000-0000-4000-8000-000000000001"
	const requestID = "00000000-0000-4000-8000-000000000002"
	store := generationQuotaFunc(func(context.Context, string, string, time.Duration) (time.Time, error) {
		t.Fatal("start reached quota store")
		return time.Time{}, nil
	})
	generation := NewGeneration(store)
	generate := func(context.Context) (*string, error) {
		t.Fatal("start reached adapter")
		return nil, nil
	}
	for _, tc := range []struct {
		accountID, requestID string
		timeout              time.Duration
		generate             func(context.Context) (*string, error)
	}{
		{accountID, requestID, time.Second, nil},
		{accountID, requestID, time.Nanosecond, generate},
		{accountID, "", time.Second, generate},
		{"invalid", requestID, time.Second, generate},
	} {
		if _, err := generation.Start(t.Context(), tc.accountID, tc.requestID, tc.timeout, tc.generate); !errors.Is(err, ErrInvalidGeneration) {
			t.Fatalf("invalid start returned %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := generation.Start(ctx, accountID, requestID, time.Second, generate); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled start returned %v", err)
	}
}

func TestGenerationSkipsAdapterAfterCancelAtCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deadline := time.Now().Add(time.Minute)
	store := generationQuotaFunc(func(context.Context, string, string, time.Duration) (time.Time, error) {
		cancel()
		return deadline, nil
	})
	generation := NewGeneration(store)
	result, err := generation.Start(ctx, "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", time.Minute, func(context.Context) (*string, error) {
		t.Fatal("adapter ran after cancel")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) || !result.Deadline.Equal(deadline) {
		t.Fatalf("canceled start did not return committed deadline: %+v %v", result, err)
	}
}

func TestGenerationReportsCancellationDuringAdapter(t *testing.T) {
	adapterErr := errors.New("adapter failure")
	for _, callbackErr := range []error{nil, adapterErr} {
		ctx, cancel := context.WithCancel(t.Context())
		deadline := time.Now().Add(time.Hour)
		store := generationQuotaFunc(func(context.Context, string, string, time.Duration) (time.Time, error) {
			return deadline, nil
		})
		result, err := NewGeneration(store).Start(ctx, "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", time.Minute, func(adapterCtx context.Context) (*string, error) {
			got, ok := adapterCtx.Deadline()
			if !ok || got.After(time.Now().Add(time.Minute)) {
				t.Error("adapter deadline exceeded its local timeout")
			}
			cancel()
			answer := "не применять"
			return &answer, callbackErr
		})
		cancel()
		if !errors.Is(err, context.Canceled) || callbackErr != nil && !errors.Is(err, callbackErr) || result.Answer != nil || !result.Deadline.Equal(deadline) {
			t.Fatalf("canceled adapter returned %+v, %v", result, err)
		}
	}
}

type concurrentGenerationStore struct {
	mu       sync.Mutex
	reserved bool
	settles  int
	request  models.AIRequest
}

func (s *concurrentGenerationStore) Reserve(_ context.Context, _, _ string, timeout time.Duration) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reserved {
		return time.Time{}, ErrQuotaAlreadyReserved
	}
	s.reserved = true
	return time.Now().Add(timeout), nil
}

func (s *concurrentGenerationStore) ReadGeneration(context.Context, string, string) (models.AIRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.request, nil
}

func (s *concurrentGenerationStore) Settle(_ context.Context, _ context.Context, _, _ string, outcome models.GenerationOutcome) (models.AIRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settles++
	s.request.State = "completed"
	if outcome.Answer == nil {
		return models.AIRequest{}, ErrInvalidGeneration
	}
	return s.request, nil
}

func TestGenerationDuplicateDoesNotRunAdapterOrSettleTwice(t *testing.T) {
	store := &concurrentGenerationStore{request: models.AIRequest{ID: "00000000-0000-4000-8000-000000000002", State: "accepted"}}
	generation := NewGeneration(store)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls sync.WaitGroup
	calls.Add(1)
	var generated atomic.Int32
	first := make(chan models.AIRequest, 1)
	firstErr := make(chan error, 1)
	go func() {
		defer calls.Done()
		result, err := generation.Execute(t.Context(), "00000000-0000-4000-8000-000000000001", store.request.ID, time.Second, func(context.Context) (*models.GeneratedAnswer, error) {
			generated.Add(1)
			close(entered)
			<-release
			return &models.GeneratedAnswer{Answer: "answer", HasAnswer: true, KnowledgeRevision: 1}, nil
		})
		first <- result
		firstErr <- err
	}()
	<-entered
	second, err := generation.Execute(t.Context(), "00000000-0000-4000-8000-000000000001", store.request.ID, time.Second, func(context.Context) (*models.GeneratedAnswer, error) {
		generated.Add(1)
		return &models.GeneratedAnswer{Answer: "duplicate", HasAnswer: true, KnowledgeRevision: 1}, nil
	})
	if err != nil || second.State != "accepted" {
		t.Fatalf("duplicate generation returned %+v, %v", second, err)
	}
	close(release)
	calls.Wait()
	if result, err := <-first, <-firstErr; err != nil || result.State != "completed" {
		t.Fatalf("first generation returned %+v, %v", result, err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if generated.Load() != 1 || store.settles != 1 {
		t.Fatalf("duplicate caused generated=%d settlements=%d", generated.Load(), store.settles)
	}
}
