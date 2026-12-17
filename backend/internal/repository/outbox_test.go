package repository

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/service"
)

func TestOutboxClaimsPostgreSQL(t *testing.T) {
	auth := testAuth(t)
	pool := auth.pool
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(db.WrapError("outbox test setup", err))
		}
	}
	accounts := []string{uuid(), uuid()}
	agents := []string{uuid(), uuid(), uuid()}
	exec("INSERT INTO accounts(id) VALUES($1),($2)", accounts[0], accounts[1])
	exec("INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'x','x'),($3,$2,'y','y'),($4,$5,'z','z')", agents[0], accounts[0], agents[1], agents[2], accounts[1])
	repo := NewDocumentUploads(pool)
	for i, agent := range agents {
		account := accounts[0]
		if i == 2 {
			account = accounts[1]
		}
		err := db.WithTx(ctx, pool, func(ctx context.Context, tx *sql.Tx) error {
			revision, err := repo.LockAgent(ctx, tx, account, agent)
			if err != nil {
				return err
			}
			id := uuid()
			if err := repo.InsertDocument(ctx, tx, service.DocumentUploadRecord{AccountID: account, AgentID: agent, DocumentID: id, Version: 1, StorageKey: "test/" + uuid()}, "test", revision+1); err != nil {
				return err
			}
			return repo.InsertDocumentJob(ctx, tx, service.Document{ID: id, AgentID: agent, Version: 1, KnowledgeRevision: revision + 1}, uuid(), uuid(), "test", "document.index", 1)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	claims := make(chan *OutboxClaim, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := ClaimOutbox(ctx, pool, time.Minute)
			claims <- c
			errs <- err
		}()
	}
	wg.Wait()
	close(claims)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var first, second *OutboxClaim
	for c := range claims {
		if c == nil {
			t.Fatal("missing claim")
		}
		if first == nil {
			first = c
		} else {
			second = c
		}
	}
	if first.Message.JobID == second.Message.JobID {
		t.Fatal("overlapping claims")
	}
	exec("UPDATE job_outbox SET lease_until=clock_timestamp()-interval '1 second' WHERE job_id=$1", first.Message.JobID)
	next, err := ClaimOutbox(ctx, pool, time.Minute)
	if err != nil || next == nil || next.Message.JobID != first.Message.JobID || next.Generation <= first.Generation {
		t.Fatal("reclaim failed", err)
	}
	if err := MarkOutbox(ctx, pool, first); !errors.Is(err, ErrClaimLost) {
		t.Fatal("stale mark", err)
	}
	if err := DelayOutbox(ctx, pool, first, time.Minute); !errors.Is(err, ErrClaimLost) {
		t.Fatal("stale delay", err)
	}
	exec("UPDATE jobs SET status='completed' WHERE id=$1", next.Message.JobID)
	if err := MarkOutbox(ctx, pool, next); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := pool.QueryRow("SELECT status FROM jobs WHERE id=$1", next.Message.JobID).Scan(&status); err != nil || status != "completed" {
		t.Fatal("terminal status changed", err)
	}
	if err := DelayOutbox(ctx, pool, second, time.Minute); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE job_outbox SET lease_until=clock_timestamp()-interval '1 second' WHERE job_id=$1", second.Message.JobID)
	retry, err := ClaimOutbox(ctx, pool, time.Minute)
	if err != nil || retry == nil || !reflect.DeepEqual(retry.Message, second.Message) {
		t.Fatal("retry identity changed", err)
	}
	exec(`CREATE FUNCTION fail_mark() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test'; END; $$`)
	exec("CREATE TRIGGER fail_mark BEFORE UPDATE OF published_at ON job_outbox FOR EACH ROW EXECUTE FUNCTION fail_mark()")
	if err := MarkOutbox(ctx, pool, retry); err == nil {
		t.Fatal("expected mark failure")
	}
	exec("DROP TRIGGER fail_mark ON job_outbox")
	exec("UPDATE job_outbox SET lease_until=clock_timestamp()-interval '1 second' WHERE job_id=$1", retry.Message.JobID)
	again, err := ClaimOutbox(ctx, pool, time.Minute)
	if err != nil || again == nil || !reflect.DeepEqual(again.Message, retry.Message) {
		t.Fatal("confirm-before-mark retry changed identity", err)
	}
	if err := MarkOutbox(ctx, pool, again); err != nil {
		t.Fatal(err)
	}
}
