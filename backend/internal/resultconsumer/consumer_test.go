package resultconsumer

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/repository"

	amqp "github.com/rabbitmq/amqp091-go"
)

type testApply struct {
	calls  int
	err    error
	cancel context.CancelFunc
}

func (a *testApply) Apply(context.Context, messaging.Message) error {
	a.calls++
	if a.cancel != nil {
		a.cancel()
	}
	return a.err
}

type testAck struct{ count int }

func (a *testAck) Ack(uint64, bool) error        { a.count++; return nil }
func (a *testAck) Nack(uint64, bool, bool) error { return errors.New("unexpected nack") }
func (a *testAck) Reject(uint64, bool) error     { return errors.New("unexpected reject") }

func TestDispositionAfterApply(t *testing.T) {
	id := "00000000-0000-4000-8000-000000000001"
	chunks := int64(0)
	msg := messaging.Message{SchemaVersion: 1, EventType: "document.index.completed", Status: "completed", JobID: id, OperationID: id, AccountID: id, AgentID: id, DocumentID: id, DocumentVersion: 1, KnowledgeRevision: 1, Attempt: 1, RequestID: "r", TraceID: "t", ChunksIndexed: &chunks}
	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		err    error
		cancel bool
		ack    int
	}{
		{"committed or duplicate", nil, false, 1},
		{"stale", repository.ErrStale, false, 1},
		{"cancel before ack", nil, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			apply := &testApply{err: tc.err}
			if tc.cancel {
				apply.cancel = cancel
			}
			ack := &testAck{}
			c := New("", "direct", "", apply, nil)
			err := c.handle(ctx, nil, nil, nil, amqp.Delivery{Acknowledger: ack, DeliveryTag: 1, Exchange: "faq.job-results", RoutingKey: "jobs.completed", Type: msg.EventType, Body: body})
			if tc.cancel && !errors.Is(err, context.Canceled) || !tc.cancel && err != nil {
				t.Fatal(err)
			}
			if ack.count != tc.ack || apply.calls != 1 {
				t.Fatal(ack.count, apply.calls)
			}
		})
	}
}

func TestPauseCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if pause(ctx, 1000000000) {
		t.Fatal("pause ignored cancellation")
	}
}

func TestDeadDocumentRejectsDuplicateFields(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	msg := messaging.Message{SchemaVersion: 1, EventType: "document.index", JobID: id, OperationID: id, AccountID: id, AgentID: id, DocumentID: id, DocumentVersion: 1, Attempt: 1, KnowledgeRevision: 1, RequestID: "r", TraceID: "t"}
	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deadDocumentResult(amqp.Delivery{Body: body}); err != nil {
		t.Fatal(err)
	}
	body = append([]byte(`{"attempt":2,`), body[1:]...)
	if _, err := deadDocumentResult(amqp.Delivery{Body: body}); err != messaging.ErrInvalidResult {
		t.Fatal("duplicate field accepted")
	}
}
