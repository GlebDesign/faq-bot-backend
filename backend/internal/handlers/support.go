package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"
	"unicode/utf8"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

const (
	supportTicketsPath = "/api/v1/support/tickets"
	supportTicketPath  = "/api/v1/support/tickets/{id}"
	platformTicketPath = "/api/v1/platform/support/tickets/{id}"
)

type SupportService interface {
	List(context.Context, service.Scope, int, string) ([]models.SupportTicket, *string, error)
	Get(context.Context, service.Scope, string) (models.SupportTicket, error)
	Create(context.Context, service.Scope, string, string, models.SupportTicketCreate) (models.SupportTicket, error)
	ChangeStatus(context.Context, service.Scope, string, string, string, string) (models.SupportTicket, error)
}

type SupportHandler struct {
	sessions CabinetSessions
	support  SupportService
	origin   string
}

func NewSupportHandler(sessions CabinetSessions, support SupportService, origin string) *SupportHandler {
	return &SupportHandler{sessions: sessions, support: support, origin: origin}
}

func (h *SupportHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Pattern {
	case supportTicketsPath:
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			cabinetMethodNotAllowed(w, "GET, POST")
			return
		}
	case supportTicketPath:
		if r.Method != http.MethodGet {
			cabinetMethodNotAllowed(w, "GET")
			return
		}
	case platformTicketPath:
		if r.Method != http.MethodPatch {
			cabinetMethodNotAllowed(w, "PATCH")
			return
		}
	default:
		writeSupportError(w, service.ErrSupportNotFound)
		return
	}
	scope, err := cabinetScope(r, h.sessions, h.origin, r.Method != http.MethodGet)
	if err != nil {
		writeSupportError(w, err)
		return
	}
	if r.Method == http.MethodGet && r.Pattern == supportTicketsPath {
		h.list(w, r, scope)
		return
	}

	var item models.SupportTicket
	status := http.StatusOK
	key := ""
	if r.URL.RawQuery == "" && len(r.Header.Values("Idempotency-Key")) == 1 {
		key = r.Header.Get("Idempotency-Key")
	}
	switch r.Method {
	case http.MethodGet:
		if r.URL.RawQuery != "" {
			writeSupportError(w, service.ErrInvalidSupport)
			return
		}
		item, err = h.support.Get(r.Context(), scope, r.PathValue("id"))
	case http.MethodPost:
		in, ok := decodeSupportCreate(w, r)
		if key == "" || !ok {
			writeSupportError(w, service.ErrInvalidSupport)
			return
		}
		item, err = h.support.Create(r.Context(), scope, key, rand.Text(), in)
		status = http.StatusCreated
	case http.MethodPatch:
		var in dto.SupportStatusUpdate
		if key != "" {
			fields := readJSONObject(w, r, 1<<20)
			if len(fields) == 1 && fields["status"] != nil {
				if err := json.Unmarshal(fields["status"], &in.Status); err != nil {
					in = dto.SupportStatusUpdate{}
				}
			}
		}
		item, err = h.support.ChangeStatus(r.Context(), scope, r.PathValue("id"), key, rand.Text(), in.Status)
	}
	if err != nil {
		writeSupportError(w, err)
		return
	}
	writeJSON(w, status, supportTicketDTO(item))
}

func (h *SupportHandler) list(w http.ResponseWriter, r *http.Request, scope service.Scope) {
	limit, cursor, err := cabinetPage(r.URL.RawQuery)
	if err != nil {
		writeSupportError(w, service.ErrInvalidSupport)
		return
	}
	items, next, err := h.support.List(r.Context(), scope, limit, cursor)
	if err != nil {
		writeSupportError(w, err)
		return
	}
	out := dto.SupportTicketPage{Items: make([]dto.SupportTicket, 0, len(items)), NextCursor: next}
	for _, item := range items {
		out.Items = append(out.Items, supportTicketDTO(item))
	}
	writeJSON(w, http.StatusOK, out)
}

func decodeSupportCreate(w http.ResponseWriter, r *http.Request) (models.SupportTicketCreate, bool) {
	fields := readJSONObject(w, r, 1<<20)
	var in dto.SupportTicketCreate
	if len(fields) != 3 || fields["agent_id"] == nil ||
		json.Unmarshal(fields["category"], &in.Category) != nil ||
		json.Unmarshal(fields["agent_id"], &in.AgentID) != nil ||
		json.Unmarshal(fields["description"], &in.Description) != nil ||
		(in.AgentID != nil && !requestIDPattern.MatchString(*in.AgentID)) {
		return models.SupportTicketCreate{}, false
	}
	return models.SupportTicketCreate{Category: in.Category, AgentID: in.AgentID, Description: in.Description}, true
}

func readJSONObject(w http.ResponseWriter, r *http.Request, maxBytes int64) map[string]json.RawMessage {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil || !utf8.Valid(raw) || !validJSONSurrogates(raw) {
		return nil
	}
	return decodeJSONObject(json.NewDecoder(bytes.NewReader(raw)))
}

func supportTicketDTO(item models.SupportTicket) dto.SupportTicket {
	history := make([]dto.SupportStatusEvent, 0, len(item.History))
	for _, event := range item.History {
		history = append(history, dto.SupportStatusEvent{Status: event.Status, ChangedAt: event.ChangedAt.UTC().Format(time.RFC3339Nano)})
	}
	return dto.SupportTicket{
		ID: item.ID, Category: item.Category, AgentID: item.AgentID, Description: item.Description, Status: item.Status,
		History: history, AttachmentIDs: []string{}, CreatedAt: item.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func writeSupportError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, "unauthorized", "Вход не выполнен")
	case errors.Is(err, service.ErrForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "Запрос запрещён")
	case errors.Is(err, service.ErrInvalidSupport):
		writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
	case errors.Is(err, service.ErrSupportNotFound):
		writeError(w, http.StatusNotFound, "not_found", "Ресурс не найден")
	case errors.Is(err, service.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "idempotency_conflict", "Ключ операции уже использован")
	case errors.Is(err, service.ErrSupportStateConflict):
		writeError(w, http.StatusConflict, "conflict", "Недопустимый переход статуса")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "Внутренняя ошибка")
	}
}
