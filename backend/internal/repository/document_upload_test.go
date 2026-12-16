package repository

import (
	"errors"
	"testing"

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
	for _, pair := range [][2]string{{a, x}, {a, y}, {b, z}} {
		rec := service.DocumentUploadRecord{AccountID: pair[0], AgentID: pair[1], DocumentID: uuid(), Version: 1, StorageKey: "test/" + uuid()}
		if err := repo.SaveUpload(ctx, rec); err != nil {
			t.Fatal(err)
		}
		var status string
		if err := pool.QueryRowContext(ctx, "SELECT status FROM document_versions WHERE account_id=$1 AND agent_id=$2 AND document_id=$3", rec.AccountID, rec.AgentID, rec.DocumentID).Scan(&status); err != nil || status != "pending" {
			t.Fatal("pending version", status, err)
		}
	}
	for _, pair := range [][2]string{{a, z}, {b, x}, {b, y}} {
		err := repo.SaveUpload(ctx, service.DocumentUploadRecord{AccountID: pair[0], AgentID: pair[1], DocumentID: uuid(), Version: 1, StorageKey: "test/" + uuid()})
		if !errors.Is(err, service.ErrAgentNotFound) {
			t.Fatal("foreign scope accepted", err)
		}
	}
	var count int
	if err := pool.QueryRowContext(ctx, "SELECT count(*) FROM visible_document_versions").Scan(&count); err != nil || count != 0 {
		t.Fatal("upload became visible", count, err)
	}
	err := repo.SaveUpload(ctx, service.DocumentUploadRecord{AccountID: a, AgentID: x, DocumentID: uuid(), Version: 0, StorageKey: "test/" + uuid()})
	if err == nil || errors.Is(err, service.ErrUploadUncertain) {
		t.Fatal("expected definite rollback", err)
	}
	if err := pool.QueryRowContext(ctx, "SELECT count(*) FROM documents").Scan(&count); err != nil || count != 3 {
		t.Fatal("rollback failed", count, err)
	}
}
