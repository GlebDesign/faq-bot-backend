package handlers

import (
	"net/http"

	"faqbot/backend/internal/service"
)

const accountSettings = "/api/v1/account/settings"
const agentOrigins = "/api/v1/agents/{id}/origins"

type InstallationHandler struct {
	Sessions CabinetSessions
	Origin   string
	Settings service.Installation
}

func (h *InstallationHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	company := r.Pattern == accountSettings
	mutation := r.Method != http.MethodGet
	field, allow := "origin", "GET, POST, DELETE"
	if company {
		field, allow = "company_name", "GET, PATCH"
	}
	if mutation && (company && r.Method != "PATCH" || !company && r.Method != "POST" && r.Method != "DELETE") {
		cabinetMethodNotAllowed(w, allow)
		return
	}
	scope, err := cabinetScope(r, h.Sessions, h.Origin, mutation)
	if err != nil {
		writeSettingsError(w, err)
		return
	}
	if r.URL.RawQuery != "" {
		writeSettingsError(w, service.ErrInvalidAgent)
		return
	}
	var input *string
	if mutation {
		fields := readJSONObject(w, r, 4096)
		var value string
		if len(fields) != 1 || !decodeString(fields[field], &value) {
			writeSettingsError(w, service.ErrInvalidAgent)
			return
		}
		input = &value
	}
	if company {
		name, err := h.Settings.Company(r.Context(), scope, input)
		if err != nil {
			writeSettingsError(w, err)
			return
		}
		writeJSON(w, 200, map[string]string{field: name})
		return
	}
	origins, err := h.Settings.Origins(r.Context(), scope, r.PathValue("id"), input, r.Method == "DELETE")
	if err != nil {
		writeSettingsError(w, err)
		return
	}
	writeJSON(w, 200, map[string][]string{"origins": origins})
}
