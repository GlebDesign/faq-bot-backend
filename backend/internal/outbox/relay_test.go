package outbox

import (
	"context"
	"database/sql"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"faqbot/backend/internal/amqppub"
	"faqbot/backend/internal/db"
	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"

	amqp "github.com/rabbitmq/amqp091-go"
)

type testPublisher struct {
	err  error
	sent chan messaging.Message
}

func (p testPublisher) Publish(ctx context.Context, msg messaging.Message) error {
	select {
	case p.sent <- msg:
	case <-ctx.Done():
		return ctx.Err()
	}
	return p.err
}

type blockingPublisher struct {
	started chan struct{}
}

func (p blockingPublisher) Publish(ctx context.Context, msg messaging.Message) error {
	close(p.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestRelayPostgreSQL(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is required")
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := admin.Close(); err != nil {
			t.Error(err)
		}
	}()
	var schema string
	if err := admin.QueryRow("SELECT 'relay_' || replace(gen_random_uuid()::text,'-','')").Scan(&schema); err != nil {
		t.Fatal(db.WrapError("create schema name", err))
	}
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(db.WrapError("create test schema", err))
	}
	defer func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(db.WrapError("drop test schema", err))
		}
	}()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	pool, err := db.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	}()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(q, args...); err != nil {
			t.Fatal(db.WrapError("relay test SQL", err))
		}
	}
	files, err := filepath.Glob("../../migrations/*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(b))
	}
	var account, agent, document, job, operation string
	if err := pool.QueryRow("SELECT gen_random_uuid()::text,gen_random_uuid()::text,gen_random_uuid()::text,gen_random_uuid()::text,gen_random_uuid()::text").Scan(&account, &agent, &document, &job, &operation); err != nil {
		t.Fatal(db.WrapError("create test IDs", err))
	}
	exec("INSERT INTO accounts(id) VALUES($1)", account)
	exec("INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'test','test')", agent, account)
	repo := repository.NewDocumentUploads(pool)
	if err := db.WithTx(ctx, pool, func(ctx context.Context, tx *sql.Tx) error {
		rev, err := repo.LockAgent(ctx, tx, account, agent)
		if err != nil {
			return err
		}
		if err := repo.InsertDocument(ctx, tx, service.DocumentUploadRecord{AccountID: account, AgentID: agent, DocumentID: document, Version: 1, StorageKey: "test/key"}, "test", rev+1); err != nil {
			return err
		}
		return repo.InsertDocumentJob(ctx, tx, service.Document{ID: document, AgentID: agent, Version: 1, KnowledgeRevision: rev + 1}, job, operation, "request", "document.index", 1)
	}); err != nil {
		t.Fatal(err)
	}
	var original messaging.Message
	for _, failure := range []error{amqppub.ErrUnavailable, amqppub.ErrNack, amqppub.ErrReturned, amqppub.ErrUnknown, context.DeadlineExceeded, amqppub.ErrClosed, nil} {
		pub := testPublisher{err: failure, sent: make(chan messaging.Message, 1)}
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); New(pool, pub, slog.New(slog.NewTextHandler(os.Stderr, nil))).Run(runCtx) }()
		select {
		case msg := <-pub.sent:
			if original.JobID == "" {
				original = msg
			}
			if msg.JobID != original.JobID || msg.OperationID != original.OperationID || msg.Attempt != original.Attempt {
				t.Error("identity changed")
			}
		case <-time.After(5 * time.Second):
			cancel()
			<-done
			t.Fatal("publish timed out")
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			var published, delayed bool
			err := pool.QueryRow("SELECT published_at IS NOT NULL, coalesce(lease_until > clock_timestamp() + interval '10 seconds',false) FROM job_outbox WHERE job_id=$1", job).Scan(&published, &delayed)
			if err != nil {
				cancel()
				<-done
				t.Fatal(db.WrapError("read outbox", err))
			}
			if failure == nil && published || failure != nil && delayed {
				break
			}
			if time.Now().After(deadline) {
				cancel()
				<-done
				t.Fatal("outbox update timed out")
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("relay did not stop")
		}
		if failure != nil {
			exec("UPDATE job_outbox SET lease_until=clock_timestamp()-interval '1 second' WHERE job_id=$1", job)
		}
	}
	var status string
	if err := pool.QueryRow("SELECT status FROM jobs WHERE id=$1", job).Scan(&status); err != nil || status != "queued" {
		t.Fatal("job not queued", err)
	}
	if amqpURL := os.Getenv("TEST_AMQP_URL"); amqpURL != "" {
		t.Run("rabbitmq", func(t *testing.T) {
			conn, err := amqp.Dial(amqpURL)
			if err != nil {
				t.Fatal("connect test broker")
			}
			defer func() {
				if err := conn.Close(); err != nil {
					t.Error("close test connection")
				}
			}()
			ch, err := conn.Channel()
			if err != nil {
				t.Fatal("open test channel")
			}
			defer func() {
				if err := ch.Close(); err != nil {
					t.Error("close test channel")
				}
			}()
			if err := ch.ExchangeDeclare("faq.jobs", "direct", false, false, false, false, nil); err != nil {
				t.Fatal("declare test exchange")
			}
			exec("UPDATE job_outbox SET published_at=NULL,lease_until=NULL WHERE job_id=$1", job)
			pub, err := amqppub.New(amqppub.Options{URL: amqpURL, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer pub.Close()
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); New(pool, pub, slog.New(slog.NewTextHandler(os.Stderr, nil))).Run(runCtx) }()
			defer func() { cancel(); <-done }()
			waitFor := func(query string) {
				t.Helper()
				until := time.Now().Add(10 * time.Second)
				for time.Now().Before(until) {
					var ok bool
					if err := pool.QueryRow(query, job).Scan(&ok); err != nil {
						t.Fatal(db.WrapError("check relay state", err))
					}
					if ok {
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
				t.Fatal("relay state timed out")
			}
			waitFor("SELECT coalesce(lease_until > clock_timestamp()+interval '10 seconds',false) FROM job_outbox WHERE job_id=$1")
			queue, err := ch.QueueDeclare("", false, false, true, false, nil)
			if err != nil {
				t.Fatal("declare test queue")
			}
			if err := ch.QueueBind(queue.Name, "document.index", "faq.jobs", false, nil); err != nil {
				t.Fatal("bind test queue")
			}
			exec("UPDATE job_outbox SET lease_until=clock_timestamp()-interval '1 second' WHERE job_id=$1", job)
			waitFor("SELECT published_at IS NOT NULL FROM job_outbox WHERE job_id=$1")
			delivery, ok, err := ch.Get(queue.Name, true)
			if err != nil || !ok || delivery.MessageId != job || delivery.CorrelationId != operation {
				t.Fatal("missing or mismatched delivery")
			}
		})
	}

	exec("UPDATE job_outbox SET published_at=NULL,lease_until=NULL WHERE job_id=$1", job)
	pub := blockingPublisher{started: make(chan struct{})}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); New(pool, pub, slog.New(slog.NewTextHandler(os.Stderr, nil))).Run(runCtx) }()
	select {
	case <-pub.started:
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("publish did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop publish")
	}
	var pending bool
	if err := pool.QueryRow("SELECT published_at IS NULL FROM job_outbox WHERE job_id=$1", job).Scan(&pending); err != nil || !pending {
		t.Fatal("canceled publication marked sent", db.WrapError("check outbox", err))
	}

}
