package handlers

import (
	"context"
	"crypto/rand"
	"net/http"
	"regexp"
	"sync/atomic"
	"time"
)

type Health struct {
	Check   func(context.Context) error
	started atomic.Bool
	ready   atomic.Bool
}

func (h *Health) Start() { h.started.Store(true); h.ready.Store(true) }
func (h *Health) Drain() { h.ready.Store(false) }

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

func NewHandler(health *Health, endpoints ...http.Handler) http.Handler {
	mux := http.NewServeMux()
	var widgetSessions *WidgetSessionHandler
	var widgetChat *WidgetChatHandler
	var publicContacts *VisitorContactHandler
	for _, endpoint := range endpoints {
		switch h := endpoint.(type) {
		case *PlatformHandler:
			if h != nil {
				mux.Handle(platformPermissions, h)
				mux.Handle(platformPackages, h)
				mux.Handle(platformSupport, h)
			}
		case *InstallationHandler:
			if h != nil {
				mux.Handle(accountSettings, h)
				mux.Handle(agentOrigins, h)
			}
		case *AuthHandler:
			if h != nil {
				mux.Handle("/api/v1/auth/", h)
			}
		case *ChatHandler:
			if h != nil {
				mux.Handle("/api/v1/agents/{id}/conversations", h)
				mux.Handle("/api/v1/agents/{id}/test-chat/messages", h)
				mux.Handle("/api/v1/conversations/{id}/messages", h)
			}
		case *PackageHandler:
			if h != nil {
				mux.Handle("/api/v1/packages", h)
				mux.Handle("/api/v1/packages/balance", h)
				mux.Handle("/api/v1/package-requests", h)
				mux.Handle("/api/v1/package-requests/{id}", h)
				mux.Handle("/api/v1/platform/package-requests/{id}", h)
			}
		case *SupportHandler:
			if h != nil {
				mux.Handle(supportTicketsPath, h)
				mux.Handle(supportTicketPath, h)
				mux.Handle(platformTicketPath, h)
			}
		case *VisitorContactHandler:
			if h != nil {
				mux.Handle(visitorContactListPath, h)
				mux.Handle(visitorContactDetailPath, h)
				if h.widget != nil {
					publicContacts = h
				}
			}
		case *WidgetChatHandler:
			widgetChat = h
		case *WidgetSessionHandler:
			widgetSessions = h
		case *DocumentHandler:
			if h != nil {
				mux.Handle("/api/v1/agents/{id}/documents", h)
				mux.Handle("/api/v1/agents/{id}/documents/upload", h)
				mux.Handle("/api/v1/documents/{id}", h)
				mux.Handle("/api/v1/documents/{id}/reindex", h)
				mux.Handle("/api/v1/jobs/{id}", h)
			}
		case *AgentHandler:
			if h != nil {
				mux.Handle("/api/v1/agents", h)
				mux.Handle("/api/v1/agents/{id}/publish", h)
				mux.Handle("/api/v1/agents/", h)
			}
		case *AuditHandler:
			if h != nil {
				mux.Handle("/api/v1/audit-events", h)
				mux.Handle("/api/v1/audit-events/{id}", h)
			}
		case *WidgetConfigHandler:
			if h != nil {
				mux.Handle("/api/v1/agents/{id}/widget-settings", h)
				mux.Handle("/api/v1/agents/{id}/widget-settings/reset", h)
			}
		}
	}
	if widgetSessions != nil {
		mux.Handle(embedTickets, widgetSessions.cors(widgetSessions, false))
		mux.Handle(embedSessions, widgetSessions)
		mux.Handle(widgetSessionsPath, widgetSessions.cors(widgetSessions, false))
	}
	if widgetChat != nil && widgetSessions != nil {
		mux.Handle(widgetMessagesPath, widgetSessions.cors(widgetChat, true))
	}
	if publicContacts != nil {
		var endpoint http.Handler = publicContacts
		if widgetSessions != nil {
			endpoint = widgetSessions.cors(endpoint, false)
		}
		mux.Handle(visitorContactCreatePath, endpoint)
	}
	for _, path := range []string{"/health/startup", "/health/ready", "/health/live"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Метод не поддерживается")
				return
			}
			if r.URL.Path == "/health/startup" && !health.started.Load() {
				writeError(w, http.StatusServiceUnavailable, "service_starting", "Сервис запускается")
				return
			}
			if r.URL.Path == "/health/ready" && !health.ready.Load() {
				writeError(w, http.StatusServiceUnavailable, "service_not_ready", "Сервис не готов принимать запросы")
				return
			}
			if r.URL.Path == "/health/ready" && health.Check != nil {
				ctx, cancel := context.WithTimeout(r.Context(), time.Second)
				defer cancel()
				if err := health.Check(ctx); err != nil {
					writeError(w, http.StatusServiceUnavailable, "service_not_ready", "Сервис не готов принимать запросы")
					return
				}
			}
			writeJSON(w, http.StatusOK, struct {
				Status string `json:"status"`
			}{Status: "ok"})
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "Ресурс не найден")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !requestIDPattern.MatchString(id) {
			id = rand.Text()
		}
		w.Header().Set("X-Request-ID", id)
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}
