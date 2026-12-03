package handlers

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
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

	limit, cursor, filters := auditPage(r.URL.RawQuery)
	entries, next, err := h.audit.List(r.Context(), scope, limit, cursor, filters)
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

func auditPage(raw string) (int, string, models.AuditFilters) {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return 0, "", models.AuditFilters{}
	}
	limit := 20
	var cursor string
	var filters models.AuditFilters
	for name, values := range query {
		if len(values) != 1 || values[0] == "" {
			return 0, "", models.AuditFilters{}
		}
		value := values[0]
		switch name {
		case "limit":
			limit, err = strconv.Atoi(value)
		case "cursor":
			cursor = value
		case "from":
			filters.From, err = auditTime(value)
		case "to":
			filters.To, err = auditTime(value)
		case "actor":
			filters.ActorID = value
		case "action":
			filters.Action = value
		case "outcome":
			filters.Outcome = value
		case "entity":
			filters.EntityID = value
		default:
			return 0, "", models.AuditFilters{}
		}
		if err != nil {
			return 0, "", models.AuditFilters{}
		}
	}
	return limit, cursor, filters
}

var auditDateTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-5][0-9](\.[0-9]{1,6})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

func auditTime(value string) (*time.Time, error) {
	if !auditDateTime.MatchString(value) {
		return nil, service.ErrInvalidAuditRead
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, service.ErrInvalidAuditRead
	}
	utc := parsed.UTC()
	return &utc, nil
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
