package dto

type Package struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Requests int64  `json:"requests"`
}

type PackagePage struct {
	Items      []Package `json:"items"`
	NextCursor *string   `json:"next_cursor"`
}

type Balance struct {
	AccountID         string            `json:"account_id"`
	RemainingRequests int64             `json:"remaining_requests"`
	ReservedRequests  int64             `json:"reserved_requests"`
	ExpiresAt         *string           `json:"expires_at"`
	Allocations       AllocationSummary `json:"allocations"`
	Usage             UsageSummary      `json:"usage"`
}

type AllocationSummary struct {
	ActiveCount    int64 `json:"active_count"`
	ActiveRequests int64 `json:"active_requests"`
}

type UsageSummary struct {
	ConsumedRequests int64 `json:"consumed_requests"`
}

type PackageRequestCreate struct {
	PackageID string `json:"package_id"`
}

type PackageRequest struct {
	ID        string  `json:"id"`
	PackageID string  `json:"package_id"`
	Requests  int64   `json:"requests"`
	Status    string  `json:"status"`
	Reason    *string `json:"reason"`
	CreatedAt string  `json:"created_at"`
}

type PackageRequestPage struct {
	Items      []PackageRequest `json:"items"`
	NextCursor *string          `json:"next_cursor"`
}

type PackageDecision struct {
	Status string                `json:"status"`
	Reason string                `json:"reason,omitempty"`
	Basis  *PackageDecisionBasis `json:"basis,omitempty"`
}

type PackageDecisionBasis struct {
	Kind        string `json:"kind"`
	OrderID     string `json:"order_id,omitempty"`
	ServiceCode string `json:"service_code,omitempty"`
	ReferenceID string `json:"reference_id,omitempty"`
}

type PackageDecisionResult struct {
	PackageRequest
	Replayed bool `json:"replayed"`
}

type AuditEvent struct {
	ID           string  `json:"id"`
	AccountID    string  `json:"account_id"`
	ActorID      *string `json:"actor_id"`
	Action       string  `json:"action"`
	ResourceType string  `json:"resource_type"`
	ResourceID   *string `json:"resource_id"`
	RequestID    *string `json:"request_id"`
	CreatedAt    string  `json:"created_at"`
}

type AuditPage struct {
	Items      []AuditEvent `json:"items"`
	NextCursor *string      `json:"next_cursor"`
}
