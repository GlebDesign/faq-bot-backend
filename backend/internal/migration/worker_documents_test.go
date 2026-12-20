package migration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"faqbot/backend/internal/handlers"
	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

func seedWorkerDocument(t *testing.T, pool *sql.DB, account, agent string) (service.WorkerJob, service.IndexChunk) {
	t.Helper()
	base := 90
	if account == chatID(2) {
		base = 100
	}
	job := service.WorkerJob{
		ID: chatID(base + 2), AccountID: account, AgentID: agent, DocumentID: chatID(base), OperationID: chatID(base + 1),
		EventType: "document.index", RequestID: "request", TraceID: "trace", Version: 2, Revision: 8, Attempt: 1,
	}
	chunk := service.IndexChunk{Content: "Текст источника. Следующее предложение.", Page: 2}
	hash := sha256.Sum256(fmt.Appendf(nil, "%s:%d:0:%s", job.DocumentID, job.Version, chunk.Content))
	chunk.ID = hex.EncodeToString(hash[:])
	quotaExec(t, pool, `INSERT INTO document_originals(storage_key,receipt,media_type,content)
 VALUES($1,gen_random_uuid(),'text/plain',convert_to('Текст источника','UTF8'))`, job.DocumentID)
	quotaExec(t, pool, `INSERT INTO documents(id,account_id,agent_id,name) VALUES($1,$2,$3,'Справка')`, job.DocumentID, account, agent)
	quotaExec(t, pool, `INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key,knowledge_revision)
 VALUES($1,$2,$3,$4,$3::uuid::text,$5)`, account, agent, job.DocumentID, job.Version, job.Revision)
	quotaExec(t, pool, `INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,
 request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		job.ID, job.OperationID, job.EventType, account, agent, job.DocumentID, job.Version, job.RequestID, job.TraceID, job.Revision, job.Attempt)
	quotaExec(t, pool, "UPDATE document_versions SET current_job_id=$1 WHERE document_id=$2", job.ID, job.DocumentID)
	return job, chunk
}

func registerWorkerChunk(t *testing.T, pool *sql.DB, job service.WorkerJob, chunk service.IndexChunk) {
	t.Helper()
	index, ok := service.IndexChunks(job, []service.IndexChunk{chunk})
	if !ok {
		t.Fatal("invalid chunk fixture")
	}
	if err := repository.NewDocumentUploads(pool).RegisterIndexChunks(t.Context(), job, index); err != nil {
		t.Fatal(err)
	}
}

func publishWorkerDocument(t *testing.T, pool *sql.DB, job service.WorkerJob) {
	t.Helper()
	results := service.NewResults(pool, repository.NewDocumentUploads(pool), service.NewAudit(repository.NewAudit()))
	count := int64(1)
	if err := results.Apply(t.Context(), messaging.Message{
		SchemaVersion: 1, EventType: job.EventType + ".completed", Status: "completed", JobID: job.ID, OperationID: job.OperationID,
		AccountID: job.AccountID, AgentID: job.AgentID, DocumentID: job.DocumentID, DocumentVersion: job.Version,
		KnowledgeRevision: job.Revision, Attempt: job.Attempt, RequestID: job.RequestID, TraceID: job.TraceID, ChunksIndexed: &count,
	}); err != nil {
		t.Fatal(err)
	}
	quotaExec(t, pool, `UPDATE agents SET knowledge_revision=$3,active_knowledge_revision=$3,
 published_config_revision=1,status='published' WHERE account_id=$1 AND id=$2`, job.AccountID, job.AgentID, job.Revision)
}

func TestWorkerOriginalAndChunksSQL(t *testing.T) {
	pool := chatDatabase(t)
	in := chatInput()
	job, chunk := seedWorkerDocument(t, pool, in.AccountID, in.AgentID)
	h := handlers.NewWorkerDocuments(repository.NewDocumentUploads(pool))
	params := url.Values{
		"account_id": {job.AccountID}, "agent_id": {job.AgentID}, "document_id": {job.DocumentID}, "operation_id": {job.OperationID},
		"event_type": {job.EventType}, "request_id": {job.RequestID}, "trace_id": {job.TraceID}, "document_version": {strconv.FormatInt(job.Version, 10)},
		"knowledge_revision": {strconv.FormatInt(job.Revision, 10)}, "attempt": {"1"},
	}
	request := func(method, resource string, payload []byte, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/internal/v1/document-jobs/"+job.ID+"/"+resource+"?"+params.Encode(), bytes.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d", method, resource, w.Code, want)
		}
		return w
	}
	for name, other := range map[string]string{
		"account_id": chatID(2), "agent_id": chatID(7), "document_id": chatID(91), "operation_id": chatID(90),
		"attempt": "2", "knowledge_revision": "9", "document_version": "1", "request_id": "other", "trace_id": "other",
	} {
		old := params.Get(name)
		params.Set(name, other)
		request(http.MethodGet, "original", nil, http.StatusNotFound)
		params.Set(name, old)
	}
	w := request(http.MethodGet, "original", nil, http.StatusOK)
	if w.Body.String() != "Текст источника" || w.Header().Get("Content-Type") != "text/plain" ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("incorrect original response")
	}
	body, err := json.Marshal([]service.IndexChunk{chunk})
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "chunks", body, http.StatusNoContent)
	request(http.MethodPut, "chunks", body, http.StatusNoContent)
	chunk.Page = 3
	changed, err := json.Marshal([]service.IndexChunk{chunk})
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "chunks", changed, http.StatusConflict)
	chunk.ID = "fabricated"
	invalid, err := json.Marshal([]service.IndexChunk{chunk})
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "chunks", invalid, http.StatusBadRequest)
	publishWorkerDocument(t, pool, job)
	request(http.MethodGet, "original", nil, http.StatusNotFound)
	request(http.MethodPut, "chunks", body, http.StatusNotFound)
}

func TestUnverifiedChatSourcesReleaseQuotaSQL(t *testing.T) {
	for _, scenario := range []string{"unknown_chunk", "wrong_excerpt", "foreign_document", "stale_revision", "tombstoned_document", "unpublished_agent"} {
		t.Run(scenario, func(t *testing.T) {
			pool := chatDatabase(t)
			seedQuotaPackage(t, pool)
			in := seedSettlement(t, pool, false)
			job, chunk := seedWorkerDocument(t, pool, in.AccountID, in.AgentID)
			registerWorkerChunk(t, pool, job, chunk)
			publishWorkerDocument(t, pool, job)
			source := models.SourceClaim{ChunkID: chunk.ID, Excerpt: "Текст источника", DocumentID: job.DocumentID, DocumentVersion: job.Version}
			switch scenario {
			case "unknown_chunk":
				source.ChunkID = hex.EncodeToString(make([]byte, 32))
			case "wrong_excerpt":
				source.Excerpt = "Такой цитаты нет"
			case "foreign_document":
				foreignJob, foreignChunk := seedWorkerDocument(t, pool, chatID(2), chatID(8))
				registerWorkerChunk(t, pool, foreignJob, foreignChunk)
				publishWorkerDocument(t, pool, foreignJob)
				source.DocumentID, source.ChunkID = foreignJob.DocumentID, foreignChunk.ID
			case "stale_revision":
				quotaExec(t, pool, "UPDATE agents SET knowledge_revision=9,active_knowledge_revision=9 WHERE id=$1", job.AgentID)
			case "tombstoned_document":
				quotaExec(t, pool, "UPDATE documents SET tombstoned_at=now() WHERE id=$1", job.DocumentID)
			case "unpublished_agent":
				quotaExec(t, pool, "UPDATE agents SET status='draft' WHERE id=$1", job.AgentID)
			}
			generation := service.NewGeneration(repository.NewQuota(pool))
			got, err := generation.Execute(t.Context(), in.AccountID, in.ID, time.Minute, func(context.Context) (*models.GeneratedAnswer, error) {
				return &models.GeneratedAnswer{Answer: "Ответ", HasAnswer: true, KnowledgeRevision: job.Revision, Sources: []models.SourceClaim{source}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			assertSettlementFailure(t, got, "failed", models.GenerationFailed)
			state := readSettlement(t, pool, in)
			assertSettlementState(t, state, "failed", "released", 0)
			if state.answer.Valid {
				t.Fatal("unverified answer was saved")
			}
		})
	}
}

func TestVerifiedWidgetSourceVisibilitySQL(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			pool := chatDatabase(t)
			seedQuotaPackage(t, pool)
			in := seedSettlement(t, pool, true)
			job, chunk := seedWorkerDocument(t, pool, in.AccountID, in.AgentID)
			registerWorkerChunk(t, pool, job, chunk)
			publishWorkerDocument(t, pool, job)
			quotaExec(t, pool, "UPDATE agents SET public_sources_enabled=$2 WHERE id=$1", job.AgentID, enabled)
			quotaExec(t, pool, "UPDATE accounts SET company_name='Учебная компания' WHERE id=$1", in.AccountID)
			quotaExec(t, pool, "INSERT INTO widget_allowed_origins(account_id,agent_id,origin) VALUES($1,$2,'https://example.test')", in.AccountID, in.AgentID)
			quotaExec(t, pool, `INSERT INTO widget_sessions(token_hash,account_id,agent_id,conversation_id,visitor_id,origin,config_revision,consent_version,created_at,expires_at)
				SELECT sha256('session'),$1,$2,$3,$4,'https://example.test',published_config_revision,'v1',now(),now()+interval '30 minutes'
				FROM agents WHERE id=$2`, in.AccountID, in.AgentID, in.ConversationID, in.VisitorID)
			generation := service.NewGeneration(repository.NewQuota(pool))
			got, err := generation.Execute(t.Context(), in.AccountID, in.ID, time.Minute, func(context.Context) (*models.GeneratedAnswer, error) {
				return &models.GeneratedAnswer{
					Answer: "Ответ", HasAnswer: true, KnowledgeRevision: job.Revision,
					Sources: []models.SourceClaim{{ChunkID: chunk.ID, Excerpt: "Текст источника", DocumentID: job.DocumentID, DocumentVersion: job.Version}},
				}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			var public models.ChatAnswer
			if err := json.Unmarshal(got.Result, &public); err != nil {
				t.Fatal(err)
			}
			if enabled {
				if len(public.Sources) != 1 || public.Sources[0].DisplayName != "Справка" ||
					bytes.Contains(got.Result, []byte(job.DocumentID)) || bytes.Contains(got.Result, []byte(chunk.ID)) {
					t.Fatalf("unexpected public payload: %s", got.Result)
				}
			} else if len(public.Sources) != 0 {
				t.Fatalf("public sources disabled: %s", got.Result)
			}
			assertSettlementState(t, readSettlement(t, pool, in), "completed", "consumed", 1)
		})
	}
}
