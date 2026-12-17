package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"

	"faqbot/backend/internal/service"
)

type workerDocuments interface {
	WorkerOriginal(context.Context, service.WorkerJob) (service.WorkerOriginal, error)
	RegisterIndexChunks(context.Context, service.WorkerJob, map[string]service.IndexChunk) error
}

func NewWorkerDocuments(store workerDocuments) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/document-jobs/{id}/original", func(w http.ResponseWriter, r *http.Request) {
		job, ok := workerJob(r)
		w.Header().Set("Cache-Control", "no-store")
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		original, err := store.WorkerOriginal(r.Context(), job)
		if err != nil {
			workerDocumentError(w, err)
			return
		}
		w.Header().Set("Content-Type", original.Media)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": original.Name}))
		w.Header().Set("Content-Length", strconv.Itoa(len(original.Content)))
		_, _ = w.Write(original.Content)
	})
	mux.HandleFunc("PUT /internal/v1/document-jobs/{id}/chunks", func(w http.ResponseWriter, r *http.Request) {
		job, ok := workerJob(r)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 24<<20))
		decoder.DisallowUnknownFields()
		var chunks []service.IndexChunk
		err = decoder.Decode(&chunks)
		if err == nil {
			if end := decoder.Decode(new(any)); end != io.EOF {
				err = end
				if end == nil {
					err = errors.New("multiple JSON values")
				}
			}
		}
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
			} else {
				w.WriteHeader(http.StatusBadRequest)
			}
			return
		}
		index, ok := service.IndexChunks(job, chunks)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := store.RegisterIndexChunks(r.Context(), job, index); err != nil {
			workerDocumentError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func workerJob(r *http.Request) (service.WorkerJob, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return service.WorkerJob{}, false
	}
	for _, values := range q {
		if len(values) != 1 {
			return service.WorkerJob{}, false
		}
	}
	version, versionErr := strconv.ParseInt(q.Get("document_version"), 10, 64)
	revision, revisionErr := strconv.ParseInt(q.Get("knowledge_revision"), 10, 64)
	attempt, attemptErr := strconv.ParseInt(q.Get("attempt"), 10, 64)
	job := service.WorkerJob{
		ID: r.PathValue("id"), AccountID: q.Get("account_id"), AgentID: q.Get("agent_id"),
		DocumentID: q.Get("document_id"), OperationID: q.Get("operation_id"), EventType: q.Get("event_type"),
		RequestID: q.Get("request_id"), TraceID: q.Get("trace_id"), Version: version, Revision: revision, Attempt: attempt,
	}
	return job, versionErr == nil && revisionErr == nil && attemptErr == nil && job.Valid()
}

func workerDocumentError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrWorkerJobNotFound):
		w.WriteHeader(http.StatusNotFound)
	case errors.Is(err, service.ErrWorkerChunkConflict):
		w.WriteHeader(http.StatusConflict)
	default:
		w.WriteHeader(http.StatusInternalServerError)
	}
}
