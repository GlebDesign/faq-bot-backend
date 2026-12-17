package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

var (
	ErrWorkerJobNotFound   = errors.New("current document index job not found")
	ErrWorkerChunkConflict = errors.New("different chunks already registered for job")
)

type WorkerJob struct {
	ID, AccountID, AgentID, DocumentID, OperationID, EventType, RequestID, TraceID string
	Version, Revision, Attempt                                                     int64
}

func (j WorkerJob) Valid() bool {
	for _, id := range []string{j.ID, j.AccountID, j.AgentID, j.DocumentID, j.OperationID} {
		if !auditUUID.MatchString(id) {
			return false
		}
	}
	return (j.EventType == "document.index" || j.EventType == "document.reindex") &&
		j.Version > 0 && j.Revision > 0 && j.Attempt > 0 && j.Attempt <= 100 &&
		validWorkerText(j.RequestID, 128, false) && validWorkerText(j.TraceID, 128, false)
}

type WorkerOriginal struct {
	Name, Media string
	Content     []byte
}

type IndexChunk struct {
	ID        string `json:"chunk_id"`
	Number    int    `json:"number"`
	Content   string `json:"content"`
	Page      int32  `json:"page"`
	Heading   string `json:"heading"`
	StartChar int64  `json:"start_char"`
}

func IndexChunks(job WorkerJob, chunks []IndexChunk) (map[string]IndexChunk, bool) {
	if len(chunks) == 0 || len(chunks) > 1000 {
		return nil, false
	}
	out := make(map[string]IndexChunk, len(chunks))
	for number, chunk := range chunks {
		if chunk.Number != number || chunk.Page < 0 || chunk.StartChar < 0 ||
			!validWorkerText(chunk.Content, 4000, false) || !validWorkerText(chunk.Heading, 200, true) {
			return nil, false
		}
		digest := sha256.Sum256(fmt.Appendf(nil, "%s:%d:%d:%s", job.DocumentID, job.Version, number, chunk.Content))
		if chunk.ID != hex.EncodeToString(digest[:]) {
			return nil, false
		}
		out[chunk.ID] = chunk
	}
	return out, true
}

func validWorkerText(s string, maxRunes int, allowEmpty bool) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0) && utf8.RuneCountInString(s) <= maxRunes &&
		(allowEmpty || strings.TrimSpace(s) != "")
}
