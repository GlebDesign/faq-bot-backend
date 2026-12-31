package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"faqbot/backend/internal/jsonobject"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type WidgetConfigHandler struct {
	sessions CabinetSessions
	configs  *service.WidgetConfigs
	origin   string
}

func NewWidgetConfigHandler(sessions CabinetSessions, configs *service.WidgetConfigs, origin string) *WidgetConfigHandler {
	return &WidgetConfigHandler{sessions: sessions, configs: configs, origin: origin}
}

func (h *WidgetConfigHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/agents/")
	parts := strings.Split(path, "/")
	reset := len(parts) == 3 && parts[1] == "widget-settings" && parts[2] == "reset"
	if (len(parts) != 2 && !reset) || parts[0] == "" || (len(parts) == 2 && parts[1] != "widget-settings") {
		writeError(w, 404, "not_found", "Ресурс не найден")
		return
	}
	id := parts[0]
	allowed := "GET, PATCH"
	if reset {
		allowed = "POST"
	}
	if (!reset && r.Method != http.MethodGet && r.Method != http.MethodPatch) || (reset && r.Method != http.MethodPost) {
		cabinetMethodNotAllowed(w, allowed)
		return
	}
	mutation := r.Method != http.MethodGet
	scope, err := sessionScope(r, h.sessions, h.origin, mutation)
	if err != nil {
		writeSettingsError(w, err)
		return
	}
	if r.URL.RawQuery != "" {
		writeSettingsError(w, service.ErrInvalidWidgetConfig)
		return
	}
	if !mutation {
		out, err := h.configs.Get(r.Context(), scope, id)
		if err != nil {
			writeSettingsError(w, err)
			return
		}
		h.writeSettings(w, out)
		return
	}
	if !singleMutationHeaders(r) || len(r.Header.Values("If-Match")) != 1 {
		writeSettingsError(w, service.ErrInvalidWidgetConfig)
		return
	}
	revision, ok := parseRevision(r.Header.Get("If-Match"))
	if !ok {
		writeSettingsError(w, service.ErrInvalidWidgetConfig)
		return
	}
	var config models.WidgetConfig
	operation := "reset"
	if !reset {
		operation = "patch"
		config, err = decodeWidgetConfig(w, r)
	} else {
		body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
		if readErr != nil || len(body) != 0 {
			err = service.ErrInvalidWidgetConfig
		}
	}
	if err != nil {
		writeSettingsError(w, err)
		return
	}
	out, err := h.configs.Mutate(r.Context(), scope, id, operation, r.Header.Get("Idempotency-Key"), revision, config)
	if err != nil {
		writeSettingsError(w, err)
		return
	}
	h.writeSettings(w, out)
}

func decodeWidgetConfig(w http.ResponseWriter, r *http.Request) (models.WidgetConfig, error) {
	var out models.WidgetConfig
	raw := readJSONBody(w, r, 16384)
	required := []string{
		"schema_version", "name", "avatar_asset_id", "greeting",
		"primary_color", "background_color", "message_color", "text_color",
		"font_family", "font_size", "radius", "button_shape", "position",
		"offset_x", "offset_y", "icon_id", "placeholder", "button_label",
	}
	fields := jsonobject.Decode(json.NewDecoder(bytes.NewReader(raw)), required...)
	if len(fields) != len(required) {
		return out, service.ErrInvalidWidgetConfig
	}
	for key, value := range fields {
		if key != "avatar_asset_id" && string(value) == "null" {
			return out, service.ErrInvalidWidgetConfig
		}
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, service.ErrInvalidWidgetConfig
	}
	return out, nil
}

func (h *WidgetConfigHandler) writeSettings(w http.ResponseWriter, out models.WidgetSettings) {
	w.Header().Set("ETag", `"`+strconv.FormatInt(out.ConfigRevision, 10)+`"`)
	writeJSON(w, 200, out)
}

func writeSettingsError(w http.ResponseWriter, err error) {
	status, code, message := 500, "internal_error", "Внутренняя ошибка"
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		status, code, message = 401, "unauthorized", "Вход не выполнен"
	case errors.Is(err, service.ErrForbidden):
		status, code, message = 403, "forbidden", "Запрос запрещён"
	case errors.Is(err, service.ErrInvalidWidgetConfig), errors.Is(err, service.ErrInvalidAgent):
		status, code, message = 400, "invalid_request", "Некорректный запрос"
	case errors.Is(err, service.ErrAgentNotFound):
		status, code, message = 404, "not_found", "Ресурс не найден"
	case errors.Is(err, service.ErrRevisionConflict):
		status, code, message = 412, "revision_conflict", "Версия ресурса изменилась"
	case errors.Is(err, service.ErrIdempotencyConflict):
		status, code, message = 409, "idempotency_conflict", "Ключ операции уже использован"
	}
	writeError(w, status, code, message)
}
