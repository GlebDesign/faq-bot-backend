package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/service"
)

const widgetSessionsPath = "/api/v1/widget/sessions"

type WidgetSessionHandler struct{ sessions *service.WidgetSessions }

func NewWidgetSessionHandler(sessions *service.WidgetSessions) *WidgetSessionHandler {
	return &WidgetSessionHandler{sessions: sessions}
}

func (h *WidgetSessionHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		cabinetMethodNotAllowed(w, "POST, OPTIONS")
		return
	}
	origins := r.Header.Values("Origin")
	if len(origins) != 1 {
		writeVisitorContactError(w, service.ErrForbidden)
		return
	}
	fields := readJSONObject(w, r, 4096)
	var in dto.WidgetSessionCreate
	if r.URL.RawQuery != "" || len(fields) != 1 || json.Unmarshal(fields["agent_public_id"], &in.AgentPublicID) != nil {
		writeVisitorContactError(w, service.ErrInvalidVisitorContact)
		return
	}
	result, err := h.sessions.Create(r.Context(), in.AgentPublicID, origins[0])
	if err != nil {
		switch {
		case errors.Is(err, service.ErrAgentNotFound):
			err = service.ErrVisitorContactNotFound
		case errors.Is(err, service.ErrInvalidWidgetSession):
			err = service.ErrInvalidVisitorContact
		}
		writeVisitorContactError(w, err)
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", origins[0])
	writeJSON(w, http.StatusCreated, dto.WidgetSession{
		SessionToken: result.Token, ExpiresAt: result.ExpiresAt.UTC().Format(time.RFC3339Nano),
		ConversationID: result.ConversationID, ConfigRevision: result.ConfigRevision,
		WidgetConfig: result.Config, ConsentVersion: result.ConsentVersion, ConsentText: result.ConsentText,
	})
}

func (h *WidgetSessionHandler) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Origin")
		origins := r.Header.Values("Origin")
		if len(origins) == 1 {
			allowed, err := h.sessions.AllowsOrigin(r.Context(), origins[0])
			if err != nil {
				writeVisitorContactError(w, err)
				return
			}
			if allowed {
				w.Header().Set("Access-Control-Allow-Origin", origins[0])
			}
		}
		if r.Method != http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Access-Control-Request-Method")
		if w.Header().Get("Access-Control-Allow-Origin") == "" || r.Header.Get("Access-Control-Request-Method") != http.MethodPost {
			writeVisitorContactError(w, service.ErrForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Methods", http.MethodPost)
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Request-ID")
		w.WriteHeader(http.StatusNoContent)
	})
}
