package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"faqbot/backend/internal/amqppub"
	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/outbox"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/resultconsumer"
	"faqbot/backend/internal/service"
	"faqbot/backend/internal/storage/postgres"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestReindexAndRecoverDocumentFromDLQ(t *testing.T) {
	broker := os.Getenv("TEST_AMQP_URL")
	if broker == "" {
		t.Skip("TEST_AMQP_URL must point to an isolated RabbitMQ")
	}
	f := newAgentFixture(t)
	store := repository.NewDocumentUploads(f.pool)
	docs := service.NewDocuments(f.pool, store, postgres.NewOriginals(f.pool), f.store, f.audit, agentCursorKey)
	f.server.Close()
	f.server = httptest.NewServer(NewHandler(&Health{}, NewAuthHandler(f.auth, agentOrigin, true),
		NewAgentHandler(f.auth, f.agents, agentOrigin), NewDocumentHandler(f.auth, docs, agentOrigin)))
	t.Cleanup(f.server.Close)
	owner := f.login(t, "document-dlq-owner@example.org")
	foreign := f.login(t, "document-dlq-foreign@example.org")

	conn, err := amqp.Dial(broker)
	if err != nil {
		t.Fatal("test broker connection failed")
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ch.Close() }()
	if err := ch.ExchangeDeclare("faq.jobs", "direct", false, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
	dead, err := ch.QueueDeclare(fmt.Sprintf("test.documents.%d.dlq", time.Now().UnixNano()), true, false, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = ch.QueueDelete(dead.Name, false, false, false) }()
	work, err := ch.QueueDeclare("", false, false, true, false, amqp.Table{
		"x-dead-letter-exchange": "", "x-dead-letter-routing-key": dead.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"document.index", "document.reindex"} {
		if err := ch.QueueBind(work.Name, key, "faq.jobs", false, nil); err != nil {
			t.Fatal(err)
		}
	}
	pub, err := amqppub.New(amqppub.Options{URL: broker, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(t.Context())
	relayDone := make(chan struct{})
	consumerDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		outbox.New(f.pool, pub, logger).Run(ctx)
	}()
	go func() {
		defer close(consumerDone)
		resultconsumer.New(broker, "direct", dead.Name, service.NewResults(f.pool, store, f.audit), logger).Run(ctx)
	}()
	defer func() {
		cancel()
		<-consumerDone
		<-relayDone
	}()
	deadline := time.Now().Add(8 * time.Second)
	for {
		info, err := ch.QueueDeclarePassive(dead.Name, true, false, false, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if info.Consumers == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("document DLQ consumer not connected")
		}
		time.Sleep(25 * time.Millisecond)
	}

	agent := documentAgent(t, f, owner, "dlq-agent")
	response := f.request(t, owner, "POST", "/api/v1/agents/"+agent+"/documents",
		`{"name":"Доставка","text":"Доставка стоит 500 рублей."}`, "upload", "", nil)
	expectAgentStatus(t, response, 202)
	doc := decodeAgentResponse[service.Document](t, response)
	readWork := func() (amqp.Delivery, messaging.Message) {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
			delivery, ok, err := ch.Get(work.Name, false)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				var msg messaging.Message
				if err := json.Unmarshal(delivery.Body, &msg); err != nil {
					t.Fatal(err)
				}
				return delivery, msg
			}
		}
		t.Fatal("no index job published")
		return amqp.Delivery{}, messaging.Message{}
	}
	waitJob := func(id, want string) {
		t.Helper()
		var status string
		for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
			if err := f.pool.QueryRowContext(ctx, "SELECT status FROM jobs WHERE id=$1", id).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status == want {
				return
			}
		}
		t.Fatalf("job status = %s, want %s", status, want)
	}
	complete := func(delivery amqp.Delivery, msg messaging.Message) {
		t.Helper()
		job := service.WorkerJob{
			ID: msg.JobID, AccountID: msg.AccountID, AgentID: msg.AgentID, DocumentID: msg.DocumentID,
			OperationID: msg.OperationID, EventType: msg.EventType, RequestID: msg.RequestID, TraceID: msg.TraceID,
			Version: msg.DocumentVersion, Revision: msg.KnowledgeRevision, Attempt: msg.Attempt,
		}
		original, err := store.WorkerOriginal(ctx, job)
		if err != nil || string(original.Content) != "Доставка стоит 500 рублей." {
			t.Fatalf("missing original for version %d: %v", job.Version, err)
		}
		chunkID := sha256.Sum256(fmt.Appendf(nil, "%s:%d:0:%s", msg.DocumentID, msg.DocumentVersion, original.Content))
		chunk := service.IndexChunk{Content: string(original.Content), ID: hex.EncodeToString(chunkID[:])}
		if err := store.RegisterIndexChunks(ctx, job, map[string]service.IndexChunk{chunk.ID: chunk}); err != nil {
			t.Fatal(err)
		}
		count := int64(1)
		msg.EventType += ".completed"
		msg.Status, msg.ChunksIndexed = "completed", &count
		body, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		if err := ch.Publish("faq.job-results", "jobs.completed", true, false, amqp.Publishing{Body: body, Type: msg.EventType}); err != nil {
			t.Fatal(err)
		}
		waitJob(msg.JobID, "completed")
		if err := delivery.Ack(false); err != nil {
			t.Fatal(err)
		}
	}
	checkActive := func(wantVersion, wantRevision int64) {
		t.Helper()
		var version, revision int64
		err := f.pool.QueryRowContext(ctx, `SELECT d.current_version,a.active_knowledge_revision FROM documents d
 JOIN agents a ON (a.account_id,a.id)=(d.account_id,d.agent_id) WHERE d.id=$1`, doc.ID).Scan(&version, &revision)
		if err != nil || version != wantVersion || revision != wantRevision {
			t.Fatalf("visible version=%d revision=%d, want version=%d revision=%d: %v", version, revision, wantVersion, wantRevision, err)
		}
	}

	firstDelivery, first := readWork()
	complete(firstDelivery, first)
	path := "/api/v1/documents/" + doc.ID + "/reindex"
	expectAgentStatus(t, f.request(t, foreign, "POST", path, "", "foreign", "", nil), 404)
	reindex := f.request(t, owner, "POST", path, "", "reindex", "", nil)
	expectAgentStatus(t, reindex, 202)
	delivery, candidate := readWork()
	if candidate.EventType != "document.reindex" || candidate.DocumentVersion != 2 ||
		candidate.KnowledgeRevision != first.KnowledgeRevision+1 || candidate.Attempt != 1 ||
		candidate.JobID != decodeAgentResponse[service.DocumentJob](t, reindex).ID {
		t.Fatalf("unexpected reindex job: %+v", candidate)
	}
	expectAgentStatus(t, f.request(t, owner, "POST", path, "", "parallel", "", nil), 409)
	checkActive(1, first.KnowledgeRevision)
	waitJob(candidate.JobID, "queued")
	if err := delivery.Reject(false); err != nil {
		t.Fatal(err)
	}
	waitJob(candidate.JobID, "failed")
	checkActive(1, first.KnowledgeRevision)
	if err := ch.Publish("", dead.Name, true, false, amqp.Publishing{Body: delivery.Body, Type: delivery.Type}); err != nil {
		t.Fatal(err)
	}
	replayed := f.request(t, owner, "POST", path, "", "reindex", "", nil)
	expectAgentStatus(t, replayed, 202)
	if string(replayed.body) != string(reindex.body) {
		t.Fatal("idempotent response changed after dead lettering")
	}
	expectAgentStatus(t, f.request(t, owner, "POST", path, "", "retry", "", nil), 202)
	retryDelivery, retry := readWork()
	if retry.EventType != candidate.EventType || retry.DocumentVersion != candidate.DocumentVersion ||
		retry.KnowledgeRevision != candidate.KnowledgeRevision || retry.OperationID != candidate.OperationID ||
		retry.Attempt != 2 || retry.JobID == candidate.JobID {
		t.Fatalf("unexpected retry job: %+v", retry)
	}
	complete(retryDelivery, retry)
	checkActive(2, candidate.KnowledgeRevision)
	if f.count(t, "document_versions") != 2 || f.count(t, "document_originals") != 1 || f.count(t, "job_inbox") != 3 {
		t.Fatal("wrong number of versions, originals or result receipts")
	}
}
