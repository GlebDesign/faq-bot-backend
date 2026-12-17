package resultconsumer

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"faqbot/backend/internal/messaging"

	amqp "github.com/rabbitmq/amqp091-go"
)

type signalApply struct{ applied chan struct{} }

func (a signalApply) Apply(ctx context.Context, _ messaging.Message) error {
	select {
	case a.applied <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestConsumerRabbitMQ(t *testing.T) {
	url := os.Getenv("TEST_AMQP_URL")
	if url == "" {
		t.Skip("set TEST_AMQP_URL to an isolated test vhost")
	}
	for _, kind := range []string{"direct", "topic"} {
		t.Run(kind, func(t *testing.T) { testConsumerRabbitMQ(t, url, kind) })
	}
}

func testConsumerRabbitMQ(t *testing.T, url, kind string) {
	t.Helper()
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal("test broker connection failed")
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal("test broker channel failed")
	}
	defer func() { _ = ch.Close() }()
	if err := ch.ExchangeDeclare("faq.job-results", kind, true, false, false, false, nil); err != nil {
		t.Fatal("cannot create preconfigured results exchange")
	}
	defer func() {
		if err := ch.ExchangeDelete("faq.job-results", false, false); err != nil {
			t.Error("cannot remove test results exchange")
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	applied := make(chan struct{}, 1)
	go func() {
		defer close(done)
		New(url, kind, "", signalApply{applied}, slog.New(slog.NewTextHandler(io.Discard, nil))).Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		probe, err := conn.Channel()
		if err != nil {
			t.Fatal("test broker unavailable")
		}
		info, inspectErr := probe.QueueDeclarePassive(queue, true, false, false, false, nil)
		_ = probe.Close()
		if inspectErr == nil && info.Consumers > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("consumer did not declare queue")
		}
		time.Sleep(50 * time.Millisecond)
	}
	id := "00000000-0000-4000-8000-000000000001"
	chunks := int64(1)
	msg := messaging.Message{SchemaVersion: 1, EventType: "document.index.completed", Status: "completed", JobID: id, OperationID: id, AccountID: id, AgentID: id, DocumentID: id, DocumentVersion: 1, KnowledgeRevision: 1, Attempt: 1, RequestID: "r", TraceID: "t", ChunksIndexed: &chunks}
	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, payload := range [][]byte{body, []byte("invalid")} {
		if err := ch.Publish("faq.job-results", "jobs.completed", true, false, amqp.Publishing{Body: payload, Type: msg.EventType, DeliveryMode: amqp.Persistent}); err != nil {
			t.Fatal("publish failed")
		}
	}
	select {
	case <-applied:
	case <-time.After(10 * time.Second):
		t.Fatal("result not applied")
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		d, ok, err := ch.Get(deadQueue, true)
		if err != nil {
			t.Fatal("DLQ read failed")
		}
		if ok {
			if string(d.Body) != "invalid" {
				t.Fatal("unexpected DLQ message")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("poison message not delivered to DLQ")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
