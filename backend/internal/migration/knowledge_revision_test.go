package migration

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

func TestKnowledgeActivationWaitsForEarlierResultsSQL(t *testing.T) {
	pool := chatDatabase(t)
	in := chatInput()
	first := seedRevision(t, pool, in.AccountID, in.AgentID, 111, 1, 1)
	second := seedRevision(t, pool, in.AccountID, in.AgentID, 112, 1, 2)
	third := seedRevision(t, pool, in.AccountID, in.AgentID, 113, 1, 3)
	results := revisionResults(pool)
	for _, result := range []struct {
		job  service.WorkerJob
		want int64
	}{{first, 1}, {third, 1}, {third, 1}, {second, 3}, {first, 3}, {third, 3}} {
		if err := results.Apply(t.Context(), indexCompleted(result.job)); err != nil {
			t.Fatal(err)
		}
		assertActiveRevision(t, pool, in.AgentID, result.want)
	}
	assertRevisionRows(t, pool, 3)
}

func TestKnowledgeActivationRetryAndLateAttemptSQL(t *testing.T) {
	pool := chatDatabase(t)
	in := chatInput()
	first := seedRevision(t, pool, in.AccountID, in.AgentID, 111, 1, 1)
	next := seedRevision(t, pool, in.AccountID, in.AgentID, 112, 1, 2)
	results := revisionResults(pool)
	failed := indexCompleted(first)
	failed.EventType, failed.Status, failed.ChunksIndexed = "document.index.failed", "failed", nil
	failed.ErrorCode = json.RawMessage(`"processing_failed"`)
	if err := results.Apply(t.Context(), failed); err != nil {
		t.Fatal(err)
	}
	if err := results.Apply(t.Context(), indexCompleted(next)); err != nil {
		t.Fatal(err)
	}
	assertActiveRevision(t, pool, in.AgentID, 0)
	retry := first
	retry.ID, retry.Attempt = chatID(220), 2
	writeRevisionJob(t, pool, retry)
	if err := results.Apply(t.Context(), indexCompleted(first)); !errors.Is(err, repository.ErrConflict) {
		t.Fatalf("late success of failed attempt: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- results.Apply(t.Context(), indexCompleted(retry))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertActiveRevision(t, pool, in.AgentID, 2)
	if err := results.Apply(t.Context(), failed); err != nil {
		t.Fatal(err)
	}
	assertActiveRevision(t, pool, in.AgentID, 2)
	assertRevisionRows(t, pool, 3)
}

func TestKnowledgeActivationIgnoresSupersededVersionSQL(t *testing.T) {
	pool := chatDatabase(t)
	in := chatInput()
	first := seedRevision(t, pool, in.AccountID, in.AgentID, 111, 1, 1)
	replacement := seedRevision(t, pool, in.AccountID, in.AgentID, 111, 2, 2)
	results := revisionResults(pool)
	if err := results.Apply(t.Context(), indexCompleted(replacement)); err != nil {
		t.Fatal(err)
	}
	assertActiveRevision(t, pool, in.AgentID, 2)
	if err := results.Apply(t.Context(), indexCompleted(first)); !errors.Is(err, repository.ErrStale) {
		t.Fatalf("late result for superseded version: %v", err)
	}
	assertActiveRevision(t, pool, in.AgentID, 2)
	assertRevisionRows(t, pool, 1)
}

func TestKnowledgeActivationRollsBackOnInvalidChunksOrAuditSQL(t *testing.T) {
	pool := chatDatabase(t)
	in := chatInput()
	job := seedRevision(t, pool, in.AccountID, in.AgentID, 111, 1, 1)
	valid := indexCompleted(job)
	invalid := valid
	invalidCount := int64(2)
	invalid.ChunksIndexed = &invalidCount
	results := revisionResults(pool)
	if err := results.Apply(t.Context(), invalid); !errors.Is(err, repository.ErrConflict) {
		t.Fatalf("unexpected result with wrong chunk count: %v", err)
	}
	quotaExec(t, pool, "DELETE FROM document_index_chunks WHERE job_id=$1", job.ID)
	if err := results.Apply(t.Context(), valid); !errors.Is(err, repository.ErrIndexChunksMissing) {
		t.Fatalf("unexpected result before chunk registration: %v", err)
	}
	assertActiveRevision(t, pool, in.AgentID, 0)
	assertRevisionRows(t, pool, 0)
	registerWorkerChunk(t, pool, job, revisionChunk(job))
	fail := service.NewResults(pool, repository.NewDocumentUploads(pool), resultAuditFailure{})
	if err := fail.Apply(t.Context(), valid); err == nil {
		t.Fatal("expected audit failure")
	}
	assertActiveRevision(t, pool, in.AgentID, 0)
	assertRevisionRows(t, pool, 0)
	if err := results.Apply(t.Context(), valid); err != nil {
		t.Fatal(err)
	}
	assertActiveRevision(t, pool, in.AgentID, 1)
	assertRevisionRows(t, pool, 1)
}

func revisionResults(pool *sql.DB) *service.Results {
	return service.NewResults(pool, repository.NewDocumentUploads(pool), service.NewAudit(repository.NewAudit()))
}

func seedRevision(t *testing.T, pool *sql.DB, account, agent string, document int, version, revision int64) service.WorkerJob {
	t.Helper()
	job := service.WorkerJob{
		ID: chatID(200 + document*10 + int(version)), AccountID: account, AgentID: agent, DocumentID: chatID(document),
		OperationID: chatID(3000 + document*10 + int(version)), EventType: "document.index", RequestID: "req", TraceID: "trace",
		Version: version, Revision: revision, Attempt: 1,
	}
	if version > 1 {
		job.EventType = "document.reindex"
	}
	key := fmt.Sprintf("original/%s/%d", job.DocumentID, version)
	quotaExec(t, pool, "UPDATE agents SET knowledge_revision=$2 WHERE id=$1", agent, revision)
	quotaExec(t, pool, "INSERT INTO documents(id,account_id,agent_id,name) VALUES($1,$2,$3,'Документ') ON CONFLICT(id) DO NOTHING", job.DocumentID, account, agent)
	quotaExec(t, pool, `INSERT INTO document_originals(storage_key,receipt,media_type,content)
 VALUES($1,gen_random_uuid(),'text/plain',convert_to('Текст','UTF8'))`, key)
	quotaExec(t, pool, `INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key,knowledge_revision)
 VALUES($1,$2,$3,$4,$5,$6)`, account, agent, job.DocumentID, version, key, revision)
	writeRevisionJob(t, pool, job)
	return job
}

func writeRevisionJob(t *testing.T, pool *sql.DB, job service.WorkerJob) {
	t.Helper()
	quotaExec(t, pool, `INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,
 request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		job.ID, job.OperationID, job.EventType, job.AccountID, job.AgentID, job.DocumentID, job.Version, job.RequestID, job.TraceID, job.Revision, job.Attempt)
	quotaExec(t, pool, "UPDATE document_versions SET status='pending',error_code=NULL,current_job_id=$1 WHERE document_id=$2 AND version=$3", job.ID, job.DocumentID, job.Version)
	registerWorkerChunk(t, pool, job, revisionChunk(job))
}

func revisionChunk(job service.WorkerJob) service.IndexChunk {
	const content = "Текст"
	hash := sha256.Sum256(fmt.Appendf(nil, "%s:%d:0:%s", job.DocumentID, job.Version, content))
	return service.IndexChunk{Content: content, ID: hex.EncodeToString(hash[:])}
}

func indexCompleted(job service.WorkerJob) messaging.Message {
	count := int64(1)
	return messaging.Message{
		SchemaVersion: 1, EventType: job.EventType + ".completed", Status: "completed", ChunksIndexed: &count,
		JobID: job.ID, OperationID: job.OperationID, AccountID: job.AccountID, AgentID: job.AgentID, DocumentID: job.DocumentID,
		DocumentVersion: job.Version, KnowledgeRevision: job.Revision, RequestID: job.RequestID, TraceID: job.TraceID, Attempt: job.Attempt,
	}
}

func assertActiveRevision(t *testing.T, pool *sql.DB, agent string, want int64) {
	t.Helper()
	var got int64
	err := pool.QueryRowContext(t.Context(), "SELECT active_knowledge_revision FROM agents WHERE id=$1", agent).Scan(&got)
	if err != nil || got != want {
		t.Fatalf("active revision: got %d want %d, %v", got, want, err)
	}
}

func assertRevisionRows(t *testing.T, pool *sql.DB, want int) {
	t.Helper()
	var receipts, audits int
	err := pool.QueryRowContext(t.Context(), "SELECT (SELECT count(*) FROM job_inbox), (SELECT count(*) FROM audit_events)").Scan(&receipts, &audits)
	if err != nil || receipts != want || audits != want {
		t.Fatalf("receipts=%d, audits=%d want %d of each, %v", receipts, audits, want, err)
	}
}

func TestKnowledgeActivationIgnoresLegacyReadyAndTombstonedDocumentsSQL(t *testing.T) {
	pool := chatDatabase(t)
	in := chatInput()
	legacy := seedRevision(t, pool, in.AccountID, in.AgentID, 111, 1, 1)
	deleted := seedRevision(t, pool, in.AccountID, in.AgentID, 112, 1, 2)
	latest := seedRevision(t, pool, in.AccountID, in.AgentID, 113, 1, 3)
	other := seedRevision(t, pool, in.AccountID, chatID(7), 114, 1, 1)
	quotaExec(t, pool, "DELETE FROM document_index_chunks WHERE job_id=$1", legacy.ID)
	quotaExec(t, pool, "UPDATE document_versions SET status='ready' WHERE document_id=$1", legacy.DocumentID)
	quotaExec(t, pool, "UPDATE jobs SET status='completed' WHERE id=$1", legacy.ID)
	quotaExec(t, pool, "UPDATE documents SET tombstoned_at=now() WHERE id=$1", deleted.DocumentID)
	results := revisionResults(pool)
	if err := results.Apply(t.Context(), indexCompleted(latest)); err != nil {
		t.Fatal(err)
	}
	if err := results.Apply(t.Context(), indexCompleted(deleted)); !errors.Is(err, repository.ErrStale) {
		t.Fatalf("late result for tombstoned document: %v", err)
	}
	assertActiveRevision(t, pool, in.AgentID, 3)
	assertActiveRevision(t, pool, other.AgentID, 0)
	assertRevisionRows(t, pool, 1)
}

func TestKnowledgeActivationConcurrentDocumentsSQL(t *testing.T) {
	pool := chatDatabase(t)
	in := chatInput()
	first := seedRevision(t, pool, in.AccountID, in.AgentID, 111, 1, 1)
	second := seedRevision(t, pool, in.AccountID, in.AgentID, 112, 1, 2)
	results := revisionResults(pool)
	errs := make(chan error, 2)
	for _, job := range []service.WorkerJob{first, second} {
		go func() { errs <- results.Apply(t.Context(), indexCompleted(job)) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	assertActiveRevision(t, pool, in.AgentID, 2)
	assertRevisionRows(t, pool, 2)
}

func TestKnowledgeActivationReconcilesVerifiedResultOnReplaySQL(t *testing.T) {
	pool := chatDatabase(t)
	in := chatInput()
	job := seedRevision(t, pool, in.AccountID, in.AgentID, 111, 1, 1)
	results := revisionResults(pool)
	msg := indexCompleted(job)
	if err := results.Apply(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	quotaExec(t, pool, "UPDATE agents SET active_knowledge_revision=0 WHERE id=$1", in.AgentID)
	if err := results.Apply(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	assertActiveRevision(t, pool, in.AgentID, 1)
	assertRevisionRows(t, pool, 1)
}
