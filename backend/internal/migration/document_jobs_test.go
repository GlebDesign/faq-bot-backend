package migration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/santhosh-tekuri/jsonschema/v5"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/repository"
)

func TestDocumentJobs(t *testing.T) {
	dsn, pool := database(t)
	if err := Apply(t.Context(), dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	if err := Apply(t.Context(), dsn, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(q, args...); err != nil {
			t.Fatal(db.WrapError("seed document test", err))
		}
	}
	exec("INSERT INTO accounts(id) VALUES($1),($2)", chatID(1), chatID(2))
	exec("INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'a','a'),($3,$2,'b','b'),($4,$5,'c','c')", chatID(3), chatID(1), chatID(4), chatID(5), chatID(2))
	exec("INSERT INTO documents(id,account_id,agent_id) VALUES($1,$2,$3)", chatID(6), chatID(1), chatID(3))
	exec("INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key,knowledge_revision,status) VALUES($1,$2,$3,1,'key',1,'ready')", chatID(1), chatID(3), chatID(6))
	exec("UPDATE documents SET current_version=1")
	q := "INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,'document.index',$3,$4,$5,1,'r','t',1,1)"
	for _, scope := range [][2]string{{chatID(2), chatID(3)}, {chatID(1), chatID(4)}} {
		if _, err := pool.Exec(q, chatID(7), chatID(8), scope[0], scope[1], chatID(6)); err == nil {
			t.Fatal("foreign scope accepted")
		}
	}
	exec(q, chatID(7), chatID(8), chatID(1), chatID(3), chatID(6))
	exec("UPDATE document_versions SET current_job_id=$1 WHERE version=1", chatID(7))
	exec("INSERT INTO job_outbox(job_id,attempt) VALUES($1,1)", chatID(7))
	var payload []byte
	if err := pool.QueryRow("SELECT message FROM job_outbox_messages WHERE job_id=$1", chatID(7)).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	schema, err := jsonschema.Compile("../../../contracts/amqp/schema-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var message any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&message); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(message); err != nil {
		t.Fatal(err)
	}
	var visible int
	if err := pool.QueryRow("SELECT count(*) FROM visible_document_versions").Scan(&visible); err != nil || visible != 1 {
		t.Fatal("ready version missing", visible, err)
	}
	exec("INSERT INTO document_versions(account_id,agent_id,document_id,version,storage_key,status) VALUES($1,$2,$3,2,'candidate','failed')", chatID(1), chatID(3), chatID(6))
	if err := pool.QueryRow("SELECT count(*) FROM visible_document_versions WHERE version=2").Scan(&visible); err != nil || visible != 0 {
		t.Fatal("candidate visible", err)
	}
	if _, err := pool.Exec("UPDATE jobs SET agent_id=$1 WHERE id=$2", chatID(4), chatID(7)); err == nil {
		t.Fatal("job identity changed")
	}
	if _, err := pool.Exec("INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,'document.reindex',$3,$4,$5,1,'r','t',1,2)", chatID(9), chatID(8), chatID(1), chatID(3), chatID(6)); err == nil {
		t.Fatal("operation scope changed")
	}
	exec("INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,'document.index',$3,$4,$5,1,'r','t',1,2)", chatID(9), chatID(8), chatID(1), chatID(3), chatID(6))

	exec("DELETE FROM document_versions WHERE version=2")
	exec("UPDATE document_versions SET status='processing' WHERE version=1")
	msg := messaging.Message{SchemaVersion: 1, EventType: "document.index.completed", Status: "completed", JobID: chatID(7), OperationID: chatID(8), AccountID: chatID(1), AgentID: chatID(3), DocumentID: chatID(6), DocumentVersion: 1, KnowledgeRevision: 1, Attempt: 1, RequestID: "r", TraceID: "t"}
	record := func() (bool, error) {
		var inserted bool
		err := db.WithTx(context.Background(), pool, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			inserted, err = repository.RecordResult(ctx, tx, msg)
			return err
		})
		return inserted, err
	}
	original := msg
	msg.AgentID = chatID(4)
	if _, err := record(); !errors.Is(err, repository.ErrScope) {
		t.Fatal("foreign agent", err)
	}
	msg = original
	msg.DocumentVersion = 2
	if _, err := record(); !errors.Is(err, repository.ErrScope) {
		t.Fatal("foreign version", err)
	}
	msg = original
	msg.Attempt = 2
	if _, err := record(); !errors.Is(err, repository.ErrScope) {
		t.Fatal("foreign attempt", err)
	}
	msg = original
	err = db.WithTx(t.Context(), pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := repository.RecordResult(ctx, tx, msg); err != nil {
			return err
		}
		return errors.New("rollback")
	})
	if err == nil {
		t.Fatal("rollback expected")
	}
	exec("UPDATE document_versions SET current_job_id=NULL WHERE version=1")
	if _, err := record(); !errors.Is(err, repository.ErrStale) {
		t.Fatal("stale job", err)
	}
	exec("UPDATE document_versions SET current_job_id=$1 WHERE version=1", chatID(7))
	type outcome struct {
		inserted bool
		err      error
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			ok, err := record()
			results <- outcome{ok, err}
		}()
	}
	close(start)
	inserted := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.inserted {
			inserted++
		}
	}
	if inserted != 1 {
		t.Fatal("expected one receipt", inserted)
	}
	exec("UPDATE jobs SET status='completed' WHERE id=$1", chatID(7))
	if ok, err := record(); ok || err != nil {
		t.Fatal(err)
	}
	n := int64(2)
	msg.ChunksIndexed = &n
	if _, err := record(); !errors.Is(err, repository.ErrConflict) {
		t.Fatal(err)
	}
	exec("UPDATE documents SET tombstoned_at=now()")
	exec("UPDATE document_versions SET status='deleting' WHERE version=1")
	exec("INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,document_id,document_version,request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,'document.delete',$3,$4,$5,1,'r','t',1,1)", chatID(10), chatID(11), chatID(1), chatID(3), chatID(6))
	exec("UPDATE document_versions SET current_job_id=$1 WHERE version=1", chatID(10))
	msg = original
	msg.EventType, msg.JobID, msg.OperationID = "document.delete.failed", chatID(10), chatID(11)
	msg.Status = "failed"
	msg.ErrorCode = json.RawMessage(`"delete_failed"`)
	if ok, err := record(); !ok || err != nil {
		t.Fatal("delete result", err)
	}
	exec("UPDATE document_versions SET current_job_id=$1 WHERE version=1", chatID(9))
	msg = original
	msg.JobID, msg.Attempt = chatID(9), 2
	if _, err := record(); !errors.Is(err, repository.ErrStale) {
		t.Fatal("tombstoned index", err)
	}
	exec("UPDATE document_versions SET current_job_id=$1, status='failed', error_code='delete_failed' WHERE version=1", chatID(10))
	exec("INSERT INTO coverage_runs(id,account_id,agent_id,knowledge_revision) VALUES($1,$2,$3,1)", chatID(12), chatID(1), chatID(3))
	exec("INSERT INTO jobs(id,operation_id,schema_version,event_type,account_id,agent_id,coverage_run_id,request_id,trace_id,knowledge_revision,attempt) VALUES($1,$2,1,'coverage.run',$3,$4,$5,'r','t',1,1)", chatID(13), chatID(14), chatID(1), chatID(3), chatID(12))
	exec("UPDATE coverage_runs SET current_job_id=$1, status='running'", chatID(13))
	msg = messaging.Message{SchemaVersion: 1, EventType: "coverage.run.completed", Status: "completed", JobID: chatID(13), OperationID: chatID(14), AccountID: chatID(1), AgentID: chatID(3), CoverageRunID: chatID(12), KnowledgeRevision: 1, Attempt: 1, RequestID: "r", TraceID: "t", Results: []messaging.CoverageResult{{Question: "q", Answer: "a", HasAnswer: true}}}
	msg.CoverageRunID = chatID(6)
	if _, err := record(); !errors.Is(err, repository.ErrScope) {
		t.Fatal("foreign coverage", err)
	}
	msg.CoverageRunID = chatID(12)
	if ok, err := record(); !ok || err != nil {
		t.Fatal("coverage result", err)
	}
	exec("INSERT INTO job_outbox(job_id,attempt) VALUES($1,1)", chatID(13))
	if err := pool.QueryRow("SELECT message FROM job_outbox_messages WHERE job_id=$1", chatID(13)).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	message = nil
	decoder = json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&message); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(message); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow("SELECT count(*) FROM visible_document_versions").Scan(&count); err != nil || count != 0 {
		t.Fatal("visibility", err)
	}
}

func TestDocumentJobsUpgradeDownUp(t *testing.T) {
	dsn, pool := database(t)
	dir := t.TempDir()
	paths, err := filepath.Glob("../../migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		name := filepath.Base(path)
		if name[:6] < "000015" {
			copyMigrations(t, dir, name)
		}
	}
	if err := Apply(t.Context(), dsn, dir); err != nil {
		t.Fatal(err)
	}
	schemaVersion(t, pool, 14)
	owner, err := repository.NewAuth(pool).Bootstrap(t.Context(), "document-upgrade")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec("INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'upgrade-doc','Agent')", chatID(50), owner.AccountID); err != nil {
		t.Fatal(db.WrapError("seed agent", err))
	}
	actor, event := auditEvent()
	actor.ID, event.AccountID = owner.UserID, owner.AccountID
	if err := writeAudit(pool, actor, event); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		t.Helper()
		var value string
		err := pool.QueryRow(`SELECT jsonb_build_object(
			'agents', (SELECT jsonb_agg(to_jsonb(a) ORDER BY id) FROM agents a),
			'users', (SELECT jsonb_agg(to_jsonb(u) ORDER BY id) FROM users u),
			'accounts', (SELECT jsonb_agg(to_jsonb(a) ORDER BY id) FROM accounts a),
			'quota', (SELECT jsonb_agg(to_jsonb(q) ORDER BY id) FROM quota_allocations q),
			'audit', (SELECT jsonb_agg(to_jsonb(a) ORDER BY id) FROM audit_events a)
		)::text`).Scan(&value)
		if err != nil {
			t.Fatal(db.WrapError("read upgrade snapshot", err))
		}
		return value
	}
	before := snapshot()
	copyMigrations(t, dir, "000015_document_jobs.up.sql", "000015_document_jobs.down.sql")
	if err := Apply(t.Context(), dsn, dir); err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := postgres.WithConnection(t.Context(), conn, &postgres.Config{})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrate.NewWithDatabaseInstance((&url.URL{Scheme: "file", Path: dir}).String(), "postgres", driver)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		a, b := runner.Close()
		if err := errors.Join(a, b); err != nil {
			t.Error(err)
		}
	}()
	if err := runner.Steps(-1); err != nil {
		t.Fatal(err)
	}
	schemaVersion(t, pool, 14)
	if err := runner.Up(); err != nil {
		t.Fatal(err)
	}
	schemaVersion(t, pool, 15)
	if snapshot() != before {
		t.Fatal("upgrade/down/up changed existing data")
	}
	got, err := repository.NewAuth(pool).Bootstrap(t.Context(), "document-upgrade")
	if err != nil || got != owner {
		t.Fatal("identity changed", err)
	}
}
