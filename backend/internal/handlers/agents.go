package handlers

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type CabinetSessions interface {
	Scope(context.Context, string) (service.Scope, string, error)
}
type AgentService interface {
	List(context.Context, service.Scope, int, string) ([]models.Agent, *string, error)
	Get(context.Context, service.Scope, string) (models.Agent, error)
	Create(context.Context, service.Scope, string, string, models.AgentInput) (models.Agent, error)
	Update(context.Context, service.Scope, string, string, string, models.AgentInput, int64) (models.Agent, error)
	Delete(context.Context, service.Scope, string, string, string) (models.AgentCleanup, error)
	Publish(context.Context, service.Scope, string, string, string, models.AgentPublication) (models.Agent, error)
}
type AgentHandler struct {
	sessions CabinetSessions
	agents   AgentService
	origin   string
}

func NewAgentHandler(sessions CabinetSessions, agents AgentService, origin string) *AgentHandler {
	return &AgentHandler{sessions: sessions, agents: agents, origin: origin}
}

func (a *AgentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/agents")
	publication := r.Pattern == "/api/v1/agents/{id}/publish"
	if publication {
		id = strings.TrimSuffix(id, "/publish")
	}
	collection := id == ""
	if !collection {
		if !strings.HasPrefix(id, "/") || strings.Contains(id[1:], "/") || len(id) == 1 {
			writeError(w, 404, "not_found", "Ресурс не найден")
			return
		}
		id = id[1:]
	}
	allow := "GET, POST"
	valid := r.Method == http.MethodGet || r.Method == http.MethodPost
	if !collection {
		allow = "GET, PATCH, DELETE"
		valid = r.Method == http.MethodGet || r.Method == http.MethodPatch || r.Method == http.MethodDelete
	}
	if publication {
		allow = "POST"
		valid = r.Method == http.MethodPost
	}
	if !valid {
		w.Header().Set("Allow", allow)
		writeError(w, 405, "method_not_allowed", "Метод не поддерживается")
		return
	}
	mutation := r.Method != http.MethodGet
	if (mutation && r.Header.Get("Origin") != a.origin) || (!mutation && r.Header.Get("Origin") != "" && r.Header.Get("Origin") != a.origin) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		a.writeError(w, service.ErrForbidden)
		return
	}
	token := ""
	if c, err := r.Cookie("faqbot_session"); err == nil {
		token = c.Value
	}
	scope, csrf, err := a.sessions.Scope(r.Context(), token)
	if err != nil {
		a.writeError(w, err)
		return
	}
	if mutation && (r.Header.Get("X-CSRF-Token") == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(r.Header.Get("X-CSRF-Token"))) != 1) {
		a.writeError(w, service.ErrForbidden)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		a.writeError(w, service.ErrInvalidAgent)
		return
	}
	for name, values := range query {
		if !collection || r.Method != http.MethodGet || (name != "limit" && name != "cursor") || len(values) != 1 {
			a.writeError(w, service.ErrInvalidAgent)
			return
		}
	}
	if mutation && (len(r.Header.Values("Idempotency-Key")) != 1 || len(r.Header.Values("Origin")) != 1 || len(r.Header.Values("X-CSRF-Token")) != 1) {
		a.writeError(w, service.ErrInvalidAgent)
		return
	}
	requestID := rand.Text()
	if publication {
		a.publish(w, r, scope, id, requestID)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if collection {
			limit := 20
			if v, ok := query["limit"]; ok {
				limit, err = strconv.Atoi(v[0])
				if err != nil {
					a.writeError(w, service.ErrInvalidAgent)
					return
				}
			}
			cursor := query.Get("cursor")
			if _, ok := query["cursor"]; ok && cursor == "" {
				a.writeError(w, service.ErrInvalidAgent)
				return
			}
			items, next, err := a.agents.List(r.Context(), scope, limit, cursor)
			if err != nil {
				a.writeError(w, err)
				return
			}
			writeJSON(w, 200, struct {
				Items      []models.Agent `json:"items"`
				NextCursor *string        `json:"next_cursor"`
			}{items, next})
			return
		}
		agent, err := a.agents.Get(r.Context(), scope, id)
		if err != nil {
			a.writeError(w, err)
			return
		}
		a.writeAgent(w, 200, agent)
	case http.MethodPost, http.MethodPatch:
		input, err := decodeAgent(w, r)
		if err != nil {
			a.writeError(w, err)
			return
		}
		var agent models.Agent
		status := 201
		if r.Method == http.MethodPost {
			agent, err = a.agents.Create(r.Context(), scope, r.Header.Get("Idempotency-Key"), requestID, input)
		} else {
			if len(r.Header.Values("If-Match")) != 1 {
				a.writeError(w, service.ErrInvalidAgent)
				return
			}
			header := r.Header.Get("If-Match")
			if len(header) < 3 || header[0] != '"' || header[len(header)-1] != '"' || header[1] == '0' {
				a.writeError(w, service.ErrInvalidAgent)
				return
			}
			value := header[1 : len(header)-1]
			for _, c := range value {
				if c < '0' || c > '9' {
					a.writeError(w, service.ErrInvalidAgent)
					return
				}
			}
			revision, parseErr := strconv.ParseInt(value, 10, 64)
			if parseErr != nil || revision < 1 {
				a.writeError(w, service.ErrInvalidAgent)
				return
			}
			agent, err = a.agents.Update(r.Context(), scope, id, r.Header.Get("Idempotency-Key"), requestID, input, revision)
			status = 200
		}
		if err != nil {
			a.writeError(w, err)
			return
		}
		a.writeAgent(w, status, agent)
	case http.MethodDelete:
		body, readErr := io.ReadAll(io.LimitReader(r.Body, 1))
		if readErr != nil || len(body) != 0 {
			a.writeError(w, service.ErrInvalidAgent)
			return
		}
		job, err := a.agents.Delete(r.Context(), scope, id, r.Header.Get("Idempotency-Key"), requestID)
		if err != nil {
			a.writeError(w, err)
			return
		}
		writeJSON(w, 202, job)
	}
}
func (a *AgentHandler) publish(w http.ResponseWriter, r *http.Request, scope service.Scope, id, requestID string) {
	fields := readJSONObject(w, r, 4096)
	var in dto.PublishRequest
	knowledge, err := strconv.ParseInt(string(fields["knowledge_revision"]), 10, 64)
	config, configErr := strconv.ParseInt(string(fields["config_revision"]), 10, 64)
	sources := string(fields["public_sources_enabled"])
	if len(fields) != 3 || err != nil || configErr != nil || knowledge < 1 || config < 1 || (sources != "false" && sources != "true") {
		a.writeError(w, service.ErrInvalidAgent)
		return
	}
	in.KnowledgeRevision, in.ConfigRevision, in.PublicSourcesEnabled = knowledge, config, sources == "true"
	agent, err := a.agents.Publish(r.Context(), scope, id, r.Header.Get("Idempotency-Key"), requestID, models.AgentPublication(in))
	if err != nil {
		a.writeError(w, err)
		return
	}
	a.writeAgent(w, http.StatusOK, agent)
}

func decodeAgent(w http.ResponseWriter, r *http.Request) (models.AgentInput, error) {
	fields := readJSONObject(w, r, 1<<20)
	var in models.AgentInput
	if len(fields) != 3 || !decodeString(fields["name"], &in.Name) ||
		!decodeString(fields["website"], &in.Website) || !decodeString(fields["description"], &in.Description) {
		return models.AgentInput{}, service.ErrInvalidAgent
	}
	return in, nil
}

func (a *AgentHandler) writeAgent(w http.ResponseWriter, status int, agent models.Agent) {
	w.Header().Set("ETag", `"`+strconv.FormatInt(agent.Revision, 10)+`"`)
	writeJSON(w, status, agent)
}
func (a *AgentHandler) writeError(w http.ResponseWriter, err error) {
	status := 500
	code := "internal_error"
	message := "Внутренняя ошибка"
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		status = 401
		code = "unauthorized"
		message = "Вход не выполнен"
	case errors.Is(err, service.ErrForbidden):
		status = 403
		code = "forbidden"
		message = "Запрос запрещён"
	case errors.Is(err, service.ErrInvalidAgent):
		status = 400
		code = "invalid_request"
		message = "Некорректный запрос"
	case errors.Is(err, service.ErrAgentNotFound):
		status = 404
		code = "not_found"
		message = "Ресурс не найден"
	case errors.Is(err, service.ErrPublicationConflict):
		status = 409
		code = "revision_conflict"
		message = "Версия базы знаний или настроек виджета изменилась"
	case errors.Is(err, service.ErrKnowledgeNotReady):
		status = 422
		code = "knowledge_not_ready"
		message = "Нет готовой базы знаний"
	case errors.Is(err, service.ErrPublicationSetup):
		status = 422
		code = "validation_error"
		message = "Укажите название компании и разрешённые origins виджета"
	case errors.Is(err, service.ErrRevisionConflict):
		status = 412
		code = "revision_conflict"
		message = "Версия ресурса изменилась"
	case errors.Is(err, service.ErrIdempotencyConflict):
		status = 409
		code = "idempotency_conflict"
		message = "Ключ операции уже использован"
	}
	writeError(w, status, code, message)
}
