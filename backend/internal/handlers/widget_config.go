package handlers

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type WidgetConfigService interface {
	Get(context.Context, service.Scope, string) (models.WidgetSettings, error)
	Mutate(context.Context, service.Scope, string, string, string, string, int64, models.WidgetConfig) (models.WidgetSettings, error)
}

type WidgetConfigHandler struct {
	sessions CabinetSessions
	configs  WidgetConfigService
	origin   string
}

func NewWidgetConfigHandler(sessions CabinetSessions, configs WidgetConfigService, origin string) *WidgetConfigHandler {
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
		w.Header().Set("Allow", allowed)
		writeError(w, 405, "method_not_allowed", "Метод не поддерживается")
		return
	}
	mutation := r.Method != http.MethodGet
	if (mutation && r.Header.Get("Origin") != h.origin) || (!mutation && r.Header.Get("Origin") != "" && r.Header.Get("Origin") != h.origin) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		h.writeError(w, service.ErrForbidden)
		return
	}
	token := ""
	if c, err := r.Cookie("faqbot_session"); err == nil {
		token = c.Value
	}
	scope, csrf, err := h.sessions.Scope(r.Context(), token)
	if err != nil {
		h.writeError(w, err)
		return
	}
	if mutation && (r.Header.Get("X-CSRF-Token") == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(r.Header.Get("X-CSRF-Token"))) != 1) {
		h.writeError(w, service.ErrForbidden)
		return
	}
	if r.URL.RawQuery != "" {
		h.writeError(w, service.ErrInvalidWidgetConfig)
		return
	}
	if !mutation {
		out, err := h.configs.Get(r.Context(), scope, id)
		if err != nil {
			h.writeError(w, err)
			return
		}
		h.writeSettings(w, out)
		return
	}
	if len(r.Header.Values("Idempotency-Key")) != 1 || len(r.Header.Values("If-Match")) != 1 || len(r.Header.Values("Origin")) != 1 || len(r.Header.Values("X-CSRF-Token")) != 1 {
		h.writeError(w, service.ErrInvalidWidgetConfig)
		return
	}
	revision, err := parseRevision(r.Header.Get("If-Match"))
	if err != nil {
		h.writeError(w, service.ErrInvalidWidgetConfig)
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
		h.writeError(w, err)
		return
	}
	requestID := w.Header().Get("X-Request-ID")
	if strings.HasPrefix(requestID, "_") || strings.HasPrefix(requestID, "-") {
		requestID = "http-" + requestID
	}
	out, err := h.configs.Mutate(r.Context(), scope, id, operation, r.Header.Get("Idempotency-Key"), requestID, revision, config)
	if err != nil {
		h.writeError(w, err)
		return
	}
	h.writeSettings(w, out)
}

func decodeWidgetConfig(w http.ResponseWriter, r *http.Request) (models.WidgetConfig, error) {
	var out models.WidgetConfig
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return out, service.ErrInvalidWidgetConfig
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16384))
	if err != nil || !utf8.Valid(raw) || !validJSONSurrogates(raw) {
		return out, service.ErrInvalidWidgetConfig
	}
	fields := map[string]json.RawMessage{}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return out, service.ErrInvalidWidgetConfig
	}
	allowed := map[string]bool{"schema_version": true, "name": true, "avatar_asset_id": true, "greeting": true, "primary_color": true, "background_color": true, "message_color": true, "text_color": true, "font_family": true, "font_size": true, "radius": true, "button_shape": true, "position": true, "offset_x": true, "offset_y": true, "icon_id": true, "placeholder": true, "button_label": true}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return out, service.ErrInvalidWidgetConfig
		}
		key, ok := t.(string)
		if !ok || !allowed[key] {
			return out, service.ErrInvalidWidgetConfig
		}
		if _, ok := fields[key]; ok {
			return out, service.ErrInvalidWidgetConfig
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return out, service.ErrInvalidWidgetConfig
		}
		if key != "avatar_asset_id" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return out, service.ErrInvalidWidgetConfig
		}
		fields[key] = value
	}
	if _, err := dec.Token(); err != nil || len(fields) != len(allowed) {
		return out, service.ErrInvalidWidgetConfig
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return out, service.ErrInvalidWidgetConfig
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, service.ErrInvalidWidgetConfig
	}
	return out, nil
}

func parseRevision(value string) (int64, error) {
	if len(value) < 3 || len(value) > 30 || value[0] != '"' || value[len(value)-1] != '"' || value[1] == '0' {
		return 0, service.ErrInvalidWidgetConfig
	}
	digits := value[1 : len(value)-1]
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return 0, service.ErrInvalidWidgetConfig
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n < 1 {
		return 0, service.ErrInvalidWidgetConfig
	}
	return n, nil
}

func (h *WidgetConfigHandler) writeSettings(w http.ResponseWriter, out models.WidgetSettings) {
	w.Header().Set("ETag", `"`+strconv.FormatInt(out.ConfigRevision, 10)+`"`)
	writeJSON(w, 200, out)
}

func (h *WidgetConfigHandler) writeError(w http.ResponseWriter, err error) {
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
