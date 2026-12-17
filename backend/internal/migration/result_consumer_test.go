package migration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

type resultAuditFailure struct{}

func (resultAuditFailure) WriteInTx(context.Context, *sql.Tx, models.AuditActor, models.AuditEvent) error {
	return errors.New("audit unavailable")
}

func TestResultApplication(t *testing.T) {
	dsn, pool := database(t)
	if err := Apply(t.Context(), dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO accounts(id) VALUES($1),($2)", chatID(1), chatID(2))
	exec("INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'a','a'),($3,$2,'b','b'),($4,$5,'c','c')", chatID(3), chatID(1), chatID(4), chatID(5), chatID(2))
	exec("INSERT INTO documents(id,account_id,agent_id) VALUES($1,$2,$3)", chatID(6), chatID(1), chatID(3))
	exec("INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key,knowledge_revision) VALUES($1,$2,$3,1,'key',1)", chatID(1), chatID(3), chatID(6))
	exec("UPDATE documents SET current_version=1")
	exec("INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,'document.index',$3,$4,$5,1,'r','t',1,1)", chatID(7), chatID(8), chatID(1), chatID(3), chatID(6))
	exec("UPDATE document_versions SET current_job_id=$1", chatID(7))
	exec("INSERT INTO job_outbox(job_id,attempt) VALUES($1,1)", chatID(7))
	chunks := int64(2)
	msg := messaging.Message{SchemaVersion: 1, EventType: "document.index.completed", Status: "completed", JobID: chatID(7), OperationID: chatID(8), AccountID: chatID(1), AgentID: chatID(3), DocumentID: chatID(6), DocumentVersion: 1, KnowledgeRevision: 1, Attempt: 1, RequestID: "r", TraceID: "t", ChunksIndexed: &chunks}
	store := repository.NewDocumentUploads(pool)
	results := service.NewResults(pool, store, service.NewAudit(repository.NewAudit()))
	fail := service.NewResults(pool, store, resultAuditFailure{})
	if err := fail.Apply(t.Context(), msg); err == nil {
		t.Fatal("audit failure accepted")
	}
	check := func(query string, want string) {
		t.Helper()
		var got string
		if err := pool.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: got %q want %q (%v)", query, got, want, err)
		}
	}
	check("SELECT status FROM document_versions", "pending")
	check("SELECT status FROM jobs", "pending")
	check("SELECT count(*)::text FROM job_inbox", "0")
	check("SELECT count(*)::text FROM audit_events", "0")
	for _, mutate := range []func(*messaging.Message){
		func(m *messaging.Message) { m.AccountID = chatID(2) },
		func(m *messaging.Message) { m.AgentID = chatID(4) },
		func(m *messaging.Message) { m.DocumentVersion = 2 },
		func(m *messaging.Message) { m.Attempt = 2 },
		func(m *messaging.Message) { m.KnowledgeRevision = 2 },
	} {
		other := msg
		mutate(&other)
		if err := results.Apply(t.Context(), other); !errors.Is(err, repository.ErrScope) {
			t.Fatalf("scope: %v", err)
		}
	}
	claim, err := repository.ClaimOutbox(t.Context(), pool, time.Minute)
	if err != nil || claim == nil {
		t.Fatal(err)
	}
	if err := repository.MarkOutbox(t.Context(), pool, claim); err != nil {
		t.Fatal(err)
	}
	check("SELECT status FROM document_versions", "processing")
	check("SELECT status FROM jobs", "queued")
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- results.Apply(context.Background(), msg) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	check("SELECT status FROM document_versions", "ready")
	check("SELECT status FROM jobs", "completed")
	check("SELECT count(*)::text FROM job_inbox", "1")
	check("SELECT count(*)::text FROM audit_events", "1")
	if err := results.Apply(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	check("SELECT count(*)::text FROM audit_events", "1")
	changed := int64(3)
	conflict := msg
	conflict.ChunksIndexed = &changed
	if err := results.Apply(t.Context(), conflict); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("conflict", err)
	}
}

func TestEarlyResultAndLateMark(t *testing.T) {
	dsn, pool := database(t)
	if err := Apply(t.Context(), dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO accounts(id) VALUES($1)", chatID(1))
	exec("INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'a','a')", chatID(3), chatID(1))
	exec("INSERT INTO documents(id,account_id,agent_id) VALUES($1,$2,$3)", chatID(6), chatID(1), chatID(3))
	exec("INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key,knowledge_revision) VALUES($1,$2,$3,1,'key',1)", chatID(1), chatID(3), chatID(6))
	exec("UPDATE documents SET current_version=1")
	exec("INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,'document.index',$3,$4,$5,1,'r','t',1,1)", chatID(7), chatID(8), chatID(1), chatID(3), chatID(6))
	exec("UPDATE document_versions SET current_job_id=$1", chatID(7))
	exec("INSERT INTO job_outbox(job_id,attempt) VALUES($1,1)", chatID(7))
	claim, err := repository.ClaimOutbox(t.Context(), pool, time.Minute)
	if err != nil || claim == nil {
		t.Fatal(err)
	}
	results := service.NewResults(pool, repository.NewDocumentUploads(pool), service.NewAudit(repository.NewAudit()))
	msg := messaging.Message{SchemaVersion: 1, EventType: "document.index.failed", Status: "failed", ErrorCode: json.RawMessage(`"processing_failed"`), JobID: chatID(7), OperationID: chatID(8), AccountID: chatID(1), AgentID: chatID(3), DocumentID: chatID(6), DocumentVersion: 1, KnowledgeRevision: 1, Attempt: 1, RequestID: "r", TraceID: "t"}
	if err := results.Apply(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkOutbox(t.Context(), pool, claim); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"jobs", "document_versions"} {
		var status string
		if err := pool.QueryRow("SELECT status FROM " + table).Scan(&status); err != nil || status != "failed" {
			t.Fatal(table, status, err)
		}
	}
}

func TestCandidateAndCoverageResults(t *testing.T) {
	dsn, pool := database(t)
	if err := Apply(t.Context(), dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO accounts(id) VALUES($1)", chatID(1))
	exec("INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'a','a')", chatID(3), chatID(1))
	exec("INSERT INTO documents(id,account_id,agent_id) VALUES($1,$2,$3)", chatID(6), chatID(1), chatID(3))
	exec("INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key,knowledge_revision,status) VALUES($1,$2,$3,1,'one',1,'ready'),($1,$2,$3,2,'two',2,'pending')", chatID(1), chatID(3), chatID(6))
	exec("UPDATE documents SET current_version=1")
	exec("INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,'document.reindex',$3,$4,$5,2,'r','t',2,1)", chatID(7), chatID(8), chatID(1), chatID(3), chatID(6))
	exec("UPDATE document_versions SET current_job_id=$1 WHERE version=2", chatID(7))
	exec("INSERT INTO job_outbox(job_id,attempt) VALUES($1,1)", chatID(7))
	results := service.NewResults(pool, repository.NewDocumentUploads(pool), service.NewAudit(repository.NewAudit()))
	claim, err := repository.ClaimOutbox(t.Context(), pool, time.Minute)
	if err != nil || claim == nil {
		t.Fatal(err)
	}
	if err := repository.MarkOutbox(t.Context(), pool, claim); err != nil {
		t.Fatal(err)
	}
	msg := messaging.Message{SchemaVersion: 1, EventType: "document.reindex.failed", Status: "failed", ErrorCode: json.RawMessage(`"processing_failed"`), JobID: chatID(7), OperationID: chatID(8), AccountID: chatID(1), AgentID: chatID(3), DocumentID: chatID(6), DocumentVersion: 2, KnowledgeRevision: 2, Attempt: 1, RequestID: "r", TraceID: "t"}
	if err := results.Apply(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := pool.QueryRow("SELECT version FROM visible_document_versions").Scan(&version); err != nil || version != 1 {
		t.Fatal("active version lost", version, err)
	}
	exec("INSERT INTO coverage_runs(id,account_id,agent_id,knowledge_revision) VALUES($1,$2,$3,2)", chatID(9), chatID(1), chatID(3))
	exec("INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,coverage_run_id,request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,'coverage.run',$3,$4,$5,'r','t',2,1)", chatID(10), chatID(11), chatID(1), chatID(3), chatID(9))
	exec("UPDATE coverage_runs SET current_job_id=$1", chatID(10))
	exec("INSERT INTO job_outbox(job_id,attempt) VALUES($1,1)", chatID(10))
	claim, err = repository.ClaimOutbox(t.Context(), pool, time.Minute)
	if err != nil || claim == nil {
		t.Fatal(err)
	}
	if err := repository.MarkOutbox(t.Context(), pool, claim); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := pool.QueryRow("SELECT status FROM coverage_runs").Scan(&status); err != nil || status != "running" {
		t.Fatal(status, err)
	}
	msg = messaging.Message{SchemaVersion: 1, EventType: "coverage.run.completed", Status: "completed", JobID: chatID(10), OperationID: chatID(11), AccountID: chatID(1), AgentID: chatID(3), CoverageRunID: chatID(9), KnowledgeRevision: 2, Attempt: 1, RequestID: "r", TraceID: "t", Results: []messaging.CoverageResult{{Question: "q", HasAnswer: true, Answer: "a"}}}
	if err := results.Apply(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow("SELECT status FROM coverage_runs WHERE results->0->>'answer'='a'").Scan(&status); err != nil || status != "completed" {
		t.Fatal(status, err)
	}
}
