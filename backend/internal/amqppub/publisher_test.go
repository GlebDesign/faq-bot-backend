package amqppub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"faqbot/backend/internal/messaging"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

func testMessage() messaging.Message {
	return messaging.Message{
		SchemaVersion: 1, EventType: "document.index",
		JobID:           "11111111-1111-4111-8111-111111111111",
		OperationID:     "22222222-2222-4222-8222-222222222222",
		AccountID:       "33333333-3333-4333-8333-333333333333",
		AgentID:         "44444444-4444-4444-8444-444444444444",
		DocumentID:      "55555555-5555-4555-8555-555555555555",
		DocumentVersion: 1, KnowledgeRevision: 1, Attempt: 1,
		RequestID: "request", TraceID: "trace",
	}
}

func TestConfirm(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ack      bool
		returned bool
		want     error
	}{{"ack", true, false, nil}, {"nack", false, false, ErrNack}, {"return and ack", true, true, ErrReturned}, {"return and nack", false, true, ErrReturned}} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 100; i++ {
				confirms := make(chan amqp.Confirmation, 1)
				returns := make(chan amqp.Return, 1)
				if tc.returned {
					returns <- amqp.Return{}
				}
				confirms <- amqp.Confirmation{DeliveryTag: 1, Ack: tc.ack}
				p := Publisher{confirms: confirms, returns: returns}
				if err := p.confirm(context.Background()); !errors.Is(err, tc.want) {
					t.Fatalf("got %v want %v", err, tc.want)
				}
				if len(confirms) != 0 || len(returns) != 0 {
					t.Fatal("unconsumed notification")
				}
			}
		})
	}
}

func TestConfirmInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := Publisher{confirms: make(chan amqp.Confirmation), returns: make(chan amqp.Return)}
	err := p.confirm(ctx)
	if !errors.Is(err, ErrUnknown) || !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	closed := make(chan amqp.Confirmation)
	close(closed)
	p.confirms = closed
	if err := p.confirm(context.Background()); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
}

func TestBeforeSend(t *testing.T) {
	p, err := New(Options{URL: "invalid", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	m := testMessage()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = p.Publish(ctx, m)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	err = p.Publish(context.Background(), m)
	if !errors.Is(err, ErrUnavailable) || err.Error() != ErrUnavailable.Error() {
		t.Fatal(err)
	}
	m.EventType = "unknown"
	if err := p.Publish(context.Background(), m); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	p.Close()
	p.Close()
	if err := p.Publish(context.Background(), testMessage()); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestMessageSchema(t *testing.T) {
	schema, err := jsonschema.Compile("../../../contracts/amqp/schema-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(testMessage())
	if err != nil {
		t.Fatal(err)
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(value); err != nil {
		t.Fatal(err)
	}
}

func TestRabbitMQ(t *testing.T) {
	url := os.Getenv("TEST_AMQP_URL")
	if url == "" {
		t.Skip("TEST_AMQP_URL must point to an isolated RabbitMQ")
	}
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal("test broker connection failed")
	}
	defer testClose(t, conn)
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	defer testClose(t, ch)
	if err := ch.ExchangeDeclare("faq.jobs", "direct", false, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.QueueBind(q.Name, "document.index", "faq.jobs", false, nil); err != nil {
		t.Fatal(err)
	}
	p, err := New(Options{URL: url, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	m := testMessage()
	if err := p.Publish(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	delivery, ok, err := ch.Get(q.Name, true)
	if err != nil || !ok {
		t.Fatal("missing routed message", err)
	}
	if delivery.DeliveryMode != amqp.Persistent || delivery.ContentType != "application/json" || delivery.MessageId != m.JobID || delivery.CorrelationId != m.OperationID || delivery.Type != m.EventType || delivery.RoutingKey != m.EventType {
		t.Fatal("incorrect properties")
	}
	var got messaging.Message
	if err := json.Unmarshal(delivery.Body, &got); err != nil || !reflect.DeepEqual(got, m) {
		t.Fatal("identity changed", err)
	}
	m.EventType = "document.delete"
	if err := p.Publish(context.Background(), m); !errors.Is(err, ErrReturned) {
		t.Fatal("expected return", err)
	}
	m.EventType = "document.index"
	if err := p.Publish(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	testClose(t, p.socket)
	err = p.Publish(context.Background(), m)
	if err != nil && !errors.Is(err, ErrUnknown) && !errors.Is(err, ErrUnavailable) {
		t.Fatal("expected uncertain outcome", err)
	}
	if err := p.Publish(context.Background(), m); err != nil {
		t.Fatal("reconnect failed", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := p.Publish(context.Background(), m)
			if err != nil && !errors.Is(err, ErrClosed) {
				t.Error(err)
			}
		}()
	}
	p.Close()
	wg.Wait()
}

func TestInvalidMessages(t *testing.T) {
	p, err := New(Options{URL: "invalid", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, mutate := range []func(*messaging.Message){
		func(m *messaging.Message) { m.Attempt = 0 },
		func(m *messaging.Message) { m.Attempt = 101 },
		func(m *messaging.Message) { m.DocumentVersion = 0 },
		func(m *messaging.Message) { m.CoverageRunID = m.JobID },
		func(m *messaging.Message) { m.Status = "completed" },
		func(m *messaging.Message) { m.RequestID = string([]byte{0xff}) },
		func(m *messaging.Message) { m.TraceID = strings.Repeat("я", 129) },
	} {
		m := testMessage()
		mutate(&m)
		if err := p.Publish(context.Background(), m); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
}

func TestHandshakeCancellationAndClose(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer testClose(t, listener)
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := listener.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	p, err := New(Options{URL: "amqp://" + listener.Addr().String() + "/", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	result := make(chan error, 1)
	go func() { result <- p.Publish(context.Background(), testMessage()) }()
	select {
	case c := <-accepted:
		defer testClose(t, c)
	case <-time.After(2 * time.Second):
		t.Fatal("connection not accepted")
	}
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("close blocked")
	}
	if err := <-result; !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestBrokerUnavailable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	p, err := New(Options{URL: "amqp://user:secret@" + addr + "/", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	err = p.Publish(context.Background(), testMessage())
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUnknown) || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), addr) {
		t.Fatal("unexpected error classification")
	}
}

func testClose(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Error("close failed", err)
	}
}

func TestCommandVariants(t *testing.T) {
	schema, err := jsonschema.Compile("../../../contracts/amqp/schema-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"document.index", "document.delete", "document.reindex", "coverage.run"} {
		t.Run(event, func(t *testing.T) {
			m := testMessage()
			m.EventType = event
			if event == "coverage.run" {
				m.CoverageRunID = m.DocumentID
				m.DocumentID = ""
				m.DocumentVersion = 0
			}
			if !validMessage(m) {
				t.Fatal("valid command rejected")
			}
			data, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			var value any
			if err := json.Unmarshal(data, &value); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(value); err != nil {
				t.Fatal(err)
			}
		})
	}
}
