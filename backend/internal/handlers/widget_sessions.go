package handlers

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

const widgetSessionsPath = "/api/v1/widget/sessions"

const embedTickets = "/api/v1/widget/embed-tickets"
const embedSessions = "/api/v1/widget/embed-sessions"

type WidgetSessionHandler struct {
	requestLimiter
	sessions *service.WidgetSessions
	frame    string
}

func NewWidgetSessionHandler(sessions *service.WidgetSessions, frame string) *WidgetSessionHandler {
	return &WidgetSessionHandler{sessions: sessions, frame: frame}
}

func (h *WidgetSessionHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		allow := "POST, OPTIONS"
		if r.Pattern == embedSessions {
			allow = "POST"
		}
		cabinetMethodNotAllowed(w, allow)
		return
	}
	if !h.allow(r, 60) {
		h.rateLimit(w)
		return
	}
	origins := r.Header.Values("Origin")
	if len(origins) != 1 {
		writeVisitorContactError(w, service.ErrForbidden)
		return
	}
	fields := readJSONObject(w, r, 4096)
	var in dto.WidgetSessionCreate
	exchange := r.Pattern == embedSessions
	if r.URL.RawQuery != "" || !decodeString(fields["agent_public_id"], &in.AgentPublicID) || !exchange && len(fields) != 1 {
		writeVisitorContactError(w, service.ErrInvalidVisitorContact)
		return
	}
	var result models.WidgetSession
	var err error
	switch r.Pattern {
	case embedTickets:
		var token string
		token, err = h.sessions.Ticket(r.Context(), in.AgentPublicID, origins[0])
		if err == nil {
			w.Header().Set("Access-Control-Allow-Origin", origins[0])
			writeJSON(w, 201, map[string]string{"ticket": token})
			return
		}
	case embedSessions:
		if origins[0] != h.frame {
			writeVisitorContactError(w, service.ErrForbidden)
			return
		}
		var parent, token string
		if len(fields) != 3 || !decodeString(fields["parent_origin"], &parent) || !decodeString(fields["ticket"], &token) {
			writeVisitorContactError(w, service.ErrInvalidVisitorContact)
			return
		}
		result, err = h.sessions.Exchange(r.Context(), in.AgentPublicID, parent, h.frame, token)
	default:
		result, err = h.sessions.Create(r.Context(), in.AgentPublicID, origins[0])
	}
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

func (h *WidgetSessionHandler) cors(next http.Handler, allowGet bool) http.Handler {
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
				if allowGet {
					w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
				}
			}
		}
		if r.Method != http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Access-Control-Request-Method")
		method := r.Header.Get("Access-Control-Request-Method")
		if w.Header().Get("Access-Control-Allow-Origin") == "" || (method != http.MethodPost && (!allowGet || method != http.MethodGet)) {
			writeVisitorContactError(w, service.ErrForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Methods", method)
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Request-ID")
		w.WriteHeader(http.StatusNoContent)
	})
}

func verifyWidgetRequest(r *http.Request, verifier WidgetSessionVerifier, requireOrigin bool) (models.VerifiedWidgetSession, error) {
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 {
		return models.VerifiedWidgetSession{}, service.ErrUnauthorized
	}
	scheme, token, ok := strings.Cut(auth[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t,") {
		return models.VerifiedWidgetSession{}, service.ErrUnauthorized
	}
	session, err := verifier.VerifyWidgetSession(r.Context(), token)
	if err != nil {
		return models.VerifiedWidgetSession{}, err
	}
	origins := r.Header.Values("Origin")
	if len(origins) > 1 || requireOrigin && len(origins) != 1 ||
		len(origins) == 1 && session.Origin != "" && origins[0] != session.Origin {
		return models.VerifiedWidgetSession{}, service.ErrForbidden
	}
	return session, nil
}
