package handlers

import (
	"errors"
	"net/http"
	"time"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type AuditHandler struct {
	sessions CabinetSessions
	audit    *service.AuditRead
	origin   string
}

func NewAuditHandler(sessions CabinetSessions, audit *service.AuditRead, origin string) *AuditHandler {
	return &AuditHandler{sessions: sessions, audit: audit, origin: origin}
}

func (h *AuditHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		cabinetMethodNotAllowed(w, "GET")
		return
	}
	scope, err := cabinetScope(r, h.sessions, h.origin, false)
	if err != nil {
		writeAuditReadError(w, err)
		return
	}

	if r.Pattern == "/api/v1/audit-events/{id}" {
		entry, err := h.audit.Get(r.Context(), scope, r.PathValue("id"), r.URL.RawQuery != "")
		if err != nil {
			writeAuditReadError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, auditEventDTO(entry))
		return
	}

	limit, cursor, err := cabinetPage(r.URL.RawQuery)
	if err != nil {
		limit = 0
	}
	entries, next, err := h.audit.List(r.Context(), scope, limit, cursor)
	if err != nil {
		writeAuditReadError(w, err)
		return
	}
	page := dto.AuditPage{Items: make([]dto.AuditEvent, 0, len(entries)), NextCursor: next}
	for _, entry := range entries {
		page.Items = append(page.Items, auditEventDTO(entry))
	}
	writeJSON(w, http.StatusOK, page)
}

func auditEventDTO(entry models.AuditEntry) dto.AuditEvent {
	return dto.AuditEvent{
		ID: entry.ID, AccountID: entry.AccountID, ActorID: entry.ActorID, Action: entry.Action,
		ResourceType: entry.ResourceType, ResourceID: entry.ResourceID, RequestID: entry.RequestID,
		CreatedAt: entry.RecordedAt.UTC().Format(time.RFC3339Nano),
	}
}

func writeAuditReadError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, "unauthorized", "Вход не выполнен")
	case errors.Is(err, service.ErrForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "Запрос запрещён")
	case errors.Is(err, service.ErrInvalidAuditRead):
		writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
	case errors.Is(err, service.ErrAuditEventNotFound):
		writeError(w, http.StatusNotFound, "not_found", "Ресурс не найден")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "Внутренняя ошибка")
	}
}
