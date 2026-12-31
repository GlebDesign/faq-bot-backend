package handlers

import (
	"context"
	"crypto/subtle"
	"net/http"
	"net/url"
	"strconv"

	"faqbot/backend/internal/service"
)

type CabinetSessions interface {
	Scope(context.Context, string) (service.Scope, string, error)
}

func sessionToken(r *http.Request) string {
	cookie, err := r.Cookie("faqbot_session")
	if err != nil {
		return ""
	}
	return cookie.Value
}

func cabinetScope(r *http.Request, sessions CabinetSessions, trustedOrigin string, mutation bool) (service.Scope, error) {
	if mutation && len(r.Header.Values("Origin")) > 1 {
		return service.Scope{}, service.ErrForbidden
	}
	scope, err := sessionScope(r, sessions, trustedOrigin, mutation)
	if err == nil && mutation && len(r.Header.Values("X-CSRF-Token")) != 1 {
		return service.Scope{}, service.ErrForbidden
	}
	return scope, err
}

func sessionScope(r *http.Request, sessions CabinetSessions, trustedOrigin string, mutation bool) (service.Scope, error) {
	if !mutation && len(r.Header.Values("Origin")) > 1 {
		return service.Scope{}, service.ErrForbidden
	}
	origin := r.Header.Get("Origin")
	if ((mutation || origin != "") && origin != trustedOrigin) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return service.Scope{}, service.ErrForbidden
	}
	scope, csrf, err := sessions.Scope(r.Context(), sessionToken(r))
	if err != nil || !mutation {
		return scope, err
	}
	provided := r.Header.Get("X-CSRF-Token")
	if provided == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(provided)) != 1 {
		return service.Scope{}, service.ErrForbidden
	}
	return scope, nil
}

func singleMutationHeaders(r *http.Request) bool {
	return len(r.Header.Values("Idempotency-Key")) == 1 &&
		len(r.Header.Values("Origin")) == 1 && len(r.Header.Values("X-CSRF-Token")) == 1
}

func cabinetPage(raw string) (int, string, bool) {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return 0, "", false
	}
	limit := 20
	for name, values := range query {
		if len(values) != 1 || values[0] == "" || (name != "limit" && name != "cursor") {
			return 0, "", false
		}
		if name == "limit" {
			limit, err = strconv.Atoi(values[0])
			if err != nil {
				return 0, "", false
			}
		}
	}
	return limit, query.Get("cursor"), true
}

func parseRevision(value string) (int64, bool) {
	if len(value) < 3 || len(value) > 30 || value[0] != '"' || value[len(value)-1] != '"' || value[1] == '0' {
		return 0, false
	}
	digits := value[1 : len(value)-1]
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

func cabinetMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Метод не поддерживается")
}
