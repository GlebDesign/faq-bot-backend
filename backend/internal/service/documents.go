package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

var (
	ErrDocumentNotFound    = errors.New("document not found")
	ErrInvalidDocument     = errors.New("invalid document request")
	ErrDocumentState       = errors.New("document state conflict")
	ErrDocumentUnavailable = errors.New("document storage unavailable")
)

type Document struct {
	ID                string  `json:"id"`
	AgentID           string  `json:"agent_id"`
	Name              string  `json:"name"`
	Version           int64   `json:"version"`
	KnowledgeRevision int64   `json:"knowledge_revision"`
	Status            string  `json:"status"`
	ErrorCode         *string `json:"error_code"`
}

type DocumentJob struct {
	ID        string  `json:"id"`
	Status    string  `json:"status"`
	ErrorCode *string `json:"error_code"`
}

type DocumentPosition struct {
	CreatedAt time.Time
	ID        string
}

type DocumentOperation struct {
	ID, AccountID, ActorID, AgentID, Operation, Resource string
	KeyHash, PayloadHash, Result                         []byte
}

type DocumentAttempt struct {
	Document
	JobID, OperationID, EventType string
	Attempt                       int64
}

type DocumentStore interface {
	LockAgent(context.Context, *sql.Tx, string, string) (int64, error)
	ReserveDocument(context.Context, *sql.Tx, DocumentOperation) (DocumentOperation, error)
	CompleteDocument(context.Context, *sql.Tx, DocumentOperation) error
	InsertDocument(context.Context, *sql.Tx, DocumentUploadRecord, string, int64) error
	InsertDocumentJob(context.Context, *sql.Tx, Document, string, string, string, string, int64) error
	Document(context.Context, string, string) (Document, error)
	DocumentAgentID(context.Context, string, string) (string, error)
	LockDocument(context.Context, *sql.Tx, string, string) (DocumentAttempt, error)
	InsertReindexVersion(context.Context, *sql.Tx, string, Document) error
	RetryDocument(context.Context, *sql.Tx, string, string, string, string) error
	Documents(context.Context, string, string, int, *DocumentPosition) ([]Document, []DocumentPosition, error)
	DocumentJob(context.Context, string, string) (DocumentJob, error)
}

type Documents struct {
	pool      *sql.DB
	store     DocumentStore
	uploads   *DocumentUploads
	audit     AuditWriter
	cursorKey []byte
}

func NewDocuments(pool *sql.DB, store DocumentStore, storage DocumentStorage, agents uploadAgents, audit AuditWriter, cursorKey []byte) *Documents {
	return &Documents{pool: pool, store: store, uploads: NewDocumentUploads(storage, agents), audit: audit, cursorKey: append([]byte(nil), cursorKey...)}
}

func validDocumentName(name string) bool {
	return utf8.ValidString(name) && strings.TrimSpace(name) != "" && !strings.ContainsRune(name, 0) && utf8.RuneCountInString(name) <= 200
}

func (d *Documents) CheckUpload(ctx context.Context, s Scope, agent, key string) error {
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return err
	}
	if !validIdempotencyKey(key) {
		return ErrInvalidDocument
	}
	if !auditUUID.MatchString(agent) {
		return ErrAgentNotFound
	}
	if _, err := d.uploads.agents.Get(ctx, nil, s.accountID, agent, false); err != nil {
		return err
	}
	if d.uploads.storage == nil {
		return ErrDocumentUnavailable
	}
	return nil
}

func (d *Documents) Create(ctx context.Context, s Scope, agent, key, name, text string) (Document, error) {
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) || strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > 200000 {
		return Document{}, ErrInvalidDocument
	}
	return d.accept(ctx, s, agent, key, name, "create", "text/plain", strings.NewReader(text))
}

func (d *Documents) Upload(ctx context.Context, s Scope, agent, key, name, media string, src io.Reader) (Document, error) {
	return d.accept(ctx, s, agent, key, name, "upload", media, src)
}

func (d *Documents) accept(ctx context.Context, s Scope, agent, key, name, operation, media string, src io.Reader) (Document, error) {
	var out Document
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return out, err
	}
	if !validIdempotencyKey(key) || !validDocumentName(name) {
		return out, ErrInvalidDocument
	}
	if d.uploads.storage == nil {
		return out, ErrDocumentUnavailable
	}
	in, obj, err := d.uploads.Prepare(ctx, s, agent, media, src, operation == "create")
	if err != nil {
		return out, err
	}
	payload, err := json.Marshal(struct {
		Name, Media string
		Hash        []byte
	}{name, in.Media, in.Hash[:]})
	if err != nil {
		return out, errors.Join(err, d.uploads.cleanup(ctx, obj))
	}
	op, err := documentOperation(s, agent, operation, agent, key, payload)
	if err != nil {
		return out, errors.Join(err, d.uploads.cleanup(ctx, obj))
	}
	used, committing := false, false
	err = db.WithTx(ctx, d.pool, func(ctx context.Context, tx *sql.Tx) error {
		revision, err := d.store.LockAgent(ctx, tx, s.accountID, agent)
		if err != nil {
			return err
		}
		saved, err := d.store.ReserveDocument(ctx, tx, op)
		if err != nil {
			return err
		}
		if len(saved.Result) > 0 {
			return json.Unmarshal(saved.Result, &out)
		}
		out = Document{ID: in.DocumentID, AgentID: agent, Name: name, Version: 1, KnowledgeRevision: revision + 1, Status: "pending"}
		if err := d.store.InsertDocument(ctx, tx, in, name, out.KnowledgeRevision); err != nil {
			return err
		}
		job, err := uploadID()
		if err != nil {
			return err
		}
		if err := d.store.InsertDocumentJob(ctx, tx, out, job, saved.ID, saved.ID, "document.index", 1); err != nil {
			return err
		}
		if err := d.audit.WriteInTx(ctx, tx, models.AuditActor{Type: "user", ID: s.actorID}, models.AuditEvent{
			OperationID: saved.ID, Scope: "tenant", AccountID: s.accountID, Action: "document.uploaded", EntityType: "document", EntityID: out.ID, Outcome: "success", OccurredAt: time.Now().UTC(), RequestID: saved.ID, SourceService: "go-api",
		}); err != nil {
			return err
		}
		saved.Result, err = json.Marshal(out)
		if err != nil {
			return err
		}
		if err := d.store.CompleteDocument(ctx, tx, saved); err != nil {
			return err
		}
		used = true
		committing = true
		return nil
	})
	if err != nil {
		if committing && !db.DefiniteCommitFailure(err) {
			return Document{}, errors.Join(ErrUploadUncertain, err)
		}
		return Document{}, errors.Join(err, d.uploads.cleanup(ctx, obj))
	}
	if !used {
		if err := d.uploads.cleanup(ctx, obj); err != nil {
			return Document{}, err
		}
	}
	return out, nil
}

func documentOperation(s Scope, agent, operation, resource, key string, payload []byte) (DocumentOperation, error) {
	id, err := uploadID()
	if err != nil {
		return DocumentOperation{}, err
	}
	kh, ph := sha256.Sum256([]byte(key)), sha256.Sum256(payload)
	return DocumentOperation{ID: id, AccountID: s.accountID, ActorID: s.actorID, AgentID: agent, Operation: operation, Resource: resource, KeyHash: kh[:], PayloadHash: ph[:]}, nil
}

func (d *Documents) Get(ctx context.Context, s Scope, id string) (Document, error) {
	if err := s.authorizeMember(); err != nil {
		return Document{}, err
	}
	if !auditUUID.MatchString(id) {
		return Document{}, ErrDocumentNotFound
	}
	return d.store.Document(ctx, s.accountID, id)
}

func (d *Documents) Job(ctx context.Context, s Scope, id string) (DocumentJob, error) {
	if err := s.authorizeMember(); err != nil {
		return DocumentJob{}, err
	}
	if !auditUUID.MatchString(id) {
		return DocumentJob{}, ErrDocumentNotFound
	}
	return d.store.DocumentJob(ctx, s.accountID, id)
}

func (d *Documents) List(ctx context.Context, s Scope, agent string, limit int, cursor string) ([]Document, *string, error) {
	if err := s.authorizeMember(); err != nil {
		return nil, nil, err
	}
	if !auditUUID.MatchString(agent) {
		return nil, nil, ErrAgentNotFound
	}
	if limit < 1 || limit > 100 {
		return nil, nil, ErrInvalidDocument
	}
	type page struct {
		Account, Agent string
		Position       DocumentPosition
	}
	var pos *DocumentPosition
	if cursor != "" {
		var p page
		if len(cursor) > 512 || !decodeSignedCursor(d.cursorKey, "documents", cursor, &p) || p.Account != s.accountID || p.Agent != agent || !auditUUID.MatchString(p.Position.ID) || p.Position.CreatedAt.IsZero() {
			return nil, nil, ErrInvalidDocument
		}
		pos = &p.Position
	}
	items, positions, err := d.store.Documents(ctx, s.accountID, agent, limit+1, pos)
	if err != nil {
		return nil, nil, err
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		next, err = encodeSignedCursor(d.cursorKey, "documents", page{s.accountID, agent, positions[limit-1]})
	}
	return items, next, err
}

func (d *Documents) Retry(ctx context.Context, s Scope, id, key string) (DocumentJob, error) {
	var out DocumentJob
	if err := s.authorizeOwnerOrAdmin(); err != nil {
		return out, err
	}
	if !auditUUID.MatchString(id) {
		return out, ErrDocumentNotFound
	}
	if !validIdempotencyKey(key) {
		return out, ErrInvalidDocument
	}
	agent, err := d.store.DocumentAgentID(ctx, s.accountID, id)
	if err != nil {
		return out, err
	}
	op, err := documentOperation(s, agent, "reindex", id, key, []byte(id))
	if err != nil {
		return out, err
	}
	err = db.WithTx(ctx, d.pool, func(ctx context.Context, tx *sql.Tx) error {
		revision, err := d.store.LockAgent(ctx, tx, s.accountID, agent)
		if err != nil {
			return err
		}
		current, err := d.store.LockDocument(ctx, tx, s.accountID, id)
		if err != nil {
			return err
		}
		saved, err := d.store.ReserveDocument(ctx, tx, op)
		if err != nil {
			return err
		}
		if len(saved.Result) > 0 {
			return json.Unmarshal(saved.Result, &out)
		}
		if current.Status != "ready" && (current.Status != "failed" || current.Attempt >= 100 ||
			current.EventType != "document.index" && current.EventType != "document.reindex") {
			return ErrDocumentState
		}
		job, err := uploadID()
		if err != nil {
			return err
		}
		candidate := current.Document
		operation, event, attempt := current.OperationID, current.EventType, current.Attempt+1
		if current.Status == "ready" {
			candidate.Version++
			candidate.KnowledgeRevision = revision + 1
			if err := d.store.InsertReindexVersion(ctx, tx, s.accountID, candidate); err != nil {
				return err
			}
			operation, event, attempt = saved.ID, "document.reindex", 1
		}
		if err := d.store.InsertDocumentJob(ctx, tx, candidate, job, operation, saved.ID, event, attempt); err != nil {
			return err
		}
		if current.Status == "failed" {
			if err := d.store.RetryDocument(ctx, tx, s.accountID, id, current.JobID, job); err != nil {
				return err
			}
		}
		if err := d.audit.WriteInTx(ctx, tx, models.AuditActor{Type: "user", ID: s.actorID}, models.AuditEvent{
			OperationID: saved.ID, Scope: "tenant", AccountID: s.accountID, Action: "document.retry_requested", EntityType: "document", EntityID: id, Outcome: "pending", OccurredAt: time.Now().UTC(), RequestID: saved.ID, SourceService: "go-api",
		}); err != nil {
			return err
		}
		out = DocumentJob{ID: job, Status: "pending"}
		saved.Result, err = json.Marshal(out)
		if err != nil {
			return fmt.Errorf("encode retry result: %w", err)
		}
		return d.store.CompleteDocument(ctx, tx, saved)
	})
	if err != nil {
		return DocumentJob{}, err
	}
	return out, nil
}
