package messaging

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

type Message struct {
	SchemaVersion     int              `json:"schema_version"`
	EventType         string           `json:"event_type"`
	JobID             string           `json:"job_id"`
	OperationID       string           `json:"operation_id"`
	AccountID         string           `json:"account_id"`
	AgentID           string           `json:"agent_id"`
	RequestID         string           `json:"request_id"`
	TraceID           string           `json:"trace_id"`
	Attempt           int64            `json:"attempt"`
	KnowledgeRevision int64            `json:"knowledge_revision"`
	DocumentID        string           `json:"document_id,omitempty"`
	DocumentVersion   int64            `json:"document_version,omitempty"`
	CoverageRunID     string           `json:"coverage_run_id,omitempty"`
	Status            string           `json:"status,omitempty"`
	ErrorCode         json.RawMessage  `json:"error_code,omitempty"`
	ChunksIndexed     *int64           `json:"chunks_indexed,omitempty"`
	Results           []CoverageResult `json:"results,omitempty"`
}

type CoverageResult struct {
	Question  string `json:"question"`
	HasAnswer bool   `json:"has_answer"`
	Answer    string `json:"answer"`
}

func Route(event string) (exchange, key string) {
	for _, job := range []string{"document.index", "document.delete", "document.reindex", "coverage.run"} {
		switch event {
		case job:
			return "faq.jobs", job
		case job + ".completed":
			return "faq.job-results", "jobs.completed"
		case job + ".failed":
			return "faq.job-results", "jobs.failed"
		}
	}
	return "", ""
}

var ErrInvalidResult = errors.New("invalid result")

var resultUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func DecodeResult(body []byte, eventType, routingKey string) (Message, error) {
	var msg Message
	if len(body) == 0 || len(body) > 2<<20 || !utf8.Valid(body) {
		return msg, ErrInvalidResult
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return msg, ErrInvalidResult
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&msg); err != nil {
		return msg, ErrInvalidResult
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return msg, ErrInvalidResult
	}
	required := []string{"schema_version", "event_type", "job_id", "operation_id", "account_id", "agent_id", "request_id", "trace_id", "attempt", "knowledge_revision", "status"}
	for _, key := range required {
		if len(fields[key]) == 0 || string(fields[key]) == "null" {
			return msg, ErrInvalidResult
		}
	}
	for _, id := range []string{msg.JobID, msg.OperationID, msg.AccountID, msg.AgentID} {
		if !resultUUID.MatchString(id) {
			return msg, ErrInvalidResult
		}
	}
	exchange, key := Route(msg.EventType)
	if msg.SchemaVersion != 1 || exchange != "faq.job-results" || key != routingKey ||
		eventType != "" && eventType != msg.EventType ||
		strings.ContainsRune(msg.RequestID, 0) || strings.ContainsRune(msg.TraceID, 0) ||
		msg.Status != strings.TrimPrefix(key, "jobs.") ||
		msg.Attempt < 1 || msg.Attempt > 100 || msg.KnowledgeRevision < 1 ||
		utf8.RuneCountInString(msg.RequestID) < 1 || utf8.RuneCountInString(msg.RequestID) > 128 ||
		utf8.RuneCountInString(msg.TraceID) < 1 || utf8.RuneCountInString(msg.TraceID) > 128 {
		return msg, ErrInvalidResult
	}
	coverage := strings.HasPrefix(msg.EventType, "coverage.run.")
	allowed := map[string]bool{}
	if coverage {
		if !resultUUID.MatchString(msg.CoverageRunID) {
			return msg, ErrInvalidResult
		}
		allowed["coverage_run_id"] = true
	} else {
		if !resultUUID.MatchString(msg.DocumentID) || msg.DocumentVersion < 1 {
			return msg, ErrInvalidResult
		}
		allowed["document_id"], allowed["document_version"] = true, true
	}
	switch {
	case msg.Status == "completed" && coverage:
		allowed["results"] = true
		if len(msg.Results) < 1 || len(msg.Results) > 100 {
			return msg, ErrInvalidResult
		}
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(fields["results"], &items); err != nil {
			return msg, ErrInvalidResult
		}
		for i, item := range msg.Results {
			if len(items[i]) != 3 || len(item.Question) == 0 || utf8.RuneCountInString(item.Question) > 2000 ||
				len(item.Answer) == 0 || utf8.RuneCountInString(item.Answer) > 10000 ||
				strings.ContainsRune(item.Question, 0) || strings.ContainsRune(item.Answer, 0) ||
				string(items[i]["has_answer"]) != "true" && string(items[i]["has_answer"]) != "false" {
				return msg, ErrInvalidResult
			}
		}
	case msg.Status == "completed" && !strings.HasPrefix(msg.EventType, "document.delete."):
		allowed["chunks_indexed"] = true
		if msg.ChunksIndexed == nil || *msg.ChunksIndexed < 0 {
			return msg, ErrInvalidResult
		}
	case msg.Status == "failed":
		allowed["error_code"] = true
		var code string
		if json.Unmarshal(msg.ErrorCode, &code) != nil {
			return msg, ErrInvalidResult
		}
		valid := code == "processing_failed"
		if strings.HasPrefix(msg.EventType, "document.delete.") {
			valid = code == "delete_failed"
		} else if coverage {
			valid = valid || code == "ai_unavailable" || code == "deadline_exceeded"
		}
		if !valid {
			return msg, ErrInvalidResult
		}
	}
	for field, value := range fields {
		switch field {
		case "schema_version", "event_type", "job_id", "operation_id", "account_id", "agent_id", "request_id", "trace_id", "attempt", "knowledge_revision", "status":
		default:
			if !allowed[field] || string(value) == "null" {
				return msg, ErrInvalidResult
			}
		}
	}
	msg.JobID = strings.ToLower(msg.JobID)
	msg.OperationID = strings.ToLower(msg.OperationID)
	msg.AccountID = strings.ToLower(msg.AccountID)
	msg.AgentID = strings.ToLower(msg.AgentID)
	msg.DocumentID = strings.ToLower(msg.DocumentID)
	msg.CoverageRunID = strings.ToLower(msg.CoverageRunID)
	return msg, nil
}
