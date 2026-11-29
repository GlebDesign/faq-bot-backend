package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type PackageService interface {
	Catalog(context.Context, service.Scope, int, string) ([]models.Package, *string, error)
	Balance(context.Context, service.Scope) (models.QuotaBalance, error)
	List(context.Context, service.Scope, int, string) ([]models.PackageRequest, *string, error)
	Get(context.Context, service.Scope, string) (models.PackageRequest, error)
	Create(context.Context, service.Scope, string, string, string) (models.PackageRequest, error)
	Cancel(context.Context, service.Scope, string, string) (models.PackageRequest, error)
	Decide(context.Context, service.Scope, string, string, string, models.PackageDecision) (models.PackageRequest, bool, error)
}

type PackageHandler struct {
	sessions CabinetSessions
	packages PackageService
	origin   string
}

func NewPackageHandler(sessions CabinetSessions, packages PackageService, origin string) *PackageHandler {
	return &PackageHandler{sessions: sessions, packages: packages, origin: origin}
}

func (h *PackageHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Pattern {
	case "/api/v1/packages", "/api/v1/packages/balance":
		if r.Method != http.MethodGet {
			cabinetMethodNotAllowed(w, "GET")
			return
		}
	case "/api/v1/package-requests":
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			cabinetMethodNotAllowed(w, "GET, POST")
			return
		}
	case "/api/v1/package-requests/{id}":
		if r.Method != http.MethodGet && r.Method != http.MethodDelete {
			cabinetMethodNotAllowed(w, "GET, DELETE")
			return
		}
	case "/api/v1/platform/package-requests/{id}":
		if r.Method != http.MethodPatch {
			cabinetMethodNotAllowed(w, "PATCH")
			return
		}
	default:
		writePackageError(w, service.ErrPackageNotFound)
		return
	}
	scope, err := cabinetScope(r, h.sessions, h.origin, r.Method != http.MethodGet)
	if err != nil {
		writePackageError(w, err)
		return
	}
	switch {
	case r.Method == http.MethodPatch:
		h.decide(w, r, scope)
	case r.Method == http.MethodGet && (r.Pattern == "/api/v1/packages" || r.Pattern == "/api/v1/package-requests"):
		h.page(w, r, scope)
	case r.URL.RawQuery != "":
		writePackageError(w, service.ErrInvalidPackage)
	case r.Pattern == "/api/v1/packages/balance":
		h.balance(w, r, scope)
	default:
		h.request(w, r, scope)
	}
}

func (h *PackageHandler) decide(w http.ResponseWriter, r *http.Request, scope service.Scope) {
	var in models.PackageDecision
	var key string
	if r.URL.RawQuery == "" && len(r.Header.Values("Idempotency-Key")) == 1 {
		in = decodePackageDecision(w, r)
		key = r.Header.Get("Idempotency-Key")
	}
	item, replayed, err := h.packages.Decide(r.Context(), scope, r.PathValue("id"), key, rand.Text(), in)
	if err != nil {
		writePackageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.PackageDecisionResult{PackageRequest: packageRequestDTO(item), Replayed: replayed})
}

func decodePackageDecision(w http.ResponseWriter, r *http.Request) models.PackageDecision {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return models.PackageDecision{}
	}
	fields := decodePackageDecisionObject(json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)))
	if len(fields) != 2 {
		return models.PackageDecision{}
	}
	switch packageDecisionString(fields["status"]) {
	case "rejected":
		return models.PackageDecision{Status: "rejected", Reason: packageDecisionString(fields["reason"])}
	case "approved":
		basis := decodePackageDecisionObject(json.NewDecoder(bytes.NewReader(fields["basis"])))
		switch packageDecisionString(basis["kind"]) {
		case "external_order":
			if len(basis) == 2 {
				return models.PackageDecision{Status: "approved", BasisKind: "external_order", BasisReference: packageDecisionString(basis["order_id"])}
			}
		case "manual_grant":
			if len(basis) == 3 {
				return models.PackageDecision{Status: "approved", BasisKind: "manual_grant", BasisReference: packageDecisionString(basis["reference_id"]), ServiceCode: packageDecisionString(basis["service_code"])}
			}
		}
	}
	return models.PackageDecision{}
}

func decodePackageDecisionObject(dec *json.Decoder) map[string]json.RawMessage {
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] != nil {
			return nil
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil
		}
		fields[key] = value
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return nil
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil
	}
	return fields
}

func packageDecisionString(value json.RawMessage) string {
	var s string
	if err := json.Unmarshal(value, &s); err != nil {
		return ""
	}
	return s
}

func (h *PackageHandler) page(w http.ResponseWriter, r *http.Request, scope service.Scope) {
	limit, cursor, err := cabinetPage(r.URL.RawQuery)
	if err != nil {
		writePackageError(w, service.ErrInvalidPackage)
		return
	}
	if r.Pattern == "/api/v1/packages" {
		items, next, err := h.packages.Catalog(r.Context(), scope, limit, cursor)
		if err != nil {
			writePackageError(w, err)
			return
		}
		out := dto.PackagePage{Items: make([]dto.Package, 0, len(items)), NextCursor: next}
		for _, item := range items {
			out.Items = append(out.Items, dto.Package{ID: item.ID, Name: item.Name, Requests: item.Requests})
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	items, next, err := h.packages.List(r.Context(), scope, limit, cursor)
	if err != nil {
		writePackageError(w, err)
		return
	}
	out := dto.PackageRequestPage{Items: make([]dto.PackageRequest, 0, len(items)), NextCursor: next}
	for _, item := range items {
		out.Items = append(out.Items, packageRequestDTO(item))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *PackageHandler) balance(w http.ResponseWriter, r *http.Request, scope service.Scope) {
	b, err := h.packages.Balance(r.Context(), scope)
	if err != nil {
		writePackageError(w, err)
		return
	}
	var expiresAt *string
	if b.ExpiresAt != nil {
		expiry := b.ExpiresAt.UTC().Format(time.RFC3339Nano)
		expiresAt = &expiry
	}
	writeJSON(w, http.StatusOK, dto.Balance{
		AccountID: scope.AccountID(), RemainingRequests: b.Available, ReservedRequests: b.Reserved, ExpiresAt: expiresAt,
		Allocations: dto.AllocationSummary{ActiveCount: b.AllocationCount, ActiveRequests: b.Allocated},
		Usage:       dto.UsageSummary{ConsumedRequests: b.Consumed},
	})
}

func (h *PackageHandler) request(w http.ResponseWriter, r *http.Request, scope service.Scope) {
	var item models.PackageRequest
	var err error
	status := http.StatusOK
	switch r.Method {
	case http.MethodGet:
		item, err = h.packages.Get(r.Context(), scope, r.PathValue("id"))
	case http.MethodPost:
		packageID, decodeErr := decodePackageRequest(w, r)
		if decodeErr != nil || len(r.Header.Values("Idempotency-Key")) != 1 {
			writePackageError(w, service.ErrInvalidPackage)
			return
		}
		item, err = h.packages.Create(r.Context(), scope, packageID, r.Header.Get("Idempotency-Key"), rand.Text())
		status = http.StatusCreated
	case http.MethodDelete:
		body, readErr := io.ReadAll(io.LimitReader(r.Body, 1))
		if readErr != nil || len(body) != 0 {
			writePackageError(w, service.ErrInvalidPackage)
			return
		}
		item, err = h.packages.Cancel(r.Context(), scope, r.PathValue("id"), rand.Text())
	}
	if err != nil {
		writePackageError(w, err)
		return
	}
	writeJSON(w, status, packageRequestDTO(item))
}

func decodePackageRequest(w http.ResponseWriter, r *http.Request) (string, error) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return "", service.ErrInvalidPackage
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return "", service.ErrInvalidPackage
	}
	if token, err := dec.Token(); err != nil || token != "package_id" {
		return "", service.ErrInvalidPackage
	}
	var id string
	if err := dec.Decode(&id); err != nil || id == "" {
		return "", service.ErrInvalidPackage
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return "", service.ErrInvalidPackage
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return "", service.ErrInvalidPackage
	}
	return id, nil
}

func packageRequestDTO(m models.PackageRequest) dto.PackageRequest {
	return dto.PackageRequest{ID: m.ID, PackageID: m.PackageID, Requests: m.Requests, Status: m.Status, Reason: m.Reason, CreatedAt: m.CreatedAt.UTC().Format(time.RFC3339Nano)}
}

func writePackageError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, "unauthorized", "Вход не выполнен")
	case errors.Is(err, service.ErrForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "Запрос запрещён")
	case errors.Is(err, service.ErrInvalidPackage):
		writeError(w, http.StatusBadRequest, "invalid_request", "Некорректный запрос")
	case errors.Is(err, service.ErrPackageNotFound):
		writeError(w, http.StatusNotFound, "not_found", "Ресурс не найден")
	case errors.Is(err, service.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "idempotency_conflict", "Ключ операции уже использован")
	case errors.Is(err, service.ErrPackageStateConflict):
		writeError(w, http.StatusConflict, "conflict", "Статус заявки уже изменён")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "Внутренняя ошибка")
	}
}
