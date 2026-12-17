package service

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/models"
)

type ResultStore interface {
	ApplyResult(context.Context, *sql.Tx, messaging.Message) (bool, error)
}

type Results struct {
	store ResultStore
	pool  *sql.DB
	audit AuditWriter
}

func NewResults(pool *sql.DB, store ResultStore, audit AuditWriter) *Results {
	return &Results{pool: pool, store: store, audit: audit}
}

func (r *Results) Apply(ctx context.Context, msg messaging.Message) error {
	return db.WithTx(ctx, r.pool, func(ctx context.Context, tx *sql.Tx) error {
		applied, err := r.store.ApplyResult(ctx, tx, msg)
		if err != nil || !applied {
			return err
		}
		entity, id, action := "document", msg.DocumentID, "document.index_"
		if strings.HasPrefix(msg.EventType, "document.delete.") {
			action = "document.delete_"
		} else if strings.HasPrefix(msg.EventType, "coverage.run.") {
			entity, id, action = "coverage", msg.CoverageRunID, "coverage."
		}
		outcome := "success"
		if msg.Status == "failed" {
			outcome = "failure"
		}
		return r.audit.WriteInTx(ctx, tx, models.AuditActor{Type: "service", ID: "go-api"}, models.AuditEvent{
			OperationID: msg.JobID, Scope: "tenant", AccountID: msg.AccountID, Action: action + msg.Status,
			EntityType: entity, EntityID: id, Outcome: outcome, OccurredAt: time.Now().UTC(),
			RequestID: msg.RequestID, TraceID: msg.TraceID, SourceService: "go-api",
		})
	})
}
