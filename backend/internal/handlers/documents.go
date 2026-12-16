package handlers

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"faqbot/backend/internal/service"
)

type DocumentService interface {
	CheckUpload(context.Context, service.Scope, string, string) error
	Create(context.Context, service.Scope, string, string, string, string) (service.Document, error)
	Upload(context.Context, service.Scope, string, string, string, string, io.Reader) (service.Document, error)
	Get(context.Context, service.Scope, string) (service.Document, error)
	List(context.Context, service.Scope, string, int, string) ([]service.Document, *string, error)
	Retry(context.Context, service.Scope, string, string) (service.DocumentJob, error)
	Job(context.Context, service.Scope, string) (service.DocumentJob, error)
}

type DocumentHandler struct {
	sessions  CabinetSessions
	documents DocumentService
	origin    string
}

func NewDocumentHandler(s CabinetSessions, d DocumentService, origin string) *DocumentHandler {
	return &DocumentHandler{sessions: s, documents: d, origin: origin}
}

func (h *DocumentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	agent, doc, job := "", "", ""
	action := ""
	switch {
	case strings.HasPrefix(path, "/api/v1/agents/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/v1/agents/"), "/")
		if len(parts) < 2 || parts[1] != "documents" {
			break
		}
		agent = parts[0]
		if len(parts) == 2 && r.Method == http.MethodGet {
			action = "list"
		}
		if len(parts) == 2 && r.Method == http.MethodPost {
			action = "create"
		}
		if len(parts) == 3 && parts[2] == "upload" && r.Method == http.MethodPost {
			action = "upload"
		}
	case strings.HasPrefix(path, "/api/v1/documents/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/v1/documents/"), "/")
		doc = parts[0]
		if len(parts) == 1 && r.Method == http.MethodGet {
			action = "get"
		}
		if len(parts) == 2 && parts[1] == "reindex" && r.Method == http.MethodPost {
			action = "retry"
		}
	case strings.HasPrefix(path, "/api/v1/jobs/"):
		job = strings.TrimPrefix(path, "/api/v1/jobs/")
		if r.Method == http.MethodGet {
			action = "job"
		}
	}
	if action == "" {
		writeError(w, 404, "not_found", "Ресурс не найден")
		return
	}
	mutation := r.Method != http.MethodGet
	origins := r.Header.Values("Origin")
	if len(origins) > 1 || mutation && (len(origins) != 1 || origins[0] != h.origin) || !mutation && len(origins) == 1 && origins[0] != h.origin || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		h.writeError(w, service.ErrForbidden)
		return
	}
	token := ""
	if c, err := r.Cookie("faqbot_session"); err == nil {
		token = c.Value
	}
	scope, csrf, err := h.sessions.Scope(r.Context(), token)
	if err != nil {
		h.writeError(w, err)
		return
	}
	key := ""
	if mutation {
		values := r.Header.Values("X-CSRF-Token")
		if len(values) != 1 || values[0] == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(values[0])) != 1 {
			h.writeError(w, service.ErrForbidden)
			return
		}
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) != 1 || r.URL.RawQuery != "" {
			h.writeError(w, service.ErrInvalidDocument)
			return
		}
		key = keys[0]
	}
	if action == "upload" || action == "create" {
		if err := h.documents.CheckUpload(r.Context(), scope, agent, key); err != nil {
			h.writeError(w, err)
			return
		}
	}
	if action != "list" && r.URL.RawQuery != "" {
		h.writeError(w, service.ErrInvalidDocument)
		return
	}
	switch action {
	case "create":
		media, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if e != nil || media != "application/json" {
			h.writeError(w, service.ErrInvalidDocument)
			return
		}
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
		if e != nil || !utf8.Valid(raw) || !validJSONSurrogates(raw) {
			h.writeError(w, service.ErrInvalidDocument)
			return
		}
		var in struct {
			Name string
			Text string
		}
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		tok, e := dec.Token()
		if e != nil || tok != json.Delim('{') {
			h.writeError(w, service.ErrInvalidDocument)
			return
		}
		fields := map[string]string{}
		for dec.More() {
			tok, e := dec.Token()
			k, ok := tok.(string)
			if e != nil || !ok || (k != "name" && k != "text") {
				h.writeError(w, service.ErrInvalidDocument)
				return
			}
			if _, exists := fields[k]; exists {
				h.writeError(w, service.ErrInvalidDocument)
				return
			}
			var v *string
			if dec.Decode(&v) != nil || v == nil {
				h.writeError(w, service.ErrInvalidDocument)
				return
			}
			fields[k] = *v
		}
		if _, e := dec.Token(); e != nil || len(fields) != 2 || dec.Decode(new(any)) != io.EOF {
			h.writeError(w, service.ErrInvalidDocument)
			return
		}
		in.Name, in.Text = fields["name"], fields["text"]
		out, e := h.documents.Create(r.Context(), scope, agent, key, in.Name, in.Text)
		if e != nil {
			h.writeError(w, e)
			return
		}
		writeJSON(w, 202, out)
	case "upload":
		r.Body = http.MaxBytesReader(w, r.Body, service.DocumentUploadLimit+(64<<10))
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				h.writeError(w, service.ErrUploadTooLarge)
			} else {
				h.writeError(w, service.ErrInvalidDocument)
			}
			return
		}
		defer func() { _ = r.MultipartForm.RemoveAll() }()
		files := r.MultipartForm.File["file"]
		if len(files) != 1 || len(r.MultipartForm.File) != 1 || len(r.MultipartForm.Value) != 0 {
			h.writeError(w, service.ErrInvalidDocument)
			return
		}
		file, e := files[0].Open()
		if e != nil {
			h.writeError(w, service.ErrInvalidDocument)
			return
		}
		defer func() { _ = file.Close() }()
		out, e := h.documents.Upload(r.Context(), scope, agent, key, filepath.Base(files[0].Filename), files[0].Header.Get("Content-Type"), file)
		if e != nil {
			h.writeError(w, e)
			return
		}
		writeJSON(w, 202, out)
	case "list":
		q := r.URL.Query()
		if len(q["limit"]) > 1 || len(q["cursor"]) > 1 || len(q) > 2 {
			h.writeError(w, service.ErrInvalidDocument)
			return
		}
		for k := range q {
			if k != "limit" && k != "cursor" {
				h.writeError(w, service.ErrInvalidDocument)
				return
			}
		}
		limit := 20
		if q.Get("limit") != "" {
			limit, err = strconv.Atoi(q.Get("limit"))
			if err != nil {
				h.writeError(w, service.ErrInvalidDocument)
				return
			}
		}
		docs, next, e := h.documents.List(r.Context(), scope, agent, limit, q.Get("cursor"))
		if e != nil {
			h.writeError(w, e)
			return
		}
		if docs == nil {
			docs = []service.Document{}
		}
		writeJSON(w, 200, map[string]any{"items": docs, "next_cursor": next})
	case "get":
		out, e := h.documents.Get(r.Context(), scope, doc)
		if e != nil {
			h.writeError(w, e)
			return
		}
		w.Header().Set("ETag", string(rune(34))+strconv.FormatInt(out.Version, 10)+string(rune(34)))
		writeJSON(w, 200, out)
	case "job":
		out, e := h.documents.Job(r.Context(), scope, job)
		if e != nil {
			h.writeError(w, e)
			return
		}
		writeJSON(w, 200, out)
	case "retry":
		body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
		if e != nil || len(body) != 0 {
			h.writeError(w, service.ErrInvalidDocument)
			return
		}
		out, e := h.documents.Retry(r.Context(), scope, doc, key)
		if e != nil {
			h.writeError(w, e)
			return
		}
		writeJSON(w, 202, out)
	}
}

func (h *DocumentHandler) writeError(w http.ResponseWriter, err error) {
	status, code, message := 500, "internal_error", "Внутренняя ошибка"
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		status, code, message = 401, "unauthorized", "Вход не выполнен"
	case errors.Is(err, service.ErrForbidden):
		status, code, message = 403, "forbidden", "Запрос запрещён"
	case errors.Is(err, service.ErrDocumentNotFound), errors.Is(err, service.ErrAgentNotFound):
		status, code, message = 404, "not_found", "Ресурс не найден"
	case errors.Is(err, service.ErrIdempotencyConflict):
		status, code, message = 409, "idempotency_conflict", "Ключ операции уже использован"
	case errors.Is(err, service.ErrDocumentState):
		status, code, message = 409, "state_conflict", "Состояние документа изменилось"
	case errors.Is(err, service.ErrUploadTooLarge):
		status, code, message = 413, "payload_too_large", "Файл слишком большой"
	case errors.Is(err, service.ErrUploadType):
		status, code, message = 415, "unsupported_media_type", "Тип файла не поддерживается"
	case errors.Is(err, service.ErrInvalidDocument), errors.Is(err, service.ErrUploadEmpty):
		status, code, message = 400, "invalid_request", "Некорректный запрос"
	case errors.Is(err, service.ErrDocumentUnavailable):
		status, code, message = 503, "service_unavailable", "Хранилище недоступно"
	}
	writeError(w, status, code, message)
}
