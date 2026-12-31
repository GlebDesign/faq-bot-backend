package handlers

import (
	"crypto/rand"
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

type AgentHandler struct {
	sessions CabinetSessions
	agents   *service.Agents
	origin   string
}

func NewAgentHandler(sessions CabinetSessions, agents *service.Agents, origin string) *AgentHandler {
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
		cabinetMethodNotAllowed(w, allow)
		return
	}
	mutation := r.Method != http.MethodGet
	scope, err := sessionScope(r, a.sessions, a.origin, mutation)
	if err != nil {
		a.writeError(w, err)
		return
	}
	if collection && !mutation {
		a.list(w, r, scope)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query) != 0 || (mutation && !singleMutationHeaders(r)) {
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
			revision, ok := parseRevision(r.Header.Get("If-Match"))
			if !ok {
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

func (a *AgentHandler) list(w http.ResponseWriter, r *http.Request, scope service.Scope) {
	limit, cursor, ok := cabinetPage(r.URL.RawQuery)
	if !ok {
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
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		writeError(w, 401, "unauthorized", "Вход не выполнен")
	case errors.Is(err, service.ErrForbidden):
		writeError(w, 403, "forbidden", "Запрос запрещён")
	case errors.Is(err, service.ErrInvalidAgent):
		writeError(w, 400, "invalid_request", "Некорректный запрос")
	case errors.Is(err, service.ErrAgentNotFound):
		writeError(w, 404, "not_found", "Ресурс не найден")
	case errors.Is(err, service.ErrPublicationConflict):
		writeError(w, 409, "revision_conflict", "Версия базы знаний или настроек виджета изменилась")
	case errors.Is(err, service.ErrKnowledgeNotReady):
		writeError(w, 422, "knowledge_not_ready", "Нет готовой базы знаний")
	case errors.Is(err, service.ErrRevisionConflict):
		writeError(w, 412, "revision_conflict", "Версия ресурса изменилась")
	case errors.Is(err, service.ErrIdempotencyConflict):
		writeError(w, 409, "idempotency_conflict", "Ключ операции уже использован")
	default:
		writeError(w, 500, "internal_error", "Внутренняя ошибка")
	}
}
