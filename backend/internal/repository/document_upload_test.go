package repository

import (
	"errors"
	"testing"

	"context"
	"database/sql"
	"faqbot/backend/internal/db"
	"faqbot/backend/internal/service"
)

func TestDocumentUploadOwnershipWithPostgreSQL(t *testing.T) {
	auth := testAuth(t)
	pool := auth.pool
	ctx := t.Context()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(db.WrapError("seed upload", err))
		}
	}
	a, b := uuid(), uuid()
	x, y, z := uuid(), uuid(), uuid()
	exec("INSERT INTO accounts(id) VALUES($1),($2)", a, b)
	exec("INSERT INTO agents(id,account_id,public_id,name) VALUES($1,$2,'x','x'),($3,$2,'y','y'),($4,$5,'z','z')", x, a, y, z, b)
	repo := NewDocumentUploads(pool)
	save := func(account, agent string) error {
		return db.WithTx(ctx, pool, func(ctx context.Context, tx *sql.Tx) error {
			revision, err := repo.LockAgent(ctx, tx, account, agent)
			if err != nil {
				return err
			}
			return repo.InsertDocument(ctx, tx, service.DocumentUploadRecord{AccountID: account, AgentID: agent, DocumentID: uuid(), Version: 1, StorageKey: "test/" + uuid()}, "test", revision+1)
		})
	}
	for _, pair := range [][2]string{{a, x}, {a, y}, {b, z}} {
		if err := save(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	for _, pair := range [][2]string{{a, z}, {b, x}, {b, y}} {
		if err := save(pair[0], pair[1]); !errors.Is(err, service.ErrAgentNotFound) {
			t.Fatal(err)
		}
	}
	var count int
	if err := pool.QueryRow("SELECT count(*) FROM visible_document_versions").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}
