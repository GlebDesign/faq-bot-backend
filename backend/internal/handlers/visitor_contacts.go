package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

const (
	visitorContactCreatePath = "/api/v1/widget/conversations/{id}/contact-requests"
	visitorContactListPath   = "/api/v1/contact-requests"
	visitorContactDetailPath = "/api/v1/contact-requests/{id}"
)

type WidgetSessionVerifier interface {
	VerifyWidgetSession(context.Context, string) (models.VerifiedWidgetSession, error)
}

type VisitorContactHandler struct {
	sessions CabinetSessions
	contacts *service.VisitorContacts
	origin   string
	widget   WidgetSessionVerifier
}

func NewVisitorContactHandler(sessions CabinetSessions, contacts *service.VisitorContacts, origin string, widget WidgetSessionVerifier) *VisitorContactHandler {
	return &VisitorContactHandler{sessions: sessions, contacts: contacts, origin: origin, widget: widget}
}

func (h *VisitorContactHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Pattern {
	case visitorContactCreatePath:
		h.create(w, r)
		return
	case visitorContactListPath:
		if r.Method != http.MethodGet {
			cabinetMethodNotAllowed(w, "GET")
			return
		}
	case visitorContactDetailPath:
		if r.Method != http.MethodGet && r.Method != http.MethodPatch {
			cabinetMethodNotAllowed(w, "GET, PATCH")
			return
		}
	default:
		writeVisitorContactError(w, service.ErrVisitorContactNotFound)
		return
	}
	scope, err := cabinetScope(r, h.sessions, h.origin, r.Method == http.MethodPatch)
	if err != nil {
		writeVisitorContactError(w, err)
		return
	}
	if r.Pattern == visitorContactListPath {
		h.list(w, r, scope)
		return
	}

	id := r.PathValue("id")
	var item models.VisitorContact
	if r.Method == http.MethodGet {
		if r.URL.RawQuery != "" {
			writeVisitorContactError(w, service.ErrInvalidVisitorContact)
			return
		}
		item, err = h.contacts.Get(r.Context(), scope, id)
	} else {
		var in dto.ContactStatusUpdate
		fields := readJSONObject(w, r, 4096)
		if len(fields) != 1 || json.Unmarshal(fields["status"], &in.Status) != nil {
			in.Status = ""
		}
		item, err = h.contacts.ChangeStatus(r.Context(), scope, id, visitorContactKey(r), in.Status)
	}
	if err != nil {
		writeVisitorContactError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, visitorContactDTO(item))
}

func (h *VisitorContactHandler) create(w http.ResponseWriter, r *http.Request) {
	if h.widget == nil {
		writeVisitorContactError(w, service.ErrVisitorContactNotFound)
		return
	}
	if r.Method != http.MethodPost {
		cabinetMethodNotAllowed(w, "POST")
		return
	}
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 {
		writeVisitorContactError(w, service.ErrUnauthorized)
		return
	}
	scheme, token, ok := strings.Cut(auth[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t,") {
		writeVisitorContactError(w, service.ErrUnauthorized)
		return
	}
	session, err := h.widget.VerifyWidgetSession(r.Context(), token)
	if err != nil {
		writeVisitorContactError(w, err)
		return
	}
	origins := r.Header.Values("Origin")
	if len(origins) > 1 || (len(origins) == 1 && session.Origin != "" && origins[0] != session.Origin) {
		writeVisitorContactError(w, service.ErrForbidden)
		return
	}
	fields := readJSONObject(w, r, 4096)
	var in dto.ContactRequestCreate
	if len(fields) != 4 ||
		json.Unmarshal(fields["message_id"], &in.MessageID) != nil ||
		json.Unmarshal(fields["contact"], &in.Contact) != nil ||
		json.Unmarshal(fields["consent"], &in.Consent) != nil ||
		json.Unmarshal(fields["consent_version"], &in.ConsentVersion) != nil {
		writeVisitorContactError(w, service.ErrInvalidVisitorContact)
		return
	}
	id, err := h.contacts.Create(r.Context(), session, r.PathValue("id"), visitorContactKey(r), models.VisitorContactCreate(in))
	if err != nil {
		writeVisitorContactError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dto.ContactReceipt{RequestID: id, Status: "received"})
}

func (h *VisitorContactHandler) list(w http.ResponseWriter, r *http.Request, scope service.Scope) {
	limit, cursor, err := cabinetPage(r.URL.RawQuery)
	if err != nil {
		writeVisitorContactError(w, service.ErrInvalidVisitorContact)
		return
	}
	items, next, err := h.contacts.List(r.Context(), scope, limit, cursor)
	if err != nil {
		writeVisitorContactError(w, err)
		return
	}
	out := dto.ContactRequestPage{Items: make([]dto.ContactRequest, 0, len(items)), NextCursor: next}
	for _, item := range items {
		out.Items = append(out.Items, visitorContactDTO(item))
	}
	writeJSON(w, http.StatusOK, out)
}

func visitorContactKey(r *http.Request) string {
	keys := r.Header.Values("Idempotency-Key")
	if r.URL.RawQuery != "" || len(keys) != 1 {
		return ""
	}
	return keys[0]
}

func visitorContactDTO(item models.VisitorContact) dto.ContactRequest {
	return dto.ContactRequest{ID: item.ID, AgentID: item.AgentID, ConversationID: item.ConversationID,
		MessageID: item.MessageID, Contact: item.Contact, ConsentVersion: item.ConsentVersion,
		Status: item.Status, CreatedAt: item.CreatedAt.UTC().Format(time.RFC3339Nano)}
}

func writeVisitorContactError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, "unauthorized", "Вход не выполнен")
	case errors.Is(err, service.ErrForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "Запрос запрещён")
	case errors.Is(err, service.ErrInvalidVisitorContact):
		writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
	case errors.Is(err, service.ErrVisitorContactNotFound):
		writeError(w, http.StatusNotFound, "not_found", "Ресурс не найден")
	case errors.Is(err, service.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "idempotency_conflict", "Ключ операции уже использован")
	case errors.Is(err, service.ErrVisitorContactConflict):
		writeError(w, http.StatusConflict, "conflict", "Заявка уже существует или переход статуса недопустим")
	case errors.Is(err, service.ErrContactConsentRequired):
		writeError(w, http.StatusUnprocessableEntity, "consent_required", "Нужна актуальная версия согласия")
	case errors.Is(err, service.ErrVisitorContactLimit):
		w.Header().Set("Retry-After", "600")
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Слишком много запросов")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "Внутренняя ошибка")
	}
}
