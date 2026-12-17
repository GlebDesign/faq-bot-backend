package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
	"faqbot/backend/internal/storage/memory"
	"faqbot/backend/internal/storage/postgres"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

type documentTestStorage struct {
	memory.Store
	mu        sync.Mutex
	keys      map[string]bool
	deleteErr error
}

func (s *documentTestStorage) Create(ctx context.Context, key string, r io.Reader, n int64, media string) (service.DocumentObject, error) {
	obj, err := s.Store.Create(ctx, key, r, n, media)
	if err == nil {
		s.mu.Lock()
		s.keys[key] = true
		s.mu.Unlock()
	}
	return obj, err
}

func (s *documentTestStorage) Delete(ctx context.Context, obj service.DocumentObject) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	err := s.Store.Delete(ctx, obj)
	if err == nil {
		s.mu.Lock()
		delete(s.keys, obj.Key)
		s.mu.Unlock()
	}
	return err
}

func (s *documentTestStorage) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.keys)
}

func documentFixture(t *testing.T, audit service.AuditWriter) (*agentFixture, *documentTestStorage) {
	t.Helper()
	f := newAgentFixture(t)
	storage := &documentTestStorage{keys: map[string]bool{}}
	if audit == nil {
		audit = f.audit
	}
	docs := service.NewDocuments(f.pool, repository.NewDocumentUploads(f.pool), storage, f.store, audit, agentCursorKey)
	f.server.Close()
	f.server = httptest.NewServer(NewHandler(&Health{}, NewAuthHandler(f.auth, agentOrigin, true), NewAgentHandler(f.auth, f.agents, agentOrigin), NewDocumentHandler(f.auth, docs, agentOrigin)))
	t.Cleanup(f.server.Close)
	return f, storage
}

func documentAgent(t *testing.T, f *agentFixture, c agentClient, key string) string {
	t.Helper()
	res := f.request(t, c, "POST", "/api/v1/agents", agentBody, key, "", nil)
	expectAgentStatus(t, res, 201)
	return decodeAgentResponse[models.Agent](t, res).ID
}

func documentMultipart(t *testing.T, name, media string, data []byte) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, name))
	h.Set("Content-Type", media)
	part, err := w.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String(), w.FormDataContentType()
}

func TestDocumentOriginalPersistsAndReplayKeepsOneObject(t *testing.T) {
	f := newAgentFixture(t)
	storage := postgres.NewOriginals(f.pool)
	docs := service.NewDocuments(f.pool, repository.NewDocumentUploads(f.pool), storage, f.store, f.audit, agentCursorKey)
	f.server.Close()
	f.server = httptest.NewServer(NewHandler(&Health{}, NewAuthHandler(f.auth, agentOrigin, true), NewAgentHandler(f.auth, f.agents, agentOrigin), NewDocumentHandler(f.auth, docs, agentOrigin)))
	t.Cleanup(f.server.Close)

	owner := f.login(t, "document-original-owner@example.org")
	agent := documentAgent(t, f, owner, "agent-original")
	path := "/api/v1/agents/" + agent + "/documents/upload"
	raw := []byte("Доставка в Москву стоит 500 рублей.\n")
	body, contentType := documentMultipart(t, "delivery.txt", "text/plain", raw)
	headers := map[string]string{"Content-Type": contentType}
	first := f.request(t, owner, "POST", path, body, "upload", "", headers)
	expectAgentStatus(t, first, 202)
	doc := decodeAgentResponse[service.Document](t, first)
	replay := f.request(t, owner, "POST", path, body, "upload", "", headers)
	expectAgentStatus(t, replay, 202)
	if decodeAgentResponse[service.Document](t, replay).ID != doc.ID {
		t.Fatal("duplicate HTTP upload created a second document")
	}

	var key, token, media string
	var content []byte
	err := f.pool.QueryRowContext(t.Context(), `SELECT o.storage_key, o.receipt, o.media_type, o.content
 FROM document_versions v JOIN document_originals o USING (storage_key)
 WHERE v.document_id=$1 AND v.version=1`, doc.ID).Scan(&key, &token, &media, &content)
	if err != nil {
		t.Fatal(err)
	}
	if media != "text/plain" || !bytes.Equal(content, raw) {
		t.Fatal("stored original differs from upload")
	}
	if _, err := storage.Create(t.Context(), key, strings.NewReader("wrong"), 5, "text/plain"); err == nil {
		t.Fatal("stored original was overwritten")
	}
	if err := storage.Delete(t.Context(), service.DocumentObject{Key: key, Token: token}); err != nil {
		t.Fatal(err)
	}
	if f.count(t, "document_originals") != 1 || f.count(t, "job_outbox") != 1 {
		t.Fatal("the linked original and outbox job must survive replay and cleanup")
	}
	unlinked, err := storage.Create(t.Context(), key+"/unlinked", bytes.NewReader(raw), int64(len(raw)), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.Delete(t.Context(), service.DocumentObject{Key: unlinked.Key, Token: token}); err != nil {
		t.Fatal(err)
	}
	if f.count(t, "document_originals") != 2 {
		t.Fatal("a different receipt removed the original")
	}
	if err := storage.Delete(t.Context(), unlinked); err != nil {
		t.Fatal(err)
	}
	if f.count(t, "document_originals") != 1 {
		t.Fatal("the unlinked original was not cleaned up")
	}
}

func TestDocumentsHTTPAtomicReplayAndScopeSQL(t *testing.T) {
	f, storage := documentFixture(t, nil)
	owner := f.login(t, "documents-owner@example.org")
	foreign := f.login(t, "documents-foreign@example.org")
	agent := documentAgent(t, f, owner, "agent-one")
	second := documentAgent(t, f, owner, "agent-two")
	other := documentAgent(t, f, foreign, "agent-three")
	path := "/api/v1/agents/" + agent + "/documents"
	body := `{"name":"FAQ","text":"  Привет, мир  \n"}`
	for _, headers := range []map[string]string{{"Origin": "https://evil.example"}, {"X-CSRF-Token": ""}, {"X-CSRF-Token": "wrong"}} {
		expectAgentStatus(t, f.request(t, owner, "POST", path, body, "key", "", headers), 403)
	}
	for _, bad := range []string{`{"name":"FAQ","text":null}`, `{"Name":"FAQ","text":"x"}`, `{"name":"FAQ","name":"x","text":"x"}`, `{"name":"FAQ","text":"x","account_id":"x"}`, `{"name":"FAQ","text":""}`} {
		expectAgentStatus(t, f.request(t, owner, "POST", path, bad, "bad", "", nil), 400)
	}
	type result struct {
		response agentResponse
		err      error
	}
	results := make(chan result, 2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			r, e := f.doRequest(ctx, owner, "POST", path, body, "same", "", nil)
			results <- result{r, e}
		}()
	}
	close(start)
	var doc service.Document
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		expectAgentStatus(t, r.response, 202)
		d := decodeAgentResponse[service.Document](t, r.response)
		if doc.ID != "" && d.ID != doc.ID {
			t.Fatal("duplicate document")
		}
		doc = d
	}
	if doc.Status != "pending" || doc.KnowledgeRevision != 1 || storage.count() != 1 {
		t.Fatal("invalid acceptance", doc, storage.count())
	}
	for _, table := range []string{"documents", "document_versions", "jobs", "job_outbox", "document_operations"} {
		if n := f.count(t, table); n != 1 {
			t.Fatalf("%s count=%d", table, n)
		}
	}
	expectAgentStatus(t, f.request(t, owner, "POST", path, `{"name":"FAQ","text":"Привет, мир"}`, "same", "", nil), 409)
	expectAgentStatus(t, f.request(t, foreign, "POST", path, body, "same", "", nil), 404)
	expectAgentStatus(t, f.request(t, owner, "GET", "/api/v1/agents/"+other+"/documents", "", "", "", nil), 404)
	expectAgentStatus(t, f.request(t, owner, "GET", "/api/v1/agents/"+second+"/documents", "", "", "", nil), 200)
	expectAgentStatus(t, f.request(t, foreign, "GET", "/api/v1/documents/"+doc.ID, "", "", "", nil), 404)
	read := f.request(t, owner, "GET", "/api/v1/documents/"+doc.ID, "", "", "", nil)
	expectAgentStatus(t, read, 200)
	if decodeAgentResponse[service.Document](t, read).Status != "pending" {
		t.Fatal("pending missing")
	}
	secondDoc := f.request(t, owner, "POST", path, `{"name":"Second","text":"other"}`, "second", "", nil)
	expectAgentStatus(t, secondDoc, 202)
	page := f.request(t, owner, "GET", path+"?limit=1", "", "", "", nil)
	expectAgentStatus(t, page, 200)
	var list struct {
		Next *string `json:"next_cursor"`
	}
	if err := json.Unmarshal(page.body, &list); err != nil || list.Next == nil {
		t.Fatal("missing cursor", err)
	}
	expectAgentStatus(t, f.request(t, owner, "GET", "/api/v1/agents/"+second+"/documents?cursor="+*list.Next, "", "", "", nil), 400)
	expectAgentStatus(t, f.request(t, owner, "GET", path+"?limit=1", "", "", "", nil), 200)
	var job string
	var message []byte
	if err := f.pool.QueryRow("SELECT job_id,message FROM job_outbox_messages WHERE message->>'document_id'=$1", doc.ID).Scan(&job, &message); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(message, []byte("Привет")) || bytes.Contains(message, []byte("storage")) || bytes.Contains(read.body, []byte("knowledge/")) {
		t.Fatal("private data exposed")
	}
	schema, err := jsonschema.Compile("../../../contracts/amqp/schema-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var envelope any
	decoder := json.NewDecoder(bytes.NewReader(message))
	decoder.UseNumber()
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(envelope); err != nil {
		t.Fatal(err)
	}
	var msg messaging.Message
	if err := json.Unmarshal(message, &msg); err != nil {
		t.Fatal(err)
	}
	msg.EventType = "document.index.completed"
	msg.Status = "completed"
	if _, err := f.pool.Exec("UPDATE document_versions SET status='processing' WHERE document_id=$1", doc.ID); err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("rollback")
	err = db.WithTx(t.Context(), f.pool, func(ctx context.Context, tx *sql.Tx) error {
		ok, err := repository.RecordResult(ctx, tx, msg)
		if err != nil || !ok {
			t.Fatalf("current result: %v %v", ok, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	expectAgentStatus(t, f.request(t, owner, "GET", "/api/v1/jobs/"+job, "", "", "", nil), 200)
	expectAgentStatus(t, f.request(t, foreign, "GET", "/api/v1/jobs/"+job, "", "", "", nil), 404)
	var visible int
	if err := f.pool.QueryRow("SELECT count(*) FROM visible_document_versions").Scan(&visible); err != nil || visible != 0 {
		t.Fatal(visible, err)
	}
	if _, err := f.pool.Exec("UPDATE document_versions SET status='failed',error_code='parse_failed' WHERE document_id=$1", doc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec("UPDATE jobs SET status='failed' WHERE id=$1", job); err != nil {
		t.Fatal(err)
	}
	retryPath := "/api/v1/documents/" + doc.ID + "/reindex"
	retry := f.request(t, owner, "POST", retryPath, "", "retry", "", nil)
	expectAgentStatus(t, retry, 202)
	next := decodeAgentResponse[service.DocumentJob](t, retry)
	if next.ID == job {
		t.Fatal("reused job")
	}
	replay := f.request(t, owner, "POST", retryPath, "", "retry", "", nil)
	expectAgentStatus(t, replay, 202)
	if !bytes.Equal(retry.body, replay.body) {
		t.Fatal("retry replay changed")
	}
	expectAgentStatus(t, f.request(t, owner, "POST", retryPath, "", "retry-other", "", nil), 409)
	err = db.WithTx(t.Context(), f.pool, func(ctx context.Context, tx *sql.Tx) error {
		_, err := repository.RecordResult(ctx, tx, msg)
		return err
	})
	if !errors.Is(err, repository.ErrStale) {
		t.Fatal("old result accepted", err)
	}
	var nextMessage []byte
	if err := f.pool.QueryRow("SELECT message FROM job_outbox_messages WHERE job_id=$1", next.ID).Scan(&nextMessage); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(nextMessage, &msg); err != nil {
		t.Fatal(err)
	}
	msg.EventType = "document.index.completed"
	msg.Status = "completed"
	if _, err := f.pool.Exec("UPDATE document_versions SET status='processing' WHERE document_id=$1", doc.ID); err != nil {
		t.Fatal(err)
	}
	err = db.WithTx(t.Context(), f.pool, func(ctx context.Context, tx *sql.Tx) error {
		ok, err := repository.RecordResult(ctx, tx, msg)
		if err != nil || !ok {
			t.Fatalf("retry result: %v %v", ok, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.count(t, "jobs") != 3 || f.count(t, "job_outbox") != 3 {
		t.Fatal("duplicate retry")
	}
	if _, err := f.pool.Exec("DELETE FROM account_members WHERE user_id=$1 AND account_id=$2", owner.identity.UserID, owner.identity.AccountID); err != nil {
		t.Fatal(err)
	}
	expectAgentStatus(t, f.request(t, owner, "POST", path, body, "same", "", nil), 401)
}

func TestDocumentUploadsHTTPTypesSQL(t *testing.T) {
	f, _ := documentFixture(t, nil)
	owner := f.login(t, "upload-owner@example.org")
	agent := documentAgent(t, f, owner, "agent")
	path := "/api/v1/agents/" + agent + "/documents/upload"
	var zipData bytes.Buffer
	z := zip.NewWriter(&zipData)
	for name, content := range map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"word/document.xml":   `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"/>`,
	} {
		p, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(p, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		name, media string
		data        []byte
		status      int
	}{
		{"a.pdf", "application/pdf", []byte("%PDF-1.7\n%%EOF"), 202},
		{"a.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", zipData.Bytes(), 202},
		{"a.txt", "text/plain", []byte("Привет"), 202},
		{"a.md", "text/plain", []byte("# Заголовок"), 202},
		{"bad.pdf", "application/pdf", []byte("broken"), 415},
		{"bad.txt", "application/pdf", []byte("hello"), 415},
		{"empty.txt", "text/plain", nil, 400},
		{"large.txt", "text/plain", []byte(strings.Repeat("x", int(service.DocumentUploadLimit)+1)), 413},
	} {
		body, ct := documentMultipart(t, tc.name, tc.media, tc.data)
		res := f.request(t, owner, "POST", path, body, fmt.Sprint("upload", i), "", map[string]string{"Content-Type": ct})
		expectAgentStatus(t, res, tc.status)
	}
}

type documentAuditFailure struct{ err error }

func (a documentAuditFailure) WriteInTx(context.Context, *sql.Tx, models.AuditActor, models.AuditEvent) error {
	return a.err
}

func TestDocumentSQLFailuresCompensate(t *testing.T) {
	f, storage := documentFixture(t, nil)
	owner := f.login(t, "rollback-owner@example.org")
	agent := documentAgent(t, f, owner, "agent")
	path := "/api/v1/agents/" + agent + "/documents"
	for _, table := range []string{"document_operations", "documents", "document_versions", "jobs", "job_outbox", "audit_events"} {
		t.Run(table, func(t *testing.T) {
			if _, err := f.pool.Exec("CREATE FUNCTION fail_document_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test failure'; END $$"); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec("CREATE TRIGGER fail_document_write BEFORE INSERT ON " + table + " FOR EACH ROW EXECUTE FUNCTION fail_document_write()"); err != nil {
				t.Fatal(err)
			}
			res := f.request(t, owner, "POST", path, `{"name":"FAQ","text":"secret"}`, table, "", nil)
			expectAgentStatus(t, res, 500)
			if _, err := f.pool.Exec("DROP TRIGGER fail_document_write ON " + table + "; DROP FUNCTION fail_document_write()"); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"documents", "document_versions", "jobs", "job_outbox", "document_operations"} {
				if n := f.count(t, name); n != 0 {
					t.Fatalf("%s partial rows %d", name, n)
				}
			}
			var revision, audits int
			if err := f.pool.QueryRow("SELECT knowledge_revision FROM agents WHERE id=$1", agent).Scan(&revision); err != nil || revision != 0 {
				t.Fatal("revision rollback", revision, err)
			}
			if err := f.pool.QueryRow("SELECT count(*) FROM audit_events WHERE action='document.uploaded'").Scan(&audits); err != nil || audits != 0 {
				t.Fatal("audit rollback", audits, err)
			}
			if storage.count() != 0 {
				t.Fatal("object not compensated")
			}
		})
	}
	if _, err := f.pool.Exec("CREATE FUNCTION fail_document_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test commit failure' USING ERRCODE='23514'; END $$; CREATE CONSTRAINT TRIGGER fail_document_commit AFTER INSERT ON document_operations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_document_commit()"); err != nil {
		t.Fatal(err)
	}
	expectAgentStatus(t, f.request(t, owner, "POST", path, `{"name":"FAQ","text":"secret"}`, "commit-failure", "", nil), 500)
	if storage.count() != 0 || f.count(t, "documents") != 0 {
		t.Fatal("commit rollback not compensated")
	}
	if _, err := f.pool.Exec("DROP TRIGGER fail_document_commit ON document_operations; DROP FUNCTION fail_document_commit()"); err != nil {
		t.Fatal(err)
	}
	storage.deleteErr = errors.New("delete failed")
	if _, err := f.pool.Exec("CREATE FUNCTION fail_document_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test failure'; END $$; CREATE TRIGGER fail_document_write BEFORE INSERT ON jobs FOR EACH ROW EXECUTE FUNCTION fail_document_write()"); err != nil {
		t.Fatal(err)
	}
	expectAgentStatus(t, f.request(t, owner, "POST", path, `{"name":"FAQ","text":"secret"}`, "cleanup", "", nil), 500)
	if storage.count() != 1 || f.count(t, "documents") != 0 {
		t.Fatal("cleanup failure lost")
	}
}
