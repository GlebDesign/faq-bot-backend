package handlers

import (
	"net/http"
	"net/url"

	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

const (
	platformPermissions = "/api/v1/platform/permissions"
	platformPackages    = "/api/v1/platform/package-requests"
	platformSupport     = "/api/v1/platform/support/tickets"
)

type PlatformHandler struct {
	Sessions CabinetSessions
	Origin   string
	Platform service.Platform
}

func (h *PlatformHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		cabinetMethodNotAllowed(w, "GET")
		return
	}
	s, err := cabinetScope(r, h.Sessions, h.Origin, false)
	if err != nil {
		writeSettingsError(w, err)
		return
	}
	if r.Pattern == platformPermissions {
		if r.URL.RawQuery != "" {
			writeSettingsError(w, service.ErrInvalidAgent)
			return
		}
		roles, err := h.Platform.Permissions(r.Context(), s)
		if err != nil {
			writeSettingsError(w, err)
			return
		}
		writeJSON(w, 200, roles)
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeSettingsError(w, service.ErrInvalidAgent)
		return
	}
	q := models.PlatformQuery{Support: r.Pattern == platformSupport, Status: values.Get("status"), ID: values.Get("id")}
	for _, key := range []string{"status", "id"} {
		if values.Has(key) && (values.Get(key) == "" || len(values[key]) != 1) {
			writeSettingsError(w, service.ErrInvalidAgent)
			return
		}
		values.Del(key)
	}
	limit, cursor, ok := cabinetPage(values.Encode())
	if !ok {
		writeSettingsError(w, service.ErrInvalidAgent)
		return
	}
	q.Limit = limit
	page, err := h.Platform.Inbox(r.Context(), s, q, cursor)
	if err != nil {
		writeSettingsError(w, err)
		return
	}
	writeJSON(w, 200, page)
}
